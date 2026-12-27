package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/transfer"
)

// slowPass runs a real watcher on a pair on record, and returns once its first
// pass is under way and will not end, cancelled or not, until end is called.
func slowPass(t *testing.T) (f *fakeDAV, e *Engine, p Pair, end func()) {
	t.Helper()
	f, e, p = seededPair(t, 3)
	if err := e.dirs.SavePairs([]config.SyncPair{{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	first := true // one watcher goroutine at a time, so this needs no lock
	e.onSync = func(Pair, transfer.Stats) {
		if first {
			first = false
			close(entered)
			<-release
		}
	}
	ended := false
	end = func() {
		if !ended {
			ended = true
			close(release)
		}
	}
	runWatcher(t, e, p)
	t.Cleanup(end) // runs before runWatcher's own clean-up, which waits for it
	e.TriggerSync()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("no pass started")
	}
	return f, e, p, end
}

func watcherEntries(e *Engine, key string) (watched bool, done chan struct{}) {
	e.watchMu.Lock()
	defer e.watchMu.Unlock()
	return e.watchers[key] != nil, e.watchDone[key]
}

// A folder stopped and started again while its old pass is still running gets
// one new watcher, after the old one is gone, and that one can be stopped. The
// old goroutine used to wipe the new watcher's entries as it ended: nothing
// could stop it any more, and files deleted after the folder was removed from
// syncing were deleted on the server.
func TestAWatcherStartedOverASlowPassCanBeStopped(t *testing.T) {
	f, e, p, end := slowPass(t)
	key := PairKey(p.LocalDir, p.RemoteRoot)
	_, old := watcherEntries(e, key)

	e.stopWatcher(key)
	if err := e.ReloadPairs(); err != nil {
		t.Fatal(err)
	}
	if watched, done := watcherEntries(e, key); watched || done != old {
		t.Error("a second watcher started while the old pass was running")
	}
	end()
	waitFor(t, "the folder to be watched again", func() bool {
		watched, done := watcherEntries(e, key)
		return watched && done != old
	})
	time.Sleep(100 * time.Millisecond) // anything the old goroutine still does
	watched, done := watcherEntries(e, key)
	if !watched || done == nil {
		t.Fatal("the running watcher is not listed, so nothing can stop it")
	}

	if err := e.RemoveSyncFolder(p.RemoteRoot, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("removing the folder left its watcher running")
	}
	if err := os.Remove(filepath.Join(p.LocalDir, "f001.txt")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // past the watcher's debounce
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deletes) != 0 {
		t.Fatalf("a folder that no longer syncs deleted on the server: %v", f.deletes)
	}
}

// Stopped again before the old pass ended: it stays stopped.
func TestAWaitingWatcherIsNotStartedAfterAStop(t *testing.T) {
	_, e, p, end := slowPass(t)
	key := PairKey(p.LocalDir, p.RemoteRoot)
	_, old := watcherEntries(e, key)
	e.stopWatcher(key)
	_ = e.ReloadPairs()
	e.stopWatcher(key)
	end()
	<-old
	time.Sleep(200 * time.Millisecond)
	if watched, done := watcherEntries(e, key); watched || done != nil {
		t.Fatal("the stopped folder is watched again")
	}
}

// Removed or held back while it waited: the folder is looked at afresh.
func TestAWaitingWatcherAsksAgainWhetherToStart(t *testing.T) {
	for name, change := range map[string]func(e *Engine){
		"removed": func(e *Engine) { _ = e.dirs.SavePairs(nil) },
		"held":    func(e *Engine) { e.SetPairGate(func(string) string { return "held" }) },
	} {
		t.Run(name, func(t *testing.T) {
			_, e, p, end := slowPass(t)
			key := PairKey(p.LocalDir, p.RemoteRoot)
			_, old := watcherEntries(e, key)
			e.stopWatcher(key)
			_ = e.ReloadPairs()
			change(e)
			end()
			<-old
			time.Sleep(200 * time.Millisecond)
			if watched, _ := watcherEntries(e, key); watched {
				t.Fatal("it is watched")
			}
		})
	}
}
