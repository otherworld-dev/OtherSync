//go:build windows

package cfapi

import (
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A folder opened while the server was in maintenance made Windows ask for its
// listing about six times a second for half a minute, with the program that
// opened it waiting (seen on the test VM, Deck d1581). It has to be told once.
func TestUnavailableListingFailsTheRequest(t *testing.T) {
	stubExec(t)
	failed := make(chan int64, 1)
	old := execPlaceholdersFail
	execPlaceholdersFail = func(_, transferKey int64) { failed <- transferKey }
	t.Cleanup(func() { execPlaceholdersFail = old })

	root := t.TempDir()
	const connKey = int64(0x7F00CA5F)
	answer := ListUnavailable
	providers.Store(connKey, &provider{path: root, list: func(string) []PlaceholderInfo { return answer }})
	t.Cleanup(func() { providers.Delete(connKey) })

	w, err := windows.UTF16PtrFromString(root + `\Docs`)
	if err != nil {
		t.Fatal(err)
	}
	f := forgeFetch(t, connKey, 45, "", 0, 0)
	*(*uintptr)(unsafe.Pointer(f.info + ciNormalizedPath)) = uintptr(unsafe.Pointer(w))
	fetchPlaceholdersCallback(f.info, f.params)
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was never failed")
	}
}

// Only the sentinel itself means "away": a failed listing, an empty folder and
// a folder holding one file of the same name are all something else.
func TestOnlyTheSentinelIsUnavailable(t *testing.T) {
	if !isListUnavailable(ListUnavailable) {
		t.Error("the sentinel isn't recognised")
	}
	for name, items := range map[string][]PlaceholderInfo{
		"failed": nil, "empty": {}, "one file": {{Name: ListUnavailable[0].Name}},
	} {
		if isListUnavailable(items) {
			t.Errorf("%s: taken for an unavailable server", name)
		}
	}
}
