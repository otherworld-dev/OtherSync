package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/otherworld-dev/othersync/internal/config"
)

const tooMany = "Sync stopped — too many deletions"

// The guard refused a bulk deletion and said so, then the next quiet pass put
// "Up to date" over it while the deletion was still waiting.
func TestTheStatusKeepsSayingAGuardStoppedTheSync(t *testing.T) {
	f, e, p := seededFolderPair(t, "Big", 60)
	big := filepath.Join(p.LocalDir, "Big")
	away := filepath.Join(t.TempDir(), "Big")
	if err := os.Rename(big, away); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.SyncPaths(ctx, p, []string{"Big"}); err == nil {
		t.Fatal("the bulk deletion was not refused")
	}
	if e.lastStatus != tooMany {
		t.Fatalf("status after the refusal = %q", e.lastStatus)
	}

	// A quiet look at the server, then an unrelated edit.
	if _, err := e.syncRemoteDelta(ctx, p); err != nil {
		t.Fatal(err)
	}
	if e.lastStatus != tooMany {
		t.Fatalf("status after a quiet check = %q", e.lastStatus)
	}
	if err := os.WriteFile(filepath.Join(p.LocalDir, "new.txt"), []byte("n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SyncPaths(ctx, p, []string{"new.txt"}); err != nil {
		t.Fatal(err)
	}
	if e.lastStatus != tooMany {
		t.Fatalf("status after an unrelated edit = %q", e.lastStatus)
	}

	// Put back: nothing is waiting to be deleted any more.
	if err := os.Rename(away, big); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SyncPaths(ctx, p, []string{"Big"}); err != nil {
		t.Fatal(err)
	}
	if e.lastStatus != "Up to date" {
		t.Fatalf("status with the folder back = %q", e.lastStatus)
	}
	if d := f.deletePaths(); len(d) != 0 {
		t.Fatalf("deleted on the server: %v", d)
	}
}

// The other way out the message gives: the user deletes it on the server too.
func TestAGuardStopEndsWhenTheServerLosesTheItemsToo(t *testing.T) {
	f, e, p := seededFolderPair(t, "Big", 60)
	if err := os.RemoveAll(filepath.Join(p.LocalDir, "Big")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.SyncPaths(ctx, p, []string{"Big"}); err == nil {
		t.Fatal("the bulk deletion was not refused")
	}
	for _, n := range f.nodeNames() {
		if n == "Big" || filepath.Dir(filepath.FromSlash(n)) == "Big" {
			f.delNode(n)
		}
	}
	f.setNode("", davNode{isDir: true, etag: "e-root2"})
	if _, err := e.SyncOnce(ctx, p); err != nil {
		t.Fatal(err)
	}
	if e.lastStatus != "Up to date" {
		t.Fatalf("status = %q", e.lastStatus)
	}
}

// A removed folder takes its line with it, and a missing folder keeps its own.
func TestAGuardStopGoesWithItsFolder(t *testing.T) {
	_, e, p := seededFolderPair(t, "Big", 60)
	if err := os.RemoveAll(p.LocalDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.LocalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SyncPaths(context.Background(), p, []string{"Big"}); err == nil {
		t.Fatal("deleting everything because the folder is empty was not refused")
	}
	e.status("Up to date")
	if e.lastStatus != "Sync stopped — local folder missing" {
		t.Fatalf("status = %q", e.lastStatus)
	}
	e.forgetPairHealth(PairKey(p.LocalDir, p.RemoteRoot))
	e.status("Up to date")
	if e.lastStatus != "Up to date" {
		t.Fatalf("status with the folder removed from syncing = %q", e.lastStatus)
	}
}

// A folder paused for review: another folder's quiet pass must not hide it.
func TestTheStatusKeepsSayingAFolderIsPausedForReview(t *testing.T) {
	_, e, p := seededFolderPair(t, "Big", 3)
	if err := e.dirs.SavePairs([]config.SyncPair{{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot}}); err != nil {
		t.Fatal(err)
	}
	if err := e.freezePair(p, config.Freeze{Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	e.status("Up to date")
	if e.lastStatus != "Sync paused — needs review" {
		t.Fatalf("status = %q", e.lastStatus)
	}
	if err := e.clearFreeze(p); err != nil {
		t.Fatal(err)
	}
	e.status("Up to date")
	if e.lastStatus != "Up to date" {
		t.Fatalf("status after resuming = %q", e.lastStatus)
	}
}
