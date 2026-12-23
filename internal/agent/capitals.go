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
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/state"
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
	defer func() {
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
			if _, both := base[y]; both {
				// The server had both names and this disk one item for them. It
				// dropped one; the item here is the other's now, so only the
				// record goes. What is in it stays and is compared again.
				if sameOnDisk(filepath.Join(p.LocalDir, filepath.FromSlash(x)), filepath.Join(p.LocalDir, filepath.FromSlash(y))) {
					if err := st.DeleteBaselineUnder(pk, x); err != nil {
						return renamed, false, err
					}
					for k := range base {
						if relUnder(k, x) {
							delete(base, k)
						}
					}
				}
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
