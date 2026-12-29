//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestStartFolderRedirected(t *testing.T) {
	for _, c := range []struct {
		name     string
		packaged bool
		store    bool
		build    uint32
		want     bool
	}{
		{"Windows 10 22H2", true, false, 19045, true},
		{"Windows 11", true, false, 22631, false},
		{"Windows 11, from the Store", true, true, 22631, true},
		{"Windows 10, from the Store", true, true, 19045, true},
		{"first build with the exclusion", true, false, 20348, false},
		{"a loose build is never redirected", false, false, 19045, false},
	} {
		if got := startFolderRedirected(c.packaged, c.store, c.build); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPrivateShortcutsDir(t *testing.T) {
	local, roaming := `C:\Users\x\AppData\Local`, `C:\Users\x\AppData\Roaming`
	real := filepath.Join(roaming, `Microsoft\Windows\Start Menu\Programs\Nimbo Apps`)
	want := `C:\Users\x\AppData\Local\Packages\Nimbo_abc\LocalCache\Roaming\Microsoft\Windows\Start Menu\Programs\Nimbo Apps`
	if got := privateShortcutsDir(local, roaming, "Nimbo_abc", real); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, c := range [][4]string{
		{local, roaming, "", real},           // not packaged
		{local, roaming, "Nimbo_abc", ""},    // no Start menu
		{local, roaming, "Nimbo_abc", `C:\`}, // not under AppData: must never be guessed at
		{local, roaming, "Nimbo_abc", roaming},
	} {
		if got := privateShortcutsDir(c[0], c[1], c[2], c[3]); got != "" {
			t.Errorf("privateShortcutsDir(%q) = %q, want none", c, got)
		}
	}
}

// The script itself, run the way the task runs it but on temp folders: every
// file moves, the private copy wins, attributes survive and the private folder
// goes. The names have characters PowerShell would read as a pattern or a quote.
func TestSettleScriptMovesEverything(t *testing.T) {
	root := t.TempDir()
	real, private := filepath.Join(root, "real [x] o'brien’s Apps"), filepath.Join(root, "private [x] o'brien’s Apps")
	put := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(private, "Notes.lnk", "new")
	put(private, "Dépôt [1].lnk", "accent")
	put(private, `.icons\notes.4.ico`, "icon")
	put(private, "desktop.ini", "name")
	put(real, "Notes.lnk", "old")
	put(real, "Mail.lnk", "kept")
	setAttr(filepath.Join(private, ".icons"), windows.FILE_ATTRIBUTE_HIDDEN, true)
	setAttr(filepath.Join(private, "desktop.ini"), windows.FILE_ATTRIBUTE_HIDDEN|windows.FILE_ATTRIBUTE_SYSTEM, true)
	setAttr(filepath.Join(real, "Notes.lnk"), windows.FILE_ATTRIBUTE_READONLY, true)
	setAttr(private, windows.FILE_ATTRIBUTE_READONLY, true) // as labelShortcutsFolder leaves it

	runSettle(t, real, private)

	for name, want := range map[string]string{
		"Notes.lnk": "new", "Dépôt [1].lnk": "accent", `.icons\notes.4.ico`: "icon", "desktop.ini": "name", "Mail.lnk": "kept",
	} {
		if b, err := os.ReadFile(filepath.Join(real, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	if dirExists(private) {
		t.Error("the private folder is still there, so Windows would keep writing to it")
	}
	if p, _ := windows.UTF16PtrFromString(filepath.Join(real, ".icons")); p != nil {
		if at, err := windows.GetFileAttributes(p); err != nil || at&windows.FILE_ATTRIBUTE_HIDDEN == 0 {
			t.Errorf("the icon folder lost its hidden attribute: %x %v", at, err)
		}
	}
	runSettle(t, real, private) // and again with nothing to do
	if !dirExists(real) {
		t.Error("a second run removed the real folder")
	}
}

// A path given with a short name, like C:\Users\RUNNER~1, is listed back in full.
// The names were cut at the wrong place and the files moved under odd ones.
func TestSettleScriptFromAShortPath(t *testing.T) {
	long := filepath.Join(t.TempDir(), "a long folder name")
	if err := os.MkdirAll(filepath.Join(long, "private", ".icons"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Notes.lnk", `.icons\notes.4.ico`} {
		if err := os.WriteFile(filepath.Join(long, "private", name), []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := windows.UTF16PtrFromString(long)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf))); err != nil || n == 0 {
		t.Fatalf("no short path: %v", err)
	}
	short := windows.UTF16ToString(buf)
	if filepath.Base(short) == filepath.Base(long) {
		t.Skip("this drive has no short names")
	}
	runSettle(t, filepath.Join(short, "real"), filepath.Join(short, "private"))
	for _, name := range []string{"Notes.lnk", `.icons\notes.4.ico`} {
		if b, err := os.ReadFile(filepath.Join(long, "real", name)); err != nil || string(b) != "new" {
			t.Errorf("%s = %q, %v; want it moved under its own name", name, b, err)
		}
	}
}

// A file something has open can't be moved. It must stay where it is.
func TestSettleScriptNeverLosesAFile(t *testing.T) {
	root := t.TempDir()
	real, private := filepath.Join(root, "real"), filepath.Join(root, "private")
	if err := os.MkdirAll(private, 0o755); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(private, "Held.lnk")
	if err := os.WriteFile(held, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, _ := windows.UTF16PtrFromString(held)
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	runSettle(t, real, private)
	_ = windows.CloseHandle(h)
	if b, err := os.ReadFile(held); err != nil || string(b) != "held" {
		t.Errorf("the held file is gone: %q, %v", b, err)
	}
	if !holdsShortcut(private) {
		t.Error("holdsShortcut misses the shortcut left behind, so nothing would retry it")
	}
}

// A private file that can't even be read must not cost the real one of the same
// name: it used to be deleted to make room before the move was tried.
func TestSettleScriptKeepsTheRealFileWhenThePrivateOneIsLocked(t *testing.T) {
	root := t.TempDir()
	real, private := filepath.Join(root, "real"), filepath.Join(root, "private")
	for dir, body := range map[string]string{real: "old", private: "new"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Notes.lnk"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := windows.UTF16PtrFromString(filepath.Join(private, "Notes.lnk"))
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	runSettle(t, real, private)
	_ = windows.CloseHandle(h)
	for dir, want := range map[string]string{real: "old", private: "new"} {
		if b, err := os.ReadFile(filepath.Join(dir, "Notes.lnk")); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v; want %q", filepath.Base(dir), b, err, want)
		}
	}
}

func runSettle(t *testing.T, real, private string) {
	t.Helper()
	ps1 := filepath.Join(t.TempDir(), "settle.ps1")
	if err := os.WriteFile(ps1, append([]byte("\xEF\xBB\xBF"), settleScript(real, private)...), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ps1)
	hideConsole(c)
	if out, err := c.CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("script: %v: %s", err, out)
	}
}
