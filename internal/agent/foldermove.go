package agent

// A whole folder moved or renamed on this PC is sent to the server as one MOVE
// (Deck d1225). Windows reports such a move as two names, however much the
// folder holds: the old one gone, the new one there. A quick pass read that as
// "delete the folder on the server" and "make an empty one", and the content
// went up again with the next full pass. Other computers saw the whole folder
// deleted first, and with a big one their damage guard rightly stopped them.
//
// Both kinds of pass that see local changes look for the folder before they
// plan (moveFolders): SyncPaths for the changed paths it was given, and
// SyncOnce for the whole tree. engine.FindFolderMoves recognises it. When it
// moved, the baseline rows and the pass's own maps take the new name, and the
// plan that follows only holds what else changed in it.
//
// What can't be settled at once is remembered per pair in folderHolds:
//
//   - waiting: a big folder is gone and nothing matches yet, or only part of it.
//     Its deletion is held back for folderWait, so a move seen in two halves,
//     or one still being copied over, isn't sent as a deletion.
//   - retry: the MOVE failed in a way that passes (locked, a server error, the
//     network). Both halves are left alone until the next try, a few times.
//   - refused: the server won't move the folder as one, or it can't be asked to.
//     It goes the ordinary way, file by file, and the executor keeps the old
//     copy of every file whose new one the server didn't take.
//   - released: waited long enough; the deletion goes ahead, past the guards.
//
// None of it is saved, and nothing needs to be: the baseline still has the old
// rows, so after a restart the first full pass finds the same folder gone.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/state"
	"github.com/otherworld-dev/othersync/internal/transfer"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// Vars so tests can shorten them.
var (
	folderWait     = 30 * time.Second // how long a big folder's deletion waits for its other half
	folderRetry    = time.Minute      // before the second try of a failed MOVE; doubles each time
	folderLookGap  = 3 * time.Second  // at least this long between looks at a folder still being filled
	folderCaseWait = time.Hour        // between tries of a refused change of capitals
)

// folderTries is how many times a folder's MOVE is tried before its files go
// one by one.
const folderTries = 3

type holdKind int

const (
	holdWaiting holdKind = iota
	holdRetry
	holdRefused
	holdReleased
)

// folderHold is a folder gone from one place that isn't settled yet.
type folderHold struct {
	kind     holdKind
	to       string // its new place, "" while none is known
	until    time.Time
	tries    int
	lastLook time.Time
}

// holds reports whether passes leave the folder alone, both halves. Only a
// look at the folder ends that, never the clock on its own: a pass that
// doesn't look (a server poll) must not be the one that deletes it.
func (h folderHold) holds() bool { return h.kind == holdWaiting || h.kind == holdRetry }

func (e *Engine) folderHold(pk, from string) (folderHold, bool) {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	h, ok := e.folderHolds[pk][from]
	return h, ok
}

func (e *Engine) setFolderHold(pk, from string, h folderHold) {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	if e.folderHolds == nil {
		e.folderHolds = make(map[string]map[string]folderHold)
	}
	if e.folderHolds[pk] == nil {
		e.folderHolds[pk] = make(map[string]folderHold)
	}
	e.folderHolds[pk][from] = h
}

func (e *Engine) clearFolderHold(pk, from string) {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	delete(e.folderHolds[pk], from)
}

// folderHoldsFor returns a copy of a pair's holds.
func (e *Engine) folderHoldsFor(pk string) map[string]folderHold {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	out := make(map[string]folderHold, len(e.folderHolds[pk]))
	for from, h := range e.folderHolds[pk] {
		out[from] = h
	}
	return out
}

// folderRetrying reports whether a MOVE of this pair failed and is to be tried
// again. The server may have done it all the same, which only a full pass can
// tell from someone else deleting one folder and adding another.
func (e *Engine) folderRetrying(pk string) bool {
	for _, h := range e.folderHoldsFor(pk) {
		if h.kind == holdRetry {
			return true
		}
	}
	return false
}

// folderStatus is the status line while a folder is held, or "" when none is:
// its move or deletion hasn't reached the server, so it isn't "Up to date".
func (e *Engine) folderStatus() string {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	for _, holds := range e.folderHolds {
		for from, h := range holds {
			if h.holds() {
				return "Waiting — checking where " + path.Base(from) + " went"
			}
		}
	}
	return ""
}

// dropHeldFolders takes everything in a held folder, old place and new, out of
// a plan. Every pass comes through here, so neither a push nor a poll can send
// the deletion early, or fetch the folder back. Nor does a folder around one
// go: deleting or moving that takes the held one with it. All other actions stay.
//
// Of a folder that goes file by file (refused), only a pass over the whole tree
// (full) may delete the server's old copies. The others don't know which of its
// files are still to be sent.
func (e *Engine) dropHeldFolders(pk string, actions []engine.Action, full bool) []engine.Action {
	var held, refused []string
	for from, h := range e.folderHoldsFor(pk) {
		if h.kind == holdRefused && !full {
			refused = append(refused, from)
		}
		if h.holds() {
			held = append(held, from)
			if h.to != "" {
				held = append(held, h.to)
			}
		}
	}
	if len(held)+len(refused) == 0 {
		return actions
	}
	in := func(p string) bool {
		for _, d := range held {
			if relUnder(p, d) {
				return true
			}
		}
		return false
	}
	around := func(a engine.Action) bool {
		if a.Kind == engine.ActDeleteRemote {
			for _, d := range refused {
				if relUnder(a.Path, d) || relUnder(d, a.Path) {
					return true
				}
			}
		}
		switch a.Kind {
		case engine.ActDeleteRemote, engine.ActDeleteLocal, engine.ActMoveRemote, engine.ActMoveLocal:
			for _, d := range held {
				if relUnder(d, a.Path) {
					return true
				}
			}
		}
		return false
	}
	kept := make([]engine.Action, 0, len(actions))
	for _, a := range actions {
		if in(a.Path) || (a.Dest != "" && in(a.Dest)) || around(a) {
			continue
		}
		kept = append(kept, a)
	}
	if n := len(actions) - len(kept); n > 0 {
		slog.Info("left alone for now: part of a folder that moved or is gone", "actions", n)
	}
	return kept
}

// relocatedFolders is what the executor needs to know about the folders that
// go file by file (transfer.Executor.Relocated).
func (e *Engine) relocatedFolders(pk string) map[string]string {
	var out map[string]string
	for from, h := range e.folderHoldsFor(pk) {
		if h.kind == holdRefused {
			if out == nil {
				out = make(map[string]string)
			}
			out[from] = h.to
		}
	}
	return out
}

// folderMoves is what moveFolders did.
type folderMoves struct {
	moved map[string]string // folders the server moved, old -> new
	// failed counts the MOVEs that didn't go through this pass.
	failed int
	// full: a folder was only partly found, or has to go file by file, which
	// takes a pass over the whole tree.
	full bool
}

func (f *folderMoves) stats() transfer.Stats {
	return transfer.Stats{Moved: len(f.moved), Failed: f.failed}
}

// moveFolders sends the folders that moved on this PC to the server, and
// renames them in the three maps so the plan made from those starts from the
// new names. The maps must cover every gone folder and every new one
// completely. p's excludes are updated when some were inside a moved folder.
// An error means the pass can't go on (signed out, stopped).
func (e *Engine) moveFolders(ctx context.Context, st *state.Store, p *Pair, base map[string]engine.BaselineState, remote map[string]engine.RemoteState, local map[string]engine.LocalState) (folderMoves, error) {
	out := folderMoves{moved: map[string]string{}}
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	// Not before the first sync is complete, and not in the pass after leaving
	// virtual files, where a folder missing here may never have been moved.
	if cloned, err := st.CloneStatus(pk); err != nil || cloned != "done" || e.dirs.IsPostRevert(p.LocalDir) {
		return out, nil
	}
	// Forget what has settled: the folder is back, or its rows are gone.
	if err := e.forgetSettledFolders(st, pk, p.LocalDir); err != nil {
		return out, err
	}
	e.watchMu.Lock()
	watched := e.nudges[pk] != nil && e.watchDone[pk] != nil // someone will ask again
	e.watchMu.Unlock()

	for round := true; round; {
		round = false
		finds := engine.FindFolderMoves(base, remote, local)
		// A folder moved into another one that moved goes second.
		sort.SliceStable(finds, func(i, j int) bool { return finds[i].Whole() && finds[j].Whole() && finds[i].To < finds[j].To })
		settled := make(map[string]folderHold) // old and new places dealt with in this round
		within := func(p string) (folderHold, bool) {
			for d, h := range settled {
				if relUnder(p, d) {
					return h, true
				}
			}
			return folderHold{}, false
		}
		for _, m := range finds {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if _, ok := out.moved[m.From]; ok {
				continue
			}
			if _, ok := within(m.From); ok {
				continue
			}
			h, known := e.folderHold(pk, m.From)
			if !m.Whole() {
				if h.kind == holdRefused && known {
					out.full = true
					continue
				}
				if e.waitForFolder(p, pk, m, h, known, watched) {
					settled[m.From], _ = e.folderHold(pk, m.From)
				} else if m.To != "" || e.parentGone(p.LocalDir, m.From) {
					out.full = true
				}
				continue
			}
			if above, ok := within(m.To); m.To != "" && ok {
				if above.kind == holdReleased {
					round = true // the folder it went into has just moved: next round
				} else {
					above.to = m.To
					e.setFolderHold(pk, m.From, above) // shares that folder's fate
					out.full = out.full || above.kind == holdRefused
				}
				continue
			}
			sameFate := known && h.to == m.To
			switch {
			case sameFate && h.kind == holdRefused:
				out.full = true
				settled[m.To] = h
				continue
			case sameFate && h.kind == holdRetry && time.Now().Before(h.until):
				settled[m.From], settled[m.To] = h, h
				continue
			case !sameFate:
				h = folderHold{}
			}
			h.to = m.To
			caseOnly := strings.EqualFold(m.From, m.To)
			why := e.cannotMoveFolder(st, pk, *p, m, remote)
			if why == "" {
				err := e.moveFolder(ctx, st, p, m, remote)
				if err == nil {
					e.clearFolderHold(pk, m.From)
					engine.RemapFolder(base, remote, m.From, m.To)
					addParents(base, remote, local, m.To)
					ig := e.ignoreFor(*p) // the excludes may have moved with it
					ig.FilterLocal(local)
					out.moved[m.From] = m.To
					out.full = out.full || e.parentGone(p.LocalDir, m.From)
					settled[m.To] = folderHold{kind: holdReleased}
					round = true
					continue
				}
				if ctx.Err() != nil {
					return out, ctx.Err()
				}
				out.failed++
				if syncErrKind(err) == "auth" {
					return out, err
				}
				if h.tries++; h.tries < folderTries && (transport.Retryable(err) || transport.IsLocked(err)) {
					wait := folderRetry << uint(h.tries-1)
					h.kind, h.until = holdRetry, time.Now().Add(wait)
					e.setFolderHold(pk, m.From, h)
					e.lookAgain(pk, *p, wait, m.From, m.To)
					settled[m.From], settled[m.To] = h, h
					slog.Warn("folder move failed, trying again later", "from", m.From, "to", m.To, "in", wait, "err", err)
					continue
				}
				why = err.Error()
			}
			if caseOnly {
				// Never file by file: on a server that sees both names as the
				// same folder, deleting the old one deletes the new.
				h.kind, h.until = holdRetry, time.Now().Add(folderCaseWait)
				e.setFolderHold(pk, m.From, h)
				e.lookAgain(pk, *p, folderCaseWait, m.From, m.To)
				settled[m.From], settled[m.To] = h, h
				slog.Warn("the server did not take a folder's new capitals; leaving the folder alone", "from", m.From, "to", m.To, "why", why)
				continue
			}
			h.kind = holdRefused
			e.setFolderHold(pk, m.From, h)
			settled[m.To] = h
			out.full = true
			slog.Warn("folder cannot be moved on the server in one go; sending its files one by one", "from", m.From, "to", m.To, "why", why)
		}
	}
	return out, nil
}

// parentGone reports whether the folder rel was in is gone too. Its deletion was
// left out of every plan while rel was held (dropHeldFolders), and only a full
// pass plans it again.
func (e *Engine) parentGone(root, rel string) bool {
	d := dirParent(rel)
	if d == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(d)))
	return os.IsNotExist(err)
}

// forgetSettledFolders drops the holds of folders that are back on disk or that
// the baseline no longer has.
func (e *Engine) forgetSettledFolders(st *state.Store, pk, root string) error {
	holds := e.folderHoldsFor(pk)
	if len(holds) == 0 {
		return nil
	}
	froms := make([]string, 0, len(holds))
	for from := range holds {
		froms = append(froms, from)
	}
	rows, err := st.LoadBaselinePaths(pk, froms)
	if err != nil {
		return err
	}
	for from, h := range holds {
		_, tracked := rows[from]
		if _, here := localDirNamed(root, from, []string{h.to}); here || !tracked {
			e.clearFolderHold(pk, from)
		}
	}
	return nil
}

// waitForFolder decides whether the deletion of a folder that has gone, and
// was not found whole anywhere, waits a little. Only one worth waiting for (as
// many files as the bulk-delete guard starts at), only while the pair is
// watched, since the wait ends with being asked again, and only once.
func (e *Engine) waitForFolder(p *Pair, pk string, m engine.FolderMove, h folderHold, known, watched bool) bool {
	now := time.Now()
	for d := dirParent(m.From); d != "" && !known; d = dirParent(d) {
		if a, ok := e.folderHold(pk, d); ok && a.kind == holdReleased {
			return false // it was waited for with the folder it was in
		}
	}
	switch {
	case !known && watched && m.Files >= guardDeleteFloor:
		h = folderHold{kind: holdWaiting, until: now.Add(folderWait)}
		slog.Info("a big folder is gone; waiting a moment in case it moved", "path", m.From, "files", m.Files, "found", m.Same, "at", m.To)
		e.lookAgain(pk, *p, folderWait, m.From, "")
	case known && h.holds() && now.Before(h.until):
	case known && h.holds():
		h.kind = holdReleased
		e.setFolderHold(pk, m.From, h)
		return false
	default:
		return false
	}
	h.to, h.lastLook = m.To, now
	e.setFolderHold(pk, m.From, h)
	return true
}

// cannotMoveFolder says why the server isn't asked to move a folder, or "".
func (e *Engine) cannotMoveFolder(st *state.Store, pk string, p Pair, m engine.FolderMove, remote map[string]engine.RemoteState) string {
	if m.Taken {
		return "the server already has something there"
	}
	if m.Done {
		return ""
	}
	// Into or out of a share or mount the server copies file by file and then
	// deletes, which can stop half way.
	var rows map[string]engine.BaselineState
	mount := func(rel string) string {
		for d := dirParent(rel); d != ""; d = dirParent(d) {
			if rows[d].MountRoot || remote[d].MountRoot {
				return d
			}
		}
		return ""
	}
	var above []string
	for _, rel := range []string{m.From, m.To} {
		for d := dirParent(rel); d != ""; d = dirParent(d) {
			above = append(above, d)
		}
	}
	rows, err := st.LoadBaselinePaths(pk, above)
	if err != nil {
		return err.Error()
	}
	if mount(m.From) != mount(m.To) {
		return "it moved into or out of a shared folder"
	}
	// Names the server won't have, and folders the user blacklisted.
	blset, _ := e.dirs.LoadBlacklist()
	blacklisted := func(rel string) bool {
		return blset[config.PathKey(filepath.Join(p.LocalDir, filepath.FromSlash(rel)))]
	}
	create := []engine.Action{{Kind: engine.ActCreateRemoteDir, Path: m.To}}
	for d := dirParent(m.To); d != ""; d = dirParent(d) {
		if _, tracked := rows[d]; !tracked {
			create = append(create, engine.Action{Kind: engine.ActCreateRemoteDir, Path: d})
		}
	}
	if kept, _ := engine.FilterBlocked(create, e.forbidden.Load(), e.escaper.Load(), blacklisted); len(kept) != len(create) {
		return "its new name can't be synced"
	}
	return ""
}

// moveFolder asks the server for the move and reports it like any action.
func (e *Engine) moveFolder(ctx context.Context, st *state.Store, p *Pair, m engine.FolderMove, remote map[string]engine.RemoteState) error {
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	// A large upload still running from the old place would put its file back there.
	if tl := e.currentLane(); tl != nil {
		tl.stop(func(j *laneJob) bool { return j.pk == pk && (relUnder(j.rel, m.From) || relUnder(j.rel, m.To)) })
	}
	added, err := e.carryExcludes(p, m.From, m.To)
	if err != nil {
		return fmt.Errorf("keep the folders in it that aren't synced: %w", err)
	}
	e.status("Syncing…")
	ex := &transfer.Executor{
		Client: e.client, State: st, PairKey: pk, LocalRoot: p.LocalDir, RemoteRoot: p.RemoteRoot,
		Remote: remote, Escaper: e.escaper.Load(),
	}
	err = ex.MoveFolder(ctx, m.From, m.To, m.Done)
	if err != nil {
		e.dropExcludes(p, added)
	} else {
		slog.Info("folder moved on the server", "from", m.From, "to", m.To, "files", m.Files, "unchanged", m.Same, "already_there", m.Done)
		e.statusIcons.notifySynced(p.LocalDir, m.To)
	}
	e.finishAction(*p, pk, remote, engine.Action{Kind: engine.ActMoveRemote, Path: m.From, Dest: m.To, Reason: "folder moved locally"}, err)
	return err
}

// carryExcludes gives the folders inside from that the user chose not to sync
// the same choice under to, since the server's copies of them move along. It
// returns what it added.
func (e *Engine) carryExcludes(p *Pair, from, to string) ([]string, error) {
	have := make(map[string]bool, len(p.Excludes))
	for _, x := range p.Excludes {
		have[x] = true
	}
	var added []string
	for _, x := range p.Excludes {
		if strings.HasPrefix(x, from+"/") && !have[to+x[len(from):]] {
			added = append(added, to+x[len(from):])
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	if err := e.editPairExcludes(p.LocalDir, func(ex []string) []string { return append(ex, added...) }); err != nil {
		return nil, err
	}
	p.Excludes = append(append([]string(nil), p.Excludes...), added...)
	return added, nil
}

func (e *Engine) dropExcludes(p *Pair, added []string) {
	if len(added) == 0 {
		return
	}
	drop := make(map[string]bool, len(added))
	for _, x := range added {
		drop[x] = true
	}
	without := func(ex []string) []string {
		out := make([]string, 0, len(ex))
		for _, x := range ex {
			if !drop[x] {
				out = append(out, x)
			}
		}
		return out
	}
	if err := e.editPairExcludes(p.LocalDir, without); err != nil {
		slog.Warn("could not take back the excludes of a folder move that failed", "err", err)
	}
	p.Excludes = without(p.Excludes)
}

// addParents puts the folders above rel into a pass's maps, so its plan doesn't
// create the ones the move did, and none of them looks gone when the pass only
// listed rel itself: they hold it, so they are on both sides.
func addParents(base map[string]engine.BaselineState, remote map[string]engine.RemoteState, local map[string]engine.LocalState, rel string) {
	for d := dirParent(rel); d != ""; d = dirParent(d) {
		if _, here := local[d]; !here {
			local[d] = engine.LocalState{Path: d, IsDir: true}
		}
		if _, there := remote[d]; !there {
			remote[d] = engine.RemoteState{Path: d, IsDir: true}
			if _, tracked := base[d]; !tracked {
				base[d] = engine.BaselineState{Path: d, IsDir: true}
			}
		}
	}
}

// lookAgain hands a folder's old and new place back to the pair's watcher
// after a wait, unless the watcher stops first.
func (e *Engine) lookAgain(pk string, p Pair, wait time.Duration, rels ...string) {
	e.watchMu.Lock()
	done := e.watchDone[pk]
	e.watchMu.Unlock()
	if done == nil {
		return
	}
	var abs []string
	for _, rel := range rels {
		if rel != "" {
			abs = append(abs, filepath.Join(p.LocalDir, filepath.FromSlash(rel)))
		}
	}
	go func() {
		t := time.NewTimer(wait + 10*time.Millisecond)
		defer t.Stop()
		select {
		case <-t.C:
			e.nudgeAll(pk, abs)
		case <-done:
		}
	}()
}

// moveChangedFolders is moveFolders for a quick pass: from the changed paths it
// builds the maps for just the folders that are gone and the ones that are new.
// It returns the paths left to sync, with whatever differs inside a moved
// folder added. A batch without a gone folder, nearly all of them, costs one
// look at the baseline.
func (e *Engine) moveChangedFolders(ctx context.Context, st *state.Store, p *Pair, rels []string) ([]string, folderMoves, error) {
	var none folderMoves
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	rows, err := st.LoadBaselinePaths(pk, rels)
	if err != nil {
		return nil, none, err
	}
	ig := e.ignoreFor(*p)
	var gone, fresh []string
	full := false
	for _, rel := range rels {
		if b, tracked := rows[rel]; tracked && b.IsDir && !ig.Match(rel) {
			if _, here := localDirNamed(p.LocalDir, rel, rels); !here {
				gone = append(gone, rel)
			}
		}
	}
	holds := e.folderHoldsFor(pk)
	if len(gone) == 0 && len(holds) == 0 {
		return rels, none, nil
	}
	for _, rel := range rels {
		if _, tracked := rows[rel]; tracked || ig.Match(rel) {
			continue
		}
		// The folder's own event may have come in another batch, so start from
		// the outermost folder that isn't synced yet.
		if isDir, here := localDirNamed(p.LocalDir, rel, rels); here {
			if top := topNewFolder(st, pk, rel, isDir); top != "" && !ig.Match(top) {
				fresh = append(fresh, top)
			}
		}
	}
	for from, h := range holds {
		if !h.holds() {
			continue
		}
		if _, back := localDirNamed(p.LocalDir, from, append(rels, h.to)); back {
			e.clearFolderHold(pk, from) // moved back, or restored
			full = true                 // changes in it were left out meanwhile
			continue
		}
		due := !time.Now().Before(h.until)
		look := due
		for _, f := range fresh {
			look = look || h.to == "" || !relUnder(f, h.to) || time.Since(h.lastLook) >= folderLookGap
		}
		if look {
			gone = append(gone, from)
			if h.to != "" {
				fresh = append(fresh, h.to)
			}
		}
	}
	if len(gone) == 0 {
		return rels, folderMoves{full: full}, nil
	}
	gone, fresh = outermost(gone), outermost(fresh)

	base := make(map[string]engine.BaselineState)
	remote := make(map[string]engine.RemoteState)
	local := make(map[string]engine.LocalState)
	for _, dir := range append(append([]string(nil), gone...), fresh...) {
		under, err := st.LoadBaselineScoped(pk, dir)
		if err != nil {
			return nil, none, err
		}
		own, err := st.LoadBaselinePaths(pk, []string{dir})
		if err != nil {
			return nil, none, err
		}
		for k, b := range own {
			base[k] = b
		}
		for k, b := range under {
			base[k] = b
		}
		ent, found, err := e.client.Stat(ctx, strings.Trim(p.RemoteRoot+"/"+dir, "/"))
		if err != nil {
			if _, tracked := own[dir]; tracked || transport.Retryable(err) {
				return nil, none, fmt.Errorf("stat %q: %w", dir, err)
			}
			continue
		}
		if !found {
			continue
		}
		remote[dir] = remoteStateFrom(dir, ent, own[dir].MountRoot)
		if _, tracked := own[dir]; tracked {
			// What is in it on the server is taken from the baseline, as a
			// pruned scan does; the next scan finds what differs.
			for k, b := range under {
				remote[k] = engine.RemoteState{Path: k, IsDir: b.IsDir, ETag: b.RemoteETag, FileID: b.RemoteFileID, MountRoot: b.MountRoot}
			}
		}
	}
	for _, dir := range fresh {
		fi, err := os.Stat(filepath.Join(p.LocalDir, filepath.FromSlash(dir)))
		if err != nil || !fi.IsDir() {
			continue
		}
		in, err := engine.LocalScanScoped(p.LocalDir, dir)
		if err != nil {
			return nil, none, err // changing under us: the batch is tried again
		}
		in[dir] = engine.LocalState{Path: dir, IsDir: true, MTime: fi.ModTime()}
		ig.FilterLocal(in)
		for k, l := range in {
			local[k] = l
		}
	}

	fm, err := e.moveFolders(ctx, st, p, base, remote, local)
	fm.full = fm.full || full
	if err != nil || len(fm.moved) == 0 {
		return rels, fm, err
	}
	next := make(map[string]struct{})
	for _, rel := range rels {
		next[rel] = struct{}{}
		for from, to := range fm.moved {
			if relUnder(rel, from) || relUnder(rel, to) {
				delete(next, rel)
			}
		}
	}
	for _, to := range fm.moved {
		for k, b := range base {
			l, here := local[k]
			if relUnder(k, to) && (!here || l.IsDir != b.IsDir || (!l.IsDir && engine.LocalFileChanged(l, b))) {
				next[k] = struct{}{}
			}
		}
		for k := range local {
			if _, tracked := base[k]; relUnder(k, to) && !tracked {
				next[k] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(next))
	for rel := range next {
		out = append(out, rel)
	}
	sort.Strings(out)
	fm.full = fm.full || len(out) > maxSyncPaths
	return out, fm, nil
}

// topNewFolder returns the outermost folder on the way to rel, rel included
// when it is one, that has no baseline row, or "" when rel is a file in a
// folder already synced.
func topNewFolder(st *state.Store, pk, rel string, isDir bool) string {
	var above []string
	for d := dirParent(rel); d != ""; d = dirParent(d) {
		above = append(above, d)
	}
	rows, err := st.LoadBaselinePaths(pk, above)
	if err != nil {
		return ""
	}
	top := ""
	if isDir {
		top = rel
	}
	for _, d := range above {
		if _, tracked := rows[d]; tracked {
			break
		}
		top = d
	}
	return top
}

// localDirNamed reports whether rel is on disk and is a folder. Windows finds
// Docs under the name docs too, so when the batch also has the name in other
// capitals, only the one the disk really has counts.
func localDirNamed(root, rel string, rels []string) (isDir, here bool) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Lstat(abs)
	if err != nil {
		return false, false
	}
	for _, o := range rels {
		if o == rel || !strings.EqualFold(o, rel) {
			continue
		}
		names, err := os.ReadDir(filepath.Dir(abs))
		if err != nil {
			break
		}
		for _, n := range names {
			if n.Name() == path.Base(rel) {
				return fi.IsDir(), true
			}
		}
		return false, false
	}
	return fi.IsDir(), true
}

// outermost drops duplicates and every path inside another one.
func outermost(rels []string) []string {
	sorted := append([]string(nil), rels...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) < len(sorted[j]) })
	var out []string
next:
	for _, r := range sorted {
		for _, o := range out {
			if relUnder(r, o) {
				continue next
			}
		}
		out = append(out, r)
	}
	return out
}
