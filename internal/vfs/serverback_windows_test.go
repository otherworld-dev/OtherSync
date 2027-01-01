//go:build windows

package vfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/transport"
)

// Deck d1581: an upload held by maintenance goes up when it ends, although no
// reconcile happened during it to notice the outage (which is what #991's
// recovery goes by).
func TestServerBackRetriesAnUploadHeldByMaintenance(t *testing.T) {
	f := installFakeCf(t)
	oldBase, oldMax, oldNow := retryBase, retryMax, retryNowWindow
	retryBase, retryMax, retryNowWindow = time.Hour, time.Hour, 50*time.Millisecond
	t.Cleanup(func() { retryBase, retryMax, retryNowWindow = oldBase, oldMax, oldNow })
	root := t.TempDir()
	doc := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(doc, []byte("edited in maintenance"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.markDirty(doc)
	f.markModified(doc)
	rec := newRecorder()
	rec.uploadFails = 1
	rec.uploadErr = transport.ErrMaintenance
	w := bareWatcher(root, rec.ops())
	defer w.cancel()
	w.handleChange(doc)
	w.mu.Lock()
	_, armed := w.upload[doc]
	w.mu.Unlock()
	if !armed {
		t.Fatal("the held upload was dropped")
	}
	w.ServerBack()
	select {
	case got := <-rec.uploaded:
		if !strings.EqualFold(got, "notes.txt") {
			t.Fatalf("uploaded %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held upload still waits for its hour-long backoff")
	}
	if b, err := os.ReadFile(doc); err != nil || string(b) != "edited in maintenance" {
		t.Errorf("local copy = %q, %v", b, err)
	}
}
