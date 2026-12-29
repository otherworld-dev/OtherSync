package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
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

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocalScanLeavesLinksOut(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(other, "deep", "secret.txt"))
	writeFile(t, filepath.Join(root, "docs", "a.txt"))
	linkDir(t, other, filepath.Join(root, "docs", "elsewhere"))

	got, links, err := LocalScanLinks(root, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"docs/elsewhere"}; !reflect.DeepEqual(links, want) {
		t.Errorf("links = %v, want %v", links, want)
	}
	if len(got) != 2 || !got["docs"].IsDir || got["docs/a.txt"].Size != 1 {
		t.Errorf("scan = %v, want docs and docs/a.txt", got)
	}
	for _, scope := range []string{"docs/elsewhere", "docs/elsewhere/deep"} {
		got, links, err := LocalScanLinks(root, scope, nil)
		if err != nil || len(got) != 0 || !reflect.DeepEqual(links, []string{"docs/elsewhere"}) {
			t.Errorf("scan of %s = %v, links %v, %v, want only the link", scope, got, links, err)
		}
	}
}

// The sync folder may itself be a link (kept on another drive): that is the
// user's folder, and reading it as empty would look like everything deleted.
func TestLocalScanWalksARootThatIsALink(t *testing.T) {
	real, at := t.TempDir(), filepath.Join(t.TempDir(), "Sync")
	writeFile(t, filepath.Join(real, "docs", "a.txt"))
	linkDir(t, real, at)
	got, links, err := LocalScanLinks(at, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["docs/a.txt"]; !ok || len(got) != 2 || len(links) != 0 {
		t.Errorf("scan = %v, links = %v", got, links)
	}
}

func TestLinksFind(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(other, "in", "x.txt"))
	writeFile(t, filepath.Join(root, "docs", "a.txt"))
	linkDir(t, other, filepath.Join(root, "docs", "elsewhere"))
	l := NewLinks(root)
	for rel, want := range map[string]string{
		"": "", "docs": "", "docs/a.txt": "", "docs/gone/x": "", "docs/elsewhere-not": "",
		"docs/elsewhere": "docs/elsewhere", "docs/elsewhere/in/x.txt": "docs/elsewhere",
	} {
		if got, ok := l.Find(rel); got != want || ok != (want != "") {
			t.Errorf("Find(%q) = %q, %v, want %q", rel, got, ok, want)
		}
	}
}
