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

// The switch that gave up waiting for a slow pass lets the folders carry on,
// and the next try must still stop everything.
func TestStopFoldersAfterAPassThatWouldNotEnd(t *testing.T) {
	_, e, p, end := slowPass(t)
	key := PairKey(p.LocalDir, p.RemoteRoot)
	if e.StopFolders(20 * time.Millisecond) {
		t.Fatal("reported stopped while the pass was still running")
	}
	if err := e.ReloadPairs(); err != nil {
		t.Fatal(err)
	}
	end()
	waitFor(t, "the folder to be watched again", func() bool {
		watched, _ := watcherEntries(e, key)
		return watched
	})
	_, done := watcherEntries(e, key)
	if !e.StopFolders(20 * time.Second) {
		t.Fatal("the new watcher did not stop")
	}
	select {
	case <-done:
	default:
		t.Fatal("reported stopped with the new watcher still running")
	}
	time.Sleep(200 * time.Millisecond)
	if watched, done := watcherEntries(e, key); watched || done != nil {
		t.Fatal("something started again")
	}
}

// Nor may a watcher that was waiting its turn start after the folders stopped.
func TestStopFoldersDropsAWaitingWatcher(t *testing.T) {
	_, e, p, end := slowPass(t)
	key := PairKey(p.LocalDir, p.RemoteRoot)
	e.stopWatcher(key)
	_ = e.ReloadPairs()
	go func() { time.Sleep(50 * time.Millisecond); end() }()
	if !e.StopFolders(20 * time.Second) {
		t.Fatal("did not stop")
	}
	time.Sleep(200 * time.Millisecond)
	if watched, _ := watcherEntries(e, key); watched {
		t.Fatal("it started after all")
	}
}

// A gate that closes between being asked and the watcher being listed: whoever
// closed it may have looked for watchers already and found none.
func TestAGateClosingAsAWatcherStartsStopsIt(t *testing.T) {
	_, e, p := seededPair(t, 3)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.runCtx = runCtx
	e.watchers, e.watchDone = map[string]context.CancelFunc{}, map[string]chan struct{}{}
	e.triggers, e.triggersFull = map[string]chan struct{}{}, map[string]chan struct{}{}
	e.nudges = map[string]chan string{}
	e.SetPairGate(func(string) string { return "closed" })
	e.startWatcher(p) // the caller had asked while it was still open
	if watched, done := watcherEntries(e, PairKey(p.LocalDir, p.RemoteRoot)); watched || done != nil {
		t.Fatal("a held folder is watched")
	}
}
