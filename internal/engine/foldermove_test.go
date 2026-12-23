package engine

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

type tree struct {
	base   map[string]BaselineState
	remote map[string]RemoteState
	local  map[string]LocalState
}

func newTree() *tree {
	return &tree{map[string]BaselineState{}, map[string]RemoteState{}, map[string]LocalState{}}
}

// synced adds a folder with n files as last synced, on the server and in the
// baseline but not on this PC.
func (tr *tree) synced(dir, id string, n int) {
	tr.base[dir] = BaselineState{Path: dir, IsDir: true, RemoteETag: "e-" + dir, RemoteFileID: id}
	tr.remote[dir] = RemoteState{Path: dir, IsDir: true, ETag: "e-" + dir, FileID: id}
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("%s/f%03d.txt", dir, i)
		tr.base[p] = BaselineState{Path: p, LocalSize: int64(i + 1), LocalMTimeNanos: int64(1000 + i)}
		tr.remote[p] = RemoteState{Path: p, Size: int64(i + 1)}
	}
}

// here puts files from..to of such a folder on this PC under dir.
func (tr *tree) here(dir string, from, to int) {
	tr.local[dir] = LocalState{Path: dir, IsDir: true}
	for i := from; i < to; i++ {
		p := fmt.Sprintf("%s/f%03d.txt", dir, i)
		tr.local[p] = LocalState{Path: p, Size: int64(i + 1), MTime: time.Unix(0, int64(1000+i))}
	}
}

func (tr *tree) find() []FolderMove { return FindFolderMoves(tr.base, tr.remote, tr.local) }

func TestFindFolderMoves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*tree)
		want  []FolderMove
	}{
		{"nothing gone", func(tr *tree) { tr.synced("a", "1", 3); tr.here("a", 0, 3) }, nil},
		{"renamed", func(tr *tree) { tr.synced("a", "1", 3); tr.here("b", 0, 3) },
			[]FolderMove{{From: "a", To: "b", Files: 3, Same: 3}}},
		{"into another folder, renamed", func(tr *tree) {
			tr.synced("p", "9", 0)
			tr.here("p", 0, 0)
			tr.synced("a", "1", 200)
			tr.here("p/b", 0, 200)
		}, []FolderMove{{From: "a", To: "p/b", Files: 200, Same: 200}}},
		{"only the capitals", func(tr *tree) { tr.synced("Docs", "1", 3); tr.here("docs", 0, 3) },
			[]FolderMove{{From: "Docs", To: "docs", Files: 3, Same: 3}}},
		{"deleted", func(tr *tree) { tr.synced("a", "1", 3) }, []FolderMove{{From: "a", Files: 3}}},
		{"still being filled", func(tr *tree) { tr.synced("a", "1", 100); tr.here("b", 0, 40) },
			[]FolderMove{{From: "a", To: "b", Files: 100, Same: 40}}},
		{"an empty folder says nothing", func(tr *tree) { tr.synced("a", "1", 0); tr.here("b", 0, 0) },
			[]FolderMove{{From: "a"}}},
		{"onto a folder that was synced already", func(tr *tree) {
			tr.synced("a", "1", 3)
			tr.synced("b", "2", 0)
			tr.here("b", 0, 3)
		}, []FolderMove{{From: "a", Files: 3}}},
		{"onto one the server has", func(tr *tree) {
			tr.synced("a", "1", 3)
			tr.here("b", 0, 3)
			tr.remote["b"] = RemoteState{Path: "b", IsDir: true, FileID: "77"}
		}, []FolderMove{{From: "a", To: "b", Files: 3, Same: 3, Taken: true}}},
		{"the server moved it already", func(tr *tree) {
			tr.synced("a", "1", 3)
			tr.here("b", 0, 3)
			delete(tr.remote, "a")
			tr.remote["b"] = RemoteState{Path: "b", IsDir: true, FileID: "1"}
		}, []FolderMove{{From: "a", To: "b", Files: 3, Same: 3, Done: true}}},
		{"deleted on the server too", func(tr *tree) {
			tr.synced("a", "1", 3)
			tr.here("b", 0, 3)
			delete(tr.remote, "a")
		}, nil},
		{"the server has another folder by the old name", func(tr *tree) {
			tr.synced("a", "1", 3)
			tr.here("b", 0, 3)
			tr.remote["a"] = RemoteState{Path: "a", IsDir: true, FileID: "50"}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newTree()
			tc.setup(tr)
			if got := tr.find(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// Same names but other sizes or times is another folder, not this one moved.
func TestALookalikeFolderIsNotAMove(t *testing.T) {
	tr := newTree()
	tr.synced("a", "1", 100)
	tr.here("b", 0, 100)
	for p, l := range tr.local {
		if !l.IsDir {
			l.MTime = l.MTime.Add(time.Second)
			tr.local[p] = l
		}
	}
	for _, m := range tr.find() {
		if m.To != "" {
			t.Errorf("matched %+v", m)
		}
	}
}

// A few edits, additions and removals inside don't hide the move; a folder
// that is mostly something else isn't one.
func TestAMoveWithChangesInside(t *testing.T) {
	tr := newTree()
	tr.synced("a", "1", 100)
	tr.here("b", 5, 100) // five deleted
	tr.local["b/new.txt"] = LocalState{Path: "b/new.txt", Size: 5, MTime: time.Unix(5, 0)}
	if m := tr.find(); len(m) != 1 || !m[0].Whole() {
		t.Errorf("5%% missing: %+v", m)
	}
	tr.here("b", 0, 0)
	for i := 5; i < 20; i++ {
		delete(tr.local, fmt.Sprintf("b/f%03d.txt", i))
	}
	if m := tr.find(); len(m) != 1 || m[0].Whole() {
		t.Errorf("20%% missing was called whole: %+v", m)
	}
}

func TestRemapFolder(t *testing.T) {
	tr := newTree()
	tr.synced("a", "1", 1)
	tr.synced("ab", "2", 1)
	RemapFolder(tr.base, tr.remote, "a", "c/d")
	if b := tr.base["c/d"]; b.Path != "c/d" || b.RemoteETag != "" || b.RemoteFileID != "1" {
		t.Errorf("folder row %+v", b)
	}
	if tr.base["c/d/f000.txt"].Path != "c/d/f000.txt" || tr.remote["c/d/f000.txt"].Path != "c/d/f000.txt" {
		t.Error("the file did not come along")
	}
	if len(tr.base) != 4 || tr.base["ab/f000.txt"].Path == "" {
		t.Errorf("rows: %v", tr.base)
	}
}
