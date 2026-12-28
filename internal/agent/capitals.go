package agent

// A folder or file whose name changed only in its capitals on the server
// (Deck d1225, live mode; on-demand files have handled it since #984).
//
// Windows has one item where the server's listing shows an old name gone and a
// new one there. Planned as such, the "new" files were found to be here already
// and the "old" ones deleted, which are the same files, and the next pass sent
// that deletion to the server. So before a pass compares anything, the item
// takes the server's spelling here too, on disk and in the baseline.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/state"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// takeServerCapitals renames what the server spells differently, and the pass's
// maps with it (local may be nil). It reports whether anything was renamed, and
// whether that ended a wait: changes made here meanwhile were left out of every
// pass, and only a full one finds them.
// What Windows won't rename now, because something in it is open, is held: every
// pass leaves both names alone until it works.
func (e *Engine) takeServerCapitals(st *state.Store, p *Pair, base map[string]engine.BaselineState, remote map[string]engine.RemoteState, local map[string]engine.LocalState) (renamed, waited bool, err error) {
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	before := make(map[string]bool)
	for x, h := range e.folderHoldsFor(pk) {
		if h.kind == holdCapitals {
			before[x] = true
			e.clearFolderHold(pk, x) // held again below if it still has to be
		}
	}
	failed := make(map[string]bool)
	dropped := false // one of two names went: what is here is compared again
	defer func() {
		waited = waited || dropped
		for x := range before {
			waited = waited || !failed[x]
		}
	}()
	// A folder first, then what is in it: each round handles the names whose
	// folder is spelled right already.
	for again := true; again; {
		again = false
		gone := make(map[string]string) // lower case -> the name the server no longer has
		for x := range base {
			if _, there := remote[x]; !there {
				gone[strings.ToLower(x)] = x
			}
		}
		if len(gone) == 0 {
			return renamed, false, nil
		}
		found := make(map[string][]string) // old name -> the server's
		for y := range remote {
			if x, ok := gone[strings.ToLower(y)]; ok && dirParent(x) == dirParent(y) && base[x].IsDir == remote[y].IsDir {
				found[x] = append(found[x], y)
			}
		}
		olds := make([]string, 0, len(found))
		for x := range found {
			olds = append(olds, x)
		}
		sort.Strings(olds)
		for _, x := range olds {
			y, ok := sameItem(base[x], found[x], remote)
			if !ok || failed[x] {
				continue
			}
			from, to := filepath.Join(p.LocalDir, filepath.FromSlash(x)), filepath.Join(p.LocalDir, filepath.FromSlash(y))
			if !sameOnDisk(from, to) {
				continue // not here, or a disk that keeps the two apart
			}
			if tl := e.currentLane(); tl != nil {
				tl.stop(func(j *laneJob) bool { return j.pk == pk && relUnder(j.rel, x) })
			}
			if err := os.Rename(from, to); err != nil {
				slog.Warn("cannot take over the server's capitals yet; leaving it alone", "from", x, "to", y, "err", err)
				failed[x] = true
				e.setFolderHold(pk, x, folderHold{kind: holdCapitals, to: y})
				for d := dirParent(y); d != ""; d = dirParent(d) {
					r := remote[d]
					r.ETag = "" // listed again next pass, or the new name is not seen again
					remote[d] = r
				}
				continue
			}
			if _, both := base[y]; both {
				// The server had both names, and this disk one item for them. It
				// dropped one, so what is here is the other's now.
				if err := e.dropName(st, *p, x, y, base); err != nil {
					return renamed, false, err
				}
				respell(local, x, y)
				slog.Info("the server dropped one of two names that are one item here", "gone", x, "kept", y)
				renamed, again, dropped = true, true, true
				continue
			}
			if err := st.MoveBaselineUnder(pk, x, y); err != nil {
				return renamed, false, err // the next pass finds the same and does it again
			}
			engine.RemapFolder(base, nil, x, y)
			respell(local, x, y)
			if _, err := e.carryExcludes(p, x, y); err != nil {
				return renamed, false, err
			}
			slog.Info("took over the server's capitals", "from", x, "to", y)
			renamed, again = true, true
		}
	}
	return renamed, false, nil
}

// sameItem picks the server name that the row b went to: the one with its file
// id, or the only one there is.
func sameItem(b engine.BaselineState, names []string, remote map[string]engine.RemoteState) (string, bool) {
	for _, y := range names {
		if b.RemoteFileID != "" && remote[y].FileID == b.RemoteFileID {
			return y, true
		}
	}
	return names[0], len(names) == 1
}

// sameOnDisk reports whether both paths lead to one existing item.
func sameOnDisk(a, b string) bool {
	fa, err := os.Lstat(a)
	if err != nil {
		return false
	}
	fb, err := os.Lstat(b)
	return err == nil && os.SameFile(fa, fb)
}

// dropName forgets the rows of x, a name the server dropped while it kept y, the
// other name of the same item here. Where a file here isn't y's as last synced,
// it may be x's, so y's row goes as well: the two are then compared as strangers,
// and a difference is a conflict, not an edit that replaces y's content.
func (e *Engine) dropName(st *state.Store, p Pair, x, y string, base map[string]engine.BaselineState) error {
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	var unsure []string
	for k, b := range base {
		if b.IsDir || !relUnder(k, y) {
			continue
		}
		if _, had := base[x+k[len(y):]]; !had {
			continue
		}
		fi, err := os.Stat(filepath.Join(p.LocalDir, filepath.FromSlash(k)))
		if err == nil && !fi.IsDir() && engine.LocalFileChanged(engine.LocalState{Path: k, Size: fi.Size(), MTime: fi.ModTime()}, b) {
			unsure = append(unsure, k)
		}
	}
	if len(unsure) > 0 {
		if err := st.DeleteBaselineBatch(pk, unsure); err != nil {
			return err
		}
	}
	if err := st.DeleteBaselineUnder(pk, x); err != nil {
		return err
	}
	for _, k := range unsure {
		delete(base, k)
	}
	for k := range base {
		if relUnder(k, x) {
			delete(base, k)
		}
	}
	return nil
}

// sharedFolder returns a test for paths in a folder that the server, or the
// baseline, has under two names, Docs and docs, while this disk has one folder
// for them. By one of the names everything in it looks gone from here.
func sharedFolder(root string, base map[string]engine.BaselineState, remote map[string]engine.RemoteState) func(rel string) bool {
	var names map[string]map[string]bool // lower case -> the folders so called
	shared := make(map[string]bool)      // lower case -> the answer
	add := func(rel string) {
		low := strings.ToLower(rel)
		if names[low] == nil {
			names[low] = make(map[string]bool)
		}
		names[low][rel] = true
	}
	return func(rel string) bool {
		if names == nil { // only a plan that asks pays for this
			names = make(map[string]map[string]bool)
			for k, b := range base {
				if b.IsDir {
					add(k)
				}
			}
			for k, r := range remote {
				if r.IsDir {
					add(k)
				}
			}
		}
		for d := rel; d != ""; d = dirParent(d) {
			low := strings.ToLower(d)
			is, known := shared[low]
			if !known {
				var all []string
				for n := range names[low] {
					all = append(all, filepath.Join(root, filepath.FromSlash(n)))
				}
				for i := 1; i < len(all); i++ {
					is = is || sameOnDisk(all[0], all[i])
				}
				shared[low] = is
			}
			if is {
				return true
			}
		}
		return false
	}
}

// keepShared takes out of a plan what would delete or rename something in such a
// folder, on either side: it can't tell a file that is gone from one that is
// here by the other name. A renamed file arrives under its new name, and the old
// one stays. left are the paths it left alone.
func keepShared(root string, actions []engine.Action, base map[string]engine.BaselineState, remote map[string]engine.RemoteState) (kept []engine.Action, left []string) {
	shared := sharedFolder(root, base, remote)
	kept = make([]engine.Action, 0, len(actions))
	for _, a := range actions {
		switch a.Kind {
		case engine.ActDeleteRemote, engine.ActDeleteLocal, engine.ActMoveRemote, engine.ActMoveLocal:
			if shared(a.Path) {
				left = append(left, a.Path)
				switch a.Kind {
				case engine.ActMoveRemote:
					kept = append(kept, engine.Action{Kind: engine.ActUpload, Path: a.Dest, Reason: a.Reason})
				case engine.ActMoveLocal:
					kept = append(kept, engine.Action{Kind: engine.ActDownload, Path: a.Dest, Reason: a.Reason})
				}
				continue
			}
		}
		kept = append(kept, a)
	}
	if len(left) > 0 {
		slog.Warn("left alone: the server has their folder under two names that are one folder here", "paths", len(left))
	}
	return kept, left
}

// unsureLost reports whether a quick pass should leave deleting lost, synced
// items the server no longer has, to a full pass. It should when a folder holds
// anything that isn't exactly as last synced, which would go along unsent, or
// when the server has the name, or a folder above it, in other capitals: then
// it is still there, and the item here is the same one.
func (e *Engine) unsureLost(ctx context.Context, st *state.Store, p Pair, lost []string, base map[string]engine.BaselineState) (bool, error) {
	ig := e.ignoreFor(p)
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	for _, rel := range lost {
		if !base[rel].IsDir {
			continue
		}
		rows, err := st.LoadBaselineScoped(pk, rel)
		if err != nil {
			return false, err
		}
		in, err := engine.LocalScanScoped(p.LocalDir, rel)
		if err != nil {
			return false, err
		}
		ig.FilterLocal(in)
		for k, l := range in {
			b, tracked := rows[k]
			if k != rel && (!tracked || b.IsDir != l.IsDir || !l.IsDir && engine.LocalFileChanged(l, b)) {
				return true, nil
			}
		}
	}
	listed := make(map[string]map[string][]string) // folder -> lower case -> its names
	for _, rel := range lost {
		for d := rel; d != ""; d = dirParent(d) {
			dir := dirParent(d)
			names, ok := listed[dir]
			if !ok {
				ents, err := e.client.PropFind(ctx, strings.Trim(p.RemoteRoot+"/"+dir, "/"), 1)
				if err != nil && !errors.Is(err, transport.ErrNotFound) {
					return false, fmt.Errorf("list %q: %w", dir, err)
				}
				names = make(map[string][]string, len(ents))
				for _, ent := range ents {
					name := path.Base(ent.Path)
					if dec, was := e.escaper.Load().Decode(name); was && !ent.IsDir {
						name = dec
					}
					names[strings.ToLower(name)] = append(names[strings.ToLower(name)], name)
				}
				listed[dir] = names
			}
			for _, name := range names[strings.ToLower(path.Base(d))] {
				if name != path.Base(d) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
