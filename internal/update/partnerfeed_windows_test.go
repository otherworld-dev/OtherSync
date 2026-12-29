//go:build windows

package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A partner build can be hosted as plain static files: make-releases.ps1
// writes the "releases" file, and the updater reads it from any web server.
func TestUpdaterReadsStaticPartnerFeed(t *testing.T) {
	dir := t.TempDir()
	msix := filepath.Join(dir, "Acme Cloud-0.5.0.7.msix")
	if err := os.WriteFile(msix, []byte("package"), 0o644); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(notes, []byte("### Fixed\n- \"Café\" folders"), 0o644); err != nil {
		t.Fatal(err)
	}
	const base = "https://downloads.example.com/acme"
	run := func(args ...string) (string, error) {
		c := exec.Command("powershell", append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File",
			filepath.Join("..", "..", "packaging", "whitelabel", "make-releases.ps1"),
			"-MsixPath", msix, "-DisplayName", "Acme Cloud", "-OutDir", dir, "-NotesFile", notes}, args...)...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run("-Version", "0.5.0.7", "-BaseUrl", base+"/"); err != nil {
		t.Fatalf("make-releases.ps1: %v: %s", err, out)
	}
	srv := httptest.NewServer(http.StripPrefix("/acme", http.FileServer(http.Dir(dir))))
	defer srv.Close()

	rel, avail, err := checkAt(context.Background(), srv.URL+"/acme", "v0.5.0.6", false)
	if err != nil || !avail {
		t.Fatalf("no update found: avail=%v err=%v", avail, err)
	}
	a := rel.Asset(".msix")
	if rel.Tag != "v0.5.0.7" || a.DownloadURL != base+"/Acme%20Cloud-0.5.0.7.msix" || a.Size != 7 {
		t.Errorf("release %q, asset %+v", rel.Tag, a)
	}
	if !strings.Contains(rel.Body, `"Café" folders`) {
		t.Errorf("notes = %q", rel.Body)
	}
	if _, avail, err := checkAt(context.Background(), srv.URL+"/acme", "v0.5.0.7", false); err != nil || avail {
		t.Errorf("the same version is offered again: avail=%v err=%v", avail, err)
	}
	// Refused rather than written wrong: a short version would compare as
	// older than the build it names, and the app must not fetch over http.
	for _, bad := range [][]string{{"-Version", "0.5.0", "-BaseUrl", base}, {"-Version", "0.5.0.8", "-BaseUrl", "http://x.example"},
		{"-Version", "0.5.0.8", "-BaseUrl", base + "/a b"}, {"-Version", "0.5.0.8", "-BaseUrl", base + "/(1)"}} { // the app refuses these addresses
		if out, err := run(bad...); err == nil {
			t.Errorf("%v was accepted: %s", bad, out)
		}
	}
}
