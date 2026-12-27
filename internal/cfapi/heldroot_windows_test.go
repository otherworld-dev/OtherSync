//go:build windows

package cfapi

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A folder on its way back to normal files is connected only for the
// conversion, and can stay registered with nobody connected if a file is in the
// way. Registering it again makes Windows ask for the root's listing afresh, so
// without MarkDirPopulated nobody can open it until the conversion is done.
func TestMarkedRootOpensWithNobodyConnected(t *testing.T) {
	if os.Getenv("NIMBO_CFAPI_LIVE") == "" {
		t.Skip("set NIMBO_CFAPI_LIVE=1 to run against the real Cloud Files API")
	}
	if !Supported() {
		t.Skip("Cloud Files API not available")
	}
	for _, mark := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "heldroot")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = Purge(root) })
		if err := os.WriteFile(filepath.Join(root, "kept.txt"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
		key, err := MountStream(root, "NimboHeldRootTest", "",
			func(context.Context, []byte, int64, int64) (io.ReadCloser, error) { return nil, errors.New("not here") },
			func(string) []PlaceholderInfo { return []PlaceholderInfo{} })
		if err != nil {
			t.Fatalf("MountStream: %v", err)
		}
		if mark {
			if err := MarkDirPopulated(root); err != nil {
				t.Errorf("MarkDirPopulated(root): %v", err)
			}
		}
		Disconnect(root, key)
		// Another process: the provider's own never triggers population.
		out, err := exec.Command("cmd", "/c", "dir", "/b", root).CombinedOutput()
		t.Logf("marked=%v: err=%v out=%q", mark, err, out)
		if opened := err == nil; opened != mark {
			t.Errorf("marked=%v: folder opened = %v", mark, opened)
		}
	}
}
