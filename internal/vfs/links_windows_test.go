//go:build windows

package vfs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/engine"
)

func junction(t *testing.T, target, link string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
}

// sent is everything the watcher asked the server to change.
func (r *recorder) sent() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.uploads) + len(r.mkdirs) + len(r.deletes) + len(r.moves)
}

// linkedRoot is a cloud folder whose "Docs", a folder the server has too, is
// now a junction to somewhere else holding mine.txt.
func linkedRoot(t *testing.T) (f *fakeCf, rec *recorder, w *Watcher, docs, mine string) {
	t.Helper()
	f = installFakeCf(t)
	root, other := t.TempDir(), t.TempDir()
	mine = filepath.Join(other, "mine.txt")
	if err := os.WriteFile(mine, []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}
	docs = filepath.Join(root, "Docs")
	junction(t, other, docs)
	rec = newRecorder()
	rec.listing = map[string][]cfapi.PlaceholderInfo{"": {ph("Docs", true, "e1", "7")}, "Docs": {ph("a.txt", false, "e2", "8")}}
	w = bareWatcher(root, rec.ops())
	t.Cleanup(w.cancel)
	return f, rec, w, docs, mine
}

// A junction was read as a folder the user had just made and went up as an
// empty one.
func TestALinkIsNotUploaded(t *testing.T) {
	f, rec, w, docs, mine := linkedRoot(t)
	f.markPlain(docs)
	f.markDirty(docs)
	w.handleChange(docs)
	w.reconcileDir("", "")
	if n := rec.sent(); n != 0 {
		t.Errorf("sent %d change(s): mkdirs %v, uploads %v", n, rec.mkdirs, rec.uploads)
	}
	if got := f.createdNames(); len(got) != 0 {
		t.Errorf("created %v over or through the link", got)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("what the link leads to was touched: %v", err)
	}
}

// Taking the link away must not delete the server's folder of that name; it
// comes back here instead.
func TestRemovingALinkDeletesNothingOnTheServer(t *testing.T) {
	f, rec, w, docs, _ := linkedRoot(t)
	w.reconcileDir("", "")
	if err := os.Remove(docs); err != nil {
		t.Fatal(err)
	}
	w.handleDelete(docs)
	if n := rec.sent(); n != 0 {
		t.Fatalf("sent %d change(s): deletes %v", n, rec.deletes)
	}
	if !w.lostEvents.Load() {
		t.Error("no full pass was asked for, so the server's folder would not come back")
	}
	w.reconcileDir("", "")
	if got := f.createdNames(); len(got) != 1 || got[0] != "Docs" {
		t.Errorf("created %v, want the server's Docs", got)
	}

	// It is an ordinary folder from here on: deleting it is a delete (once
	// nothing is in it that this PC never had, which would be kept).
	rec.listing["Docs"] = nil
	if err := os.RemoveAll(docs); err != nil {
		t.Fatal(err)
	}
	w.handleDelete(docs)
	if len(rec.deletes) != 1 {
		t.Errorf("deletes = %v, want the real folder's", rec.deletes)
	}
}

func TestRenamingALinkMovesNothingOnTheServer(t *testing.T) {
	_, rec, w, docs, _ := linkedRoot(t)
	w.handleChange(docs)
	to := docs + "2"
	if err := os.Rename(docs, to); err != nil {
		t.Fatal(err)
	}
	w.handleRename(docs, to)
	w.handleDelete(docs)
	if n := rec.sent(); n != 0 {
		t.Errorf("sent %d change(s): moves %v, deletes %v", n, rec.moves, rec.deletes)
	}
}

// A folder deleted on the server that holds a link: the folder and the link
// go, what the link leads to does not.
func TestPruningAFolderNeverFollowsALink(t *testing.T) {
	installFakeCf(t)
	root, other := t.TempDir(), t.TempDir()
	mine := filepath.Join(other, "mine.txt")
	if err := os.WriteFile(mine, []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(root, "Gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	junction(t, other, filepath.Join(gone, "link"))
	rec := newRecorder()
	w := bareWatcher(root, rec.ops())
	defer w.cancel()
	if w.pruneVanished(gone) {
		t.Error("the folder was kept for the link's sake")
	}
	if _, err := os.Lstat(gone); !os.IsNotExist(err) {
		t.Errorf("the folder is still here: %v", err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("what the link leads to was touched: %v", err)
	}
}

// A share that has gone, holding a link: the link stays with the kept copy, and
// is never handed to the cloud API.
func TestSalvageKeepsALink(t *testing.T) {
	f := installFakeCf(t)
	root, other := t.TempDir(), t.TempDir()
	link := filepath.Join(root, "link")
	junction(t, other, link)
	w := bareWatcher(root, newRecorder().ops())
	defer w.cancel()
	kept, err := w.salvage(root)
	if err != nil || !kept {
		t.Fatalf("salvage = %v, %v", kept, err)
	}
	for _, p := range f.revertedPaths() {
		if p == link {
			t.Error("the link was turned back as if it were a cloud file")
		}
	}
}

func TestScanLeavesLinksOut(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	junction(t, other, filepath.Join(root, "link"))
	plan, err := Scan(root, map[string]engine.RemoteState{}, nil, nil)
	if err != nil || len(plan.Entries) != 0 {
		t.Errorf("plan = %v, %v, want nothing", plan.Entries, err)
	}
}
