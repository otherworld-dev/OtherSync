package engine

import (
	"path"
	"sort"
	"strings"
)

// A whole folder moved or renamed on this PC. The diff sees it as every file
// under the old name gone and every file under the new name appearing, which
// is a delete and an upload of content the server already has, or at best one
// server MOVE per file. FindFolderMoves recognises the folder itself so one
// MOVE can carry it (Deck d1225).

// folderMovePct is how much of the old folder has to be found unchanged in the
// new place for the two to count as one folder that moved. The rest is what
// was edited, added or removed after the move, which the ordinary diff settles
// file by file once the folder has its new name.
const folderMovePct = 90

// FolderMove is a tracked folder that is gone from this PC, with the new folder
// that holds its files, if one was found.
type FolderMove struct {
	From string
	To   string // "" when no new folder holds any of its files
	// Files is how many files the baseline has under From, Same how many of
	// those are under To with the same relative name and the same content.
	Files, Same int
	// Changed are the files under To, relative to it, that look the same by name,
	// size and time but are not known to hold what the server has. The caller has
	// to have them uploaded: their rows alone would call them unchanged.
	Changed []string
	// Done: the server already has the folder at To, under the same file id. An
	// earlier MOVE went through and its answer, or the app, was lost.
	Done bool
	// Taken: the server has something else at To.
	Taken bool
}

// Whole reports whether To holds the folder rather than some of its files.
func (m FolderMove) Whole() bool {
	return m.To != "" && m.Files > 0 && m.Same*100 >= m.Files*folderMovePct
}

// checkContent leaves in Same only the files known to hold what the server has.
// It stops once too few are left for the folder to count as moved.
func (m *FolderMove) checkContent(files []string, base map[string]BaselineState, local map[string]LocalState, sameContent func(rel string, b BaselineState) bool) {
	times := make(map[int64]int, len(files))
	for _, rel := range files {
		times[base[m.From+"/"+rel].LocalMTimeNanos]++
	}
	left := m.Same
	m.Same = 0
	for _, rel := range files {
		b, to := base[m.From+"/"+rel], m.To+"/"+rel
		if l, ok := local[to]; !ok || l.IsDir || localFileChanged(l, b) {
			continue
		}
		if b.ContentSHA1 != "" && (singledOut(b.LocalMTimeNanos, times) || sameContent(to, b)) {
			m.Same++
			continue
		}
		m.Changed = append(m.Changed, rel)
		if left--; left*100 < m.Files*folderMovePct {
			return
		}
	}
	sort.Strings(m.Changed)
}

// singledOut reports whether a modified time is one no other file of the folder
// has, down to a fraction of a second. A file system writes such a time;
// archives, and anything that sets times itself, use whole seconds.
func singledOut(mtime int64, times map[int64]int) bool {
	return times[mtime] == 1 && mtime%1e9 != 0
}

type fileMark struct {
	name  string
	size  int64
	mtime int64
}

// FindFolderMoves looks for tracked folders that are gone locally and pairs
// each with the untracked local folder that holds its files, recognised by
// relative name, size and modified time, the same signs the diff trusts to
// call a file unchanged. The three maps must cover the folders completely.
//
// Those signs are not enough by themselves. Every file from an archive can carry
// one fixed time, so version 2 of a package looks like version 1 moved. sameContent
// is asked whether the local file at a path holds what a row recorded, for every
// file whose time doesn't single it out (see singledOut).
//
// The result is in path order. A folder found whole is not looked into any
// further; one that is only partly found is followed by the folders in it,
// which may have moved separately. A folder with no match is reported only
// when the folder it was in is still there.
func FindFolderMoves(base map[string]BaselineState, remote map[string]RemoteState, local map[string]LocalState, sameContent func(rel string, b BaselineState) bool) []FolderMove {
	gone := make(map[string]bool)
	for p, b := range base {
		if _, here := local[p]; b.IsDir && !here {
			gone[p] = true
		}
	}
	if len(gone) == 0 {
		return nil
	}
	filesIn := make(map[string][]string) // gone folder -> tracked files at any depth, relative to it
	for p, b := range base {
		if b.IsDir {
			continue
		}
		for d := parentOf(p); d != ""; d = parentOf(d) {
			if gone[d] {
				filesIn[d] = append(filesIn[d], p[len(d)+1:])
			}
		}
	}
	fresh := make(map[fileMark][]string) // new local files by what a move keeps
	for p, l := range local {
		if _, tracked := base[p]; tracked || l.IsDir {
			continue
		}
		k := fileMark{path.Base(p), l.Size, l.MTime.UnixNano()}
		fresh[k] = append(fresh[k], p)
	}

	dirs := make([]string, 0, len(gone))
	for d := range gone {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var out []FolderMove
	moved := make(map[string]bool) // From of the whole ones, whose insides are settled
	taken := make(map[string]bool) // To of the whole ones
	for _, d := range dirs {
		if insideAny(d, moved) {
			continue
		}
		old, onServer := remote[d]
		id := base[d].RemoteFileID
		if onServer && id != "" && old.FileID != "" && old.FileID != id {
			continue // the server has another folder under that name now: not ours to move
		}
		m := FolderMove{From: d, Files: len(filesIn[d])}
		for _, to := range likelyPlaces(d, filesIn[d], base, fresh) {
			if insideAny(to, taken) || taken[to] || !newPlace(d, to, base, local) {
				continue
			}
			same := 0
			for _, rel := range filesIn[d] {
				if l, ok := local[to+"/"+rel]; ok && !l.IsDir && !localFileChanged(l, base[d+"/"+rel]) {
					same++
				}
			}
			if same > m.Same {
				m.To, m.Same = to, same
			}
		}
		if m.Whole() {
			m.checkContent(filesIn[d], base, local, sameContent)
		}
		if m.To != "" {
			if r, there := remote[m.To]; there {
				m.Done = !onServer && r.IsDir && id != "" && r.FileID == id
				m.Taken = !m.Done
			}
		}
		if !onServer && !m.Done {
			continue // gone from the server too: nothing to move
		}
		if m.Whole() {
			moved[d], taken[m.To] = true, true
		}
		if m.To != "" || !insideAny(d, gone) {
			out = append(out, m)
		}
	}
	return out
}

// likelyPlaces names the folders that a sample of from's files point at, best
// first. The sample keeps a folder of any size cheap: only the few places it
// names are then compared in full.
func likelyPlaces(from string, files []string, base map[string]BaselineState, fresh map[fileMark][]string) []string {
	const sample, places = 64, 4
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	step := len(sorted)/sample + 1
	votes := make(map[string]int)
	for i := 0; i < len(sorted); i += step {
		rel := sorted[i]
		b := base[from+"/"+rel]
		for _, p := range fresh[fileMark{path.Base(rel), b.LocalSize, b.LocalMTimeNanos}] {
			if strings.HasSuffix(p, "/"+rel) {
				votes[strings.TrimSuffix(p, "/"+rel)]++
			}
		}
	}
	out := make([]string, 0, len(votes))
	for p := range votes {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if votes[out[i]] != votes[out[j]] {
			return votes[out[i]] > votes[out[j]]
		}
		return out[i] < out[j]
	})
	if len(out) > places {
		out = out[:places]
	}
	return out
}

// newPlace reports whether to is a folder that wasn't synced before and is
// apart from from.
func newPlace(from, to string, base map[string]BaselineState, local map[string]LocalState) bool {
	if _, tracked := base[to]; tracked || !local[to].IsDir {
		return false
	}
	return to != from && !strings.HasPrefix(from, to+"/") && !strings.HasPrefix(to, from+"/")
}

// RemapFolder renames from to to, and everything in it, in a pass's maps after
// the server moved the folder. The folder's own row loses its etag, as
// state.MoveBaselineUnder does, so the next scan lists it once. A map that has
// been renamed already is left as it is.
func RemapFolder(base map[string]BaselineState, remote map[string]RemoteState, from, to string) {
	for p, b := range base {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(base, p)
			b.Path = to + p[len(from):]
			if p == from && b.IsDir {
				b.RemoteETag = ""
			}
			base[b.Path] = b
		}
	}
	for p, r := range remote {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(remote, p)
			r.Path = to + p[len(from):]
			remote[r.Path] = r
		}
	}
}

// insideAny reports whether p is inside a folder of set (not one itself).
func insideAny(p string, set map[string]bool) bool {
	for d := parentOf(p); d != ""; d = parentOf(d) {
		if set[d] {
			return true
		}
	}
	return false
}
