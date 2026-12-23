package agent

import (
	"context"
	"testing"
	"time"
)

// Before an account's folder changes from real to virtual files (or is
// cleared), its sync passes must have ended, not just been told to.
func TestStopFoldersWaitsForThePassToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e := &Engine{
		watchers:  map[string]context.CancelFunc{"k": cancel},
		triggers:  map[string]chan struct{}{},
		watchDone: map[string]chan struct{}{"k": done},
	}
	if e.StopFolders(20 * time.Millisecond) {
		t.Error("reported stopped while the pass was still running")
	}
	if ctx.Err() == nil {
		t.Error("the watcher was not cancelled")
	}
	// The watcher is gone from the list by now, but its pass is not over.
	go func() { time.Sleep(20 * time.Millisecond); close(done) }()
	if !e.StopFolders(5 * time.Second) {
		t.Error("did not notice the pass ending")
	}
	if !(&Engine{}).StopFolders(time.Millisecond) {
		t.Error("an engine with nothing running is stopped")
	}
}
