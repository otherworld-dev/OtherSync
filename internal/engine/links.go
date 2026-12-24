package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Links inside a sync folder (junctions, symlinks, mounted volumes) are left
// alone: not followed, not sent, not deleted. What a link leads to is not in
// the sync folder. Read as a file, a junction could never be uploaded and
// clashed with the server's folder of that name on every pass; followed, a
// deletion or a download would land on whatever it points at.
//
// The path a link sits at, and everything beneath it, is therefore out of sync
// on BOTH sides, like an ignored path: a folder the user moved to another drive
// and linked back must not read as deleted here.

// IsLinkEntry is IsLink for a directory entry. It looks at the file itself only
// for the few entries whose type says it could be one.
func IsLinkEntry(d fs.DirEntry) bool {
	if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
		return false
	}
	fi, err := d.Info()
	return err == nil && IsLink(fi)
}

// Links finds the links in a sync folder by path, for the passes that look at
// chosen paths rather than walking the tree. Folders are remembered, so make one
// for each pass. Safe for concurrent use.
type Links struct {
	root string
	mu   sync.Mutex
	dirs map[string]bool // folder -> is a link
}

// NewLinks looks for links beneath root. The root itself may be one.
func NewLinks(root string) *Links {
	return &Links{root: root, dirs: map[string]bool{}}
}

// Find returns the link rel is, or lies beneath, if there is one.
func (l *Links) Find(rel string) (link string, ok bool) {
	rel = strings.Trim(rel, "/")
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' && l.dir(rel[:i]) {
			return rel[:i], true
		}
	}
	if rel != "" && l.isLink(rel) {
		return rel, true
	}
	return "", false
}

func (l *Links) dir(rel string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	is, known := l.dirs[rel]
	if !known {
		is = l.isLink(rel)
		l.dirs[rel] = is
	}
	return is
}

func (l *Links) isLink(rel string) bool {
	fi, err := os.Lstat(filepath.Join(l.root, filepath.FromSlash(rel)))
	return err == nil && IsLink(fi)
}
