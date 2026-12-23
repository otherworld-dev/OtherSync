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
// A folder that is gone with no match in the same batch or scan is a deletion and
// goes at once, past the usual guards. So a move whose two halves come in
// different batches is still a deletion and an upload.
//
// A move that can't be settled at once is remembered per pair in folderHolds:
//
//   - retry: the MOVE failed in a way that passes (locked, a server error, the
//     network). Both halves are left alone until the next try, a few times.
//   - refused: the server won't move the folder as one, or it can't be asked to.
//     It goes the ordinary way, file by file, and the executor keeps the old
//     copy of every file whose new one the server didn't take.
//   - spelling: only the capitals changed and the server didn't take that. On
//     this disk both names are the one folder, so it goes on syncing under the
//     server's spelling, and the MOVE is tried again now and then.
//   - capitals: the other way round, see capitals.go.
//
// None of it is saved, and nothing needs to be: the baseline still has the old
// rows, so after a restart the first full pass finds the same folder moved.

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
	folderRetry    = time.Minute // before the second try of a failed MOVE; doubles each time
	folderCaseWait = time.Hour   // between later tries of a refused change of capitals
)

// folderTries is how many times a folder's MOVE is tried before its files go
// one by one.
const folderTries = 3

type holdKind int

const (
	holdRetry holdKind = iota
	holdRefused
	holdSpelling
	holdCapitals
)

// folderHold is a folder whose move isn't settled yet.
type folderHold struct {
	kind  holdKind
	to    string // its new place
	until time.Time
	tries int
	// stuck: the server said no for good, or too often. Shown in "Can't sync".
	stuck bool
}

// holds reports whether passes leave the folder alone, both halves. Only a
// look at the folder ends that, never the clock on its own: a pass that
// doesn't look (a server poll) must not be the one that deletes it.
func (h folderHold) holds() bool { return h.kind == holdRetry || h.kind == holdCapitals }

func (h folderHold) due() bool { return !time.Now().Before(h.until) }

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
	if back, ok := e.folderHolds[pk][h.to]; ok && back.to == from {
		delete(e.folderHolds[pk], h.to) // never two that point at each other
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

// clearFolderHolds forgets a pair's holds, when it stops syncing.
func (e *Engine) clearFolderHolds(pk string) {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	delete(e.folderHolds, pk)
	delete(e.folderHashes, pk)
}

// folderRetrying reports whether a MOVE of this pair failed and is to be tried
// again. The server may have done it all the same, which only a full pass can
// tell from someone else deleting one folder and adding another. Not for a
// change of capitals, which can take hours: a poll copes with that by itself.
func (e *Engine) folderRetrying(pk string) bool {
	for from, h := range e.folderHoldsFor(pk) {
		if h.kind == holdRetry && !strings.EqualFold(from, h.to) {
			return true
		}
	}
	return false
}

// folderStatus is the status line while a folder is held, or "" when none is:
// its move hasn't gone through, so it isn't "Up to date".
func (e *Engine) folderStatus() string {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	for _, holds := range e.folderHolds {
		for from, h := range holds {
			if h.holds() {
				return "Waiting — " + path.Base(from) + " can't be renamed yet"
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
//
// dropped are the paths left out. They are unfinished work: the folders around
// them must not be recorded as seen, or what changed there on the server is
// never listed again.
func (e *Engine) dropHeldFolders(pk string, actions []engine.Action, full bool) (kept []engine.Action, dropped []string) {
	var held, refused []string
	for from, h := range e.folderHoldsFor(pk) {
		if h.kind == holdRefused && !full {
			refused = append(refused, from)
		}
		if h.holds() {
			held = append(held, from, h.to)
		}
	}
	if len(held)+len(refused) == 0 {
		return actions, nil
	}
	leave := func(a engine.Action) bool {
		takesAll := false // everything inside goes along
		switch a.Kind {
		case engine.ActDeleteRemote, engine.ActDeleteLocal, engine.ActMoveRemote, engine.ActMoveLocal:
			takesAll = true
		}
		for _, d := range held {
			if relUnder(a.Path, d) || (a.Dest != "" && relUnder(a.Dest, d)) || (takesAll && relUnder(d, a.Path)) {
				return true
			}
		}
		for _, d := range refused {
			if a.Kind == engine.ActDeleteRemote && (relUnder(a.Path, d) || relUnder(d, a.Path)) {
				return true
			}
		}
		return false
	}
	kept = make([]engine.Action, 0, len(actions))
	for _, a := range actions {
		if !leave(a) {
			kept = append(kept, a)
			continue
		}
		dropped = append(dropped, a.Path)
		if a.Dest != "" {
			dropped = append(dropped, a.Dest)
		}
	}
	if len(dropped) > 0 {
		slog.Info("left alone for now: part of a folder whose move isn't settled", "paths", len(dropped))
	}
	return kept, dropped
}

// withoutHeld is a pass's listing without the folders in held ones, for
// recording what was seen (maintainDirBaselines). Nothing in those was dealt
// with, and a row for one that is new on the server would say it is here too.
func (e *Engine) withoutHeld(pk string, remote map[string]engine.RemoteState) map[string]engine.RemoteState {
	var held []string
	for from, h := range e.folderHoldsFor(pk) {
		if h.holds() {
			held = append(held, from, h.to)
		}
	}
	if len(held) == 0 {
		return remote
	}
	out := make(map[string]engine.RemoteState, len(remote))
next:
	for rel, r := range remote {
		for _, d := range held {
			if relUnder(rel, d) {
				continue next
			}
		}
		out[rel] = r
	}
	return out
}

// inHeld reports whether rel is in a held folder.
func (e *Engine) inHeld(pk, rel string) bool {
	for from, h := range e.folderHoldsFor(pk) {
		if h.holds() && (relUnder(rel, from) || relUnder(rel, h.to)) {
			return true
		}
	}
	return false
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

// keepInRelocated lists what a deletion of a relocated folder must not take
// along: folders in it that aren't synced, and anything the server has there
// that the baseline doesn't.
func keepInRelocated(relocated map[string]string, excludes []string, base map[string]engine.BaselineState, remote map[string]engine.RemoteState) []string {
	if len(relocated) == 0 {
		return nil
	}
	inside := func(rel string) bool {
		for from := range relocated {
			if strings.HasPrefix(rel, from+"/") {
				return true
			}
		}
		return false
	}
	var keep []string
	for _, x := range excludes {
		if inside(x) {
			keep = append(keep, x)
		}
	}
	for rel := range remote {
		if _, tracked := base[rel]; !tracked && inside(rel) {
			keep = append(keep, rel)
		}
	}
	return keep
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
	defer e.dropFolderHashes(pk)

	if err := e.sendCapitals(ctx, st, p, base, remote, local, &out); err != nil {
		return out, err
	}

	// What became of a folder in this round, by its old and its new name.
	type fate struct {
		moved bool
		h     folderHold
	}
	seen := make(map[string]bool) // From of every folder looked at
	shared := sharedFolder(p.LocalDir, base, remote)
	for round := true; round; {
		round = false
		finds := engine.FindFolderMoves(base, remote, local, func(rel string, b engine.BaselineState) bool {
			sum, err := e.folderHash(ctx, pk, p.LocalDir, rel, local[rel])
			return err == nil && sum == b.ContentSHA1
		})
		if err := ctx.Err(); err != nil {
			return out, err // stopped while hashing: the finds may be short
		}
		// A folder moved into another one that moved goes second.
		sort.SliceStable(finds, func(i, j int) bool { return finds[i].Whole() && finds[j].Whole() && finds[i].To < finds[j].To })
		settled := make(map[string]fate)
		within := func(p string) (fate, bool) {
			for d, f := range settled {
				if relUnder(p, d) {
					return f, true
				}
			}
			return fate{}, false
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
			if m.To != "" && shared(m.From) {
				continue // it may be here by the other name (keepShared)
			}
			h, known := e.folderHold(pk, m.From)
			if !m.Whole() {
				if known && h.kind == holdRetry {
					// It waited for another try, and by now too much in it was
					// edited to be sure of it. One by one then, and the old
					// copies stay until the server has the new ones.
					to := m.To
					if l, here := local[h.to]; to == "" && here && l.IsDir {
						to = h.to
					}
					if to != "" {
						h = folderHold{kind: holdRefused, to: to}
						e.setFolderHold(pk, m.From, h)
					}
				}
				if known && h.kind == holdRefused {
					seen[m.From] = true
				}
				// Partly found: the files that are in the new place are matched one
				// by one, which takes the whole tree. Not found: deleted.
				out.full = out.full || m.To != "" || (known && h.kind == holdRefused)
				continue
			}
			seen[m.From] = true
			if above, ok := within(m.To); ok {
				if above.moved {
					round = true // the folder it went into has just moved: next round
				} else {
					above.h.to = m.To
					e.setFolderHold(pk, m.From, above.h) // shares that folder's fate
					out.full = out.full || above.h.kind == holdRefused
				}
				continue
			}
			sameFate := known && h.to == m.To
			switch {
			case sameFate && h.kind == holdRefused:
				out.full = true
				settled[m.To] = fate{h: h}
				continue
			case sameFate && h.kind == holdRetry && !h.due():
				settled[m.From], settled[m.To] = fate{h: h}, fate{h: h}
				continue
			case !sameFate:
				h = folderHold{}
			}
			h.to = m.To
			why := e.cannotMoveFolder(st, pk, *p, m, remote)
			var err error
			if why == "" {
				if err = e.moveFolder(ctx, st, p, m, base, remote); err == nil {
					e.noteFolderMoved(p, m, base, remote, local, &out)
					settled[m.To] = fate{moved: true}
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
				why = err.Error()
			}
			h.tries++
			// This disk keeps the two spellings apart (sendCapitals handles the
			// ones that don't), but the server may not. Never file by file then:
			// deleting the old name could delete the new.
			caseOnly := strings.EqualFold(m.From, m.To)
			passes := err != nil && (transport.Retryable(err) || transport.IsLocked(err))
			if h.tries < folderTries && passes || caseOnly {
				h.kind, h.stuck = holdRetry, !passes || h.tries >= folderTries
				wait := folderRetry << uint(min(h.tries, folderTries)-1)
				if h.stuck {
					wait = folderCaseWait
				}
				h.until = time.Now().Add(wait)
				e.setFolderHold(pk, m.From, h)
				e.lookAgain(pk, *p, wait, m.From, m.To)
				settled[m.From], settled[m.To] = fate{h: h}, fate{h: h}
				slog.Warn("folder move failed, trying again later", "from", m.From, "to", m.To, "in", wait, "err", why)
				continue
			}
			h.kind = holdRefused
			e.setFolderHold(pk, m.From, h)
			settled[m.To] = fate{h: h}
			out.full = true
			slog.Warn("folder cannot be moved on the server in one go; sending its files one by one", "from", m.From, "to", m.To, "why", why)
		}
	}
	// A folder that waited for its next try and is no longer in its new place
	// either: it was deleted, or taken apart, and no longer waits for anything.
	for from, h := range e.folderHoldsFor(pk) {
		if _, looked := base[from]; h.kind == holdRetry && looked && !seen[from] {
			e.clearFolderHold(pk, from)
			out.full = true
		}
	}
	return out, nil
}

// noteFolderMoved renames a folder the server has just moved in the pass's maps.
func (e *Engine) noteFolderMoved(p *Pair, m engine.FolderMove, base map[string]engine.BaselineState, remote map[string]engine.RemoteState, local map[string]engine.LocalState, out *folderMoves) {
	e.clearFolderHold(PairKey(p.LocalDir, p.RemoteRoot), m.From)
	engine.RemapFolder(base, remote, m.From, m.To)
	addParents(base, remote, local, m.To)
	e.ignoreFor(*p).FilterLocal(local) // the excludes may have moved with it
	out.moved[m.From] = m.To
	out.full = out.full || e.parentGone(p.LocalDir, m.From)
}

// sendCapitals sends the folders whose name changed only in its capitals, on a
// disk where the two names are one folder. There is nothing to recognise: it is
// the same folder. Until the server takes the new spelling the folder goes on
// under the old one: local gets the server's names, so its files sync as ever
// and nothing in it looks gone.
//
// Not when the server has both names, as two folders, or both are synced: then
// neither is the other respelled.
func (e *Engine) sendCapitals(ctx context.Context, st *state.Store, p *Pair, base map[string]engine.BaselineState, remote map[string]engine.RemoteState, local map[string]engine.LocalState, out *folderMoves) error {
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	seen := make(map[string]bool) // each folder once, so the rounds end
	for again := true; again; {
		again = false
		gone := make(map[string]string) // lower case -> the synced folder not here by that name
		for x, b := range base {
			if _, here := local[x]; b.IsDir && !here && !seen[x] {
				gone[strings.ToLower(x)] = x
			}
		}
		if len(gone) == 0 {
			return nil
		}
		var found []engine.FolderMove
		for y, l := range local {
			// Its folder first: one round for each level.
			if x, ok := gone[strings.ToLower(y)]; ok && l.IsDir && x != y && dirParent(x) == dirParent(y) &&
				sameOnDisk(filepath.Join(p.LocalDir, filepath.FromSlash(x)), filepath.Join(p.LocalDir, filepath.FromSlash(y))) {
				found = append(found, engine.FolderMove{From: x, To: y})
			}
		}
		sort.Slice(found, func(i, j int) bool { return found[i].From < found[j].From })
		for _, m := range found {
			if err := ctx.Err(); err != nil {
				return err
			}
			seen[m.From] = true
			old, onServer := remote[m.From]
			now, there := remote[m.To]
			if _, tracked := base[m.To]; tracked || (onServer && there) {
				e.clearFolderHold(pk, m.From)
				continue
			}
			id := base[m.From].RemoteFileID
			m.Done = !onServer && there && now.IsDir && id != "" && now.FileID == id
			if !onServer && !m.Done {
				continue // gone from the server too
			}
			h, known := e.folderHold(pk, m.From)
			if !known || h.kind != holdSpelling || h.to != m.To {
				h = folderHold{kind: holdSpelling, to: m.To}
			}
			if !h.due() {
				respell(local, m.To, m.From)
				again = true
				continue
			}
			why := e.cannotMoveFolder(st, pk, *p, m, remote)
			if onServer && id != "" && old.FileID != "" && old.FileID != id {
				why = "the server has another folder by the old name"
			}
			passes := false
			if why == "" {
				err := e.moveFolder(ctx, st, p, m, base, remote)
				if err == nil {
					e.noteFolderMoved(p, m, base, remote, local, out)
					again = true
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				out.failed++
				if syncErrKind(err) == "auth" {
					return err
				}
				passes = transport.Retryable(err) || transport.IsLocked(err)
				why = err.Error()
			}
			h.tries++
			h.stuck = !passes || h.tries >= folderTries
			wait := folderCaseWait
			if !h.stuck {
				wait = folderRetry << uint(h.tries-1)
				e.lookAgain(pk, *p, wait, m.From, m.To)
			}
			h.until = time.Now().Add(wait)
			e.setFolderHold(pk, m.From, h)
			respell(local, m.To, m.From)
			again = true
			slog.Warn("the server did not take a folder's new capitals; it goes on syncing under the old ones", "from", m.From, "to", m.To, "why", why)
		}
	}
	return nil
}

// respell renames a folder and all in it in a pass's local map.
func respell(local map[string]engine.LocalState, from, to string) {
	for k, l := range local {
		if relUnder(k, from) {
			delete(local, k)
			l.Path = to + k[len(from):]
			local[l.Path] = l
		}
	}
}

// serverSpelling is rel as the server spells it, while a change of capitals
// waits. all includes the ones due for another try.
func (e *Engine) serverSpelling(pk, rel string, all bool) string {
	holds := e.folderHoldsFor(pk)
	// One round per level of folders at most.
	for n, changed := len(holds), true; changed && n > 0; n-- {
		changed = false
		for from, h := range holds {
			if h.kind == holdSpelling && (all || !h.due()) && relUnder(rel, h.to) {
				rel, changed = from+rel[len(h.to):], true
			}
		}
	}
	return rel
}

// refusedCapitals are the "Can't sync" lines for changes of capitals that the
// server keeps refusing.
func (e *Engine) refusedCapitals(pk string) []engine.Blocked {
	var out []engine.Blocked
	for from, h := range e.folderHoldsFor(pk) {
		if h.stuck {
			out = append(out, engine.Blocked{Path: h.to, IsDir: true,
				Reason: "The server didn't accept the new capitals in this folder's name. It is still called " + path.Base(from) + " there."})
		}
	}
	return out
}

// folderHash is the content hash of a file in a folder that may have moved. It
// is remembered while the pair has a move waiting, whose every pass asks again.
func (e *Engine) folderHash(ctx context.Context, pk, root, rel string, l engine.LocalState) (string, error) {
	key := fileVersion{rel, l.Size, l.MTime.UnixNano()}
	e.folderMu.Lock()
	sum, ok := e.folderHashes[pk][key]
	e.folderMu.Unlock()
	if ok {
		return sum, nil
	}
	e.scanTick("Matching moved files… ")
	sum, err := transfer.SHA1FileCtx(ctx, filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	if e.folderHashes == nil {
		e.folderHashes = make(map[string]map[fileVersion]string)
	}
	if e.folderHashes[pk] == nil {
		e.folderHashes[pk] = make(map[fileVersion]string)
	}
	e.folderHashes[pk][key] = sum
	return sum, nil
}

type fileVersion struct {
	rel   string
	size  int64
	mtime int64
}

// dropFolderHashes forgets a pair's hashes once no move of it waits.
func (e *Engine) dropFolderHashes(pk string) {
	e.folderMu.Lock()
	defer e.folderMu.Unlock()
	if len(e.folderHolds[pk]) == 0 {
		delete(e.folderHashes, pk)
	}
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
// the baseline no longer has. Not one that waits to take the server's capitals:
// that folder is here by its old name all along, and takeServerCapitals ends it.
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
		if h.kind == holdCapitals {
			continue
		}
		_, tracked := rows[from]
		if _, here := localDirNamed(root, from, []string{h.to}); here || !tracked {
			e.clearFolderHold(pk, from)
		}
	}
	return nil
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
//
// The files in m.Changed first lose the size and time in their rows. The rows
// move along with the folder, and nothing else says that those files still have
// to be uploaded, even if the app stops right after the MOVE.
func (e *Engine) moveFolder(ctx context.Context, st *state.Store, p *Pair, m engine.FolderMove, base map[string]engine.BaselineState, remote map[string]engine.RemoteState) error {
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	var rows []engine.BaselineState
	for _, rel := range m.Changed {
		b := base[m.From+"/"+rel]
		b.LocalSize, b.LocalMTimeNanos = -1, -1
		base[b.Path] = b
		rows = append(rows, b)
	}
	if len(rows) > 0 {
		if err := st.UpsertBaselineBatch(pk, rows); err != nil {
			return err
		}
	}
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
		if h.kind == holdRefused || h.kind == holdCapitals {
			continue
		}
		if _, back := localDirNamed(p.LocalDir, from, append(rels, h.to)); back {
			e.clearFolderHold(pk, from) // moved back, or restored
			full = true                 // changes in it were left out meanwhile
			continue
		}
		look := h.due()
		for _, f := range fresh {
			look = look || (h.kind == holdRetry && !relUnder(f, h.to)) // it may have moved on
		}
		for _, g := range gone {
			look = look || relUnder(from, g) // the folder it was in is gone too
		}
		if look {
			gone = append(gone, from)
			fresh = append(fresh, h.to)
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
