//go:build windows

package cfapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows asked for a folder as "\\USERS\...\DOCS", all in capitals, and the
// server only knows "Docs". An ordinary program's path arrives as it is on the
// disk (checked live with .NET opening and renaming in capitals), so this one
// can only be forged.
func TestListingAsksForTheNameOnDisk(t *testing.T) {
	stubExec(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Docs", "Sub é"), 0o755); err != nil {
		t.Fatal(err)
	}
	asked := make(chan string, 1)
	const connKey = int64(0x7F00CA5E)
	providers.Store(connKey, &provider{path: root, list: func(rel string) []PlaceholderInfo { asked <- rel; return nil }})
	t.Cleanup(func() { providers.Delete(connKey) })

	capitals := `\` + strings.ToUpper(strings.TrimPrefix(root, filepath.VolumeName(root)))
	for _, c := range []struct{ path, want string }{
		{capitals, ""},
		{capitals + `\DOCS`, "Docs"},
		{capitals + `\DOCS\SUB É`, "Docs/Sub é"},
		{capitals + `\DOCS\NOT HERE`, "Docs/NOT HERE"},
	} {
		w, err := windows.UTF16PtrFromString(c.path)
		if err != nil {
			t.Fatal(err)
		}
		f := forgeFetch(t, connKey, 44, "", 0, 0)
		*(*uintptr)(unsafe.Pointer(f.info + ciNormalizedPath)) = uintptr(unsafe.Pointer(w))
		fetchPlaceholdersCallback(f.info, f.params)
		select {
		case got := <-asked:
			if got != c.want {
				t.Errorf("%s: the server was asked for %q, want %q", c.path, got, c.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: never listed", c.path)
		}
	}
}
