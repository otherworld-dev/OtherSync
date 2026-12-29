package agent

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otherworld-dev/othersync/internal/config"
)

// linkDir makes link lead to the folder target: a junction on Windows, where a
// symlink needs admin rights, a symlink elsewhere.
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
}

func listed(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, en := range ents {
		names = append(names, en.Name())
	}
	return strings.Join(names, " ")
}

// A link the user makes in the sync folder failed every pass: it was read as a
// file nobody could open. It is not synced, and nothing about it is an error.
func TestALinkInTheSyncFolderIsLeftAlone(t *testing.T) {
	f, e, p := seededFolderPair(t, "Docs", 3)
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "mine.txt"), []byte("m"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkDir(t, other, filepath.Join(p.LocalDir, "Docs", "elsewhere"))
	ctx := context.Background()
	if _, err := e.SyncPaths(ctx, p, []string{"Docs", "Docs/elsewhere"}); err != nil {
		t.Fatal(err)
	}
	stats, err := e.SyncOnce(ctx, p)
	if err != nil || stats.Failed != 0 {
		t.Fatalf("pass with a link in the folder: %+v, %v", stats, err)
	}
	if _, err := e.syncRemoteDelta(ctx, p); err != nil {
		t.Fatal(err)
	}
	if puts := f.putPaths(); len(puts) != 0 {
		t.Errorf("sent: %v", puts)
	}
	for _, n := range f.nodeNames() {
		if strings.Contains(n, "elsewhere") {
			t.Errorf("made on the server: %s", n)
		}
	}
	if got := listed(t, filepath.Join(p.LocalDir, "Docs")); got != "elsewhere f000.txt f001.txt f002.txt" {
		t.Errorf("Docs holds %q", got)
	}
	if err := e.dirs.SavePairs([]config.SyncPair{{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot}}); err != nil {
		t.Fatal(err)
	}
	if r := e.SyncFirst(filepath.Join(p.LocalDir, "Docs", "elsewhere")); r.Kind != SyncFirstNotSynced {
		t.Errorf("sync first on a link = %v", r.Kind)
	}
}

// The usual reason for one: a folder moved to another drive and linked back.
// Its files are still wanted, so it is neither a deletion for the server nor a
// place to write the server's files; taking the link away brings them back.
func TestAFolderReplacedByALinkIsNotDeletedOnTheServer(t *testing.T) {
	for _, route := range []string{"quick", "delta", "full"} {
		t.Run(route, func(t *testing.T) {
			f, e, p := seededFolderPair(t, "Docs", 3)
			other := t.TempDir()
			docs := filepath.Join(p.LocalDir, "Docs")
			if err := os.RemoveAll(docs); err != nil {
				t.Fatal(err)
			}
			linkDir(t, other, docs)
			ctx := context.Background()
			names := []string{"Docs", "Docs/f000.txt", "Docs/f001.txt", "Docs/f002.txt"}
			pass := func(what string) {
				t.Helper()
				var err error
				switch what {
				case "quick":
					_, err = e.SyncPaths(ctx, p, names)
				case "delta":
					_, err = e.syncRemoteDelta(ctx, p)
				default:
					_, err = e.SyncOnce(ctx, p)
				}
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}
			pass(route)
			// Someone else edits a file in it and adds one.
			f.setNode("Docs/f000.txt", davNode{etag: "e2", body: "v2"})
			f.setNode("Docs/new.txt", davNode{etag: "e-new", body: "n"})
			f.setNode("Docs", davNode{isDir: true, etag: "e-dir2"})
			f.setNode("", davNode{isDir: true, etag: "e-root2"})
			pass(route)
			pass("full")
			pass("delta")
			if d := f.deletePaths(); len(d) != 0 {
				t.Fatalf("deleted on the server: %v", d)
			}
			if got := listed(t, other); got != "" {
				t.Fatalf("written through the link: %s", got)
			}

			if err := os.Remove(docs); err != nil {
				t.Fatal(err)
			}
			pass("quick")
			pass("delta")
			if d := f.deletePaths(); len(d) != 0 {
				t.Fatalf("taking the link away deleted on the server: %v", d)
			}
			if got := listed(t, docs); got != "f000.txt f001.txt f002.txt new.txt" {
				t.Fatalf("Docs holds %q once the link is gone", got)
			}
		})
	}
}

// A first sync into a folder that already holds a link wrote the server's files
// through it.
func TestAFirstSyncDoesNotWriteThroughALink(t *testing.T) {
	f := newFakeDAV(map[string]davNode{
		"":              {isDir: true, etag: "e-root"},
		"Docs":          {isDir: true, etag: "e-docs"},
		"Docs/a.txt":    {etag: "e-a", body: "a"},
		"Other":         {isDir: true, etag: "e-other"},
		"Other/In":      {isDir: true, etag: "e-in"},
		"Other/In/b.md": {etag: "e-b", body: "b"},
		"Other/c.txt":   {etag: "e-c", body: "c"},
	})
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	e, _ := newHookEngine(t, srv.URL)
	p := Pair{LocalDir: t.TempDir()}
	top, deep := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(p.LocalDir, "Other"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir(t, top, filepath.Join(p.LocalDir, "Docs"))
	linkDir(t, deep, filepath.Join(p.LocalDir, "Other", "In"))
	for i := 0; i < 3; i++ {
		if _, err := e.SyncOnce(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	if a, b := listed(t, top), listed(t, deep); a != "" || b != "" {
		t.Errorf("written through the links: %q, %q", a, b)
	}
	if got := listed(t, filepath.Join(p.LocalDir, "Other")); got != "In c.txt" {
		t.Errorf("Other holds %q", got)
	}
	if d := f.deletePaths(); len(d) != 0 {
		t.Errorf("deleted on the server: %v", d)
	}
}

// A folder holding a link is renamed: one MOVE on the server, whose folder at
// the link's place (sent as an empty one by an earlier version) goes with it.
func TestAMovedFolderHoldingALinkStaysAMove(t *testing.T) {
	for _, route := range []string{"quick", "full"} {
		t.Run(route, func(t *testing.T) {
			f, e, p := seededFolderPair(t, "Docs", 3)
			f.setNode("Docs/link", davNode{isDir: true, etag: "e-link"})
			f.setNode("Docs", davNode{isDir: true, etag: "e-dir2"})
			f.setNode("", davNode{isDir: true, etag: "e-root2"})
			linkDir(t, t.TempDir(), filepath.Join(p.LocalDir, "Docs", "link"))
			ctx := context.Background()
			if _, err := e.SyncOnce(ctx, p); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(p.LocalDir, "Docs"), filepath.Join(p.LocalDir, "Papers")); err != nil {
				t.Fatal(err)
			}
			if route == "quick" {
				if _, err := e.SyncPaths(ctx, p, []string{"Docs", "Papers"}); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				if stats, err := e.SyncOnce(ctx, p); err != nil || stats.Failed != 0 {
					t.Fatalf("%+v, %v", stats, err)
				}
			}
			if d := f.deletePaths(); len(d) != 0 {
				t.Errorf("deleted on the server: %v", d)
			}
			if puts := f.putPaths(); len(puts) != 0 {
				t.Errorf("sent again: %v", puts)
			}
			if got := listed(t, filepath.Join(p.LocalDir, "Papers")); got != "f000.txt f001.txt f002.txt link" {
				t.Errorf("Papers holds %q", got)
			}
		})
	}
}
