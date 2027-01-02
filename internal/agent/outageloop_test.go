package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shortOutageWaits(t *testing.T) {
	old := outageWaits
	outageWaits = []time.Duration{200 * time.Millisecond}
	t.Cleanup(func() { outageWaits = old }) // runs after the engine's own clean-up
}

// What changed on the server during an outage arrives soon after it is over,
// though nothing but the server itself says so: there is no push, or push
// stayed connected throughout (Deck d1582).
func TestAServerBackFromAnOutageIsNoticedWithoutPush(t *testing.T) {
	for name, push := range map[string]bool{"no push": false, "push stays connected": true} {
		t.Run(name, func(t *testing.T) {
			shortOutageWaits(t)
			s, e, dir := runOutageEngine(t, push)
			s.mode.Store("error")
			e.TriggerSync()
			eventually(t, "the pass never failed", func() bool { return len(e.PairHealths()) == 1 })
			n := s.refused.Load()
			eventually(t, "the server was never looked at again", func() bool { return s.refused.Load() >= n+2 })

			s.dav.mu.Lock()
			s.dav.nodes["theirs.txt"] = davNode{etag: "e-theirs", body: "from elsewhere"}
			s.dav.nodes[""] = davNode{isDir: true, etag: "e-root-2"}
			s.dav.mu.Unlock()
			s.mode.Store("up")
			start := time.Now()
			eventually(t, "nothing caught up once the server was back", func() bool {
				b, err := os.ReadFile(filepath.Join(dir, "theirs.txt"))
				return err == nil && string(b) == "from elsewhere"
			})
			if push && s.logins.Load() != 1 {
				t.Errorf("push logins = %d: it reconnected, so this proves nothing", s.logins.Load())
			}
			t.Logf("caught up after %v", time.Since(start).Round(10*time.Millisecond))

			eventually(t, "the folder still counts as failing", func() bool { return len(e.PairHealths()) == 0 })
			time.Sleep(300 * time.Millisecond)
			looks := s.looks.Load()
			time.Sleep(700 * time.Millisecond)
			if got := s.looks.Load(); got != looks {
				t.Errorf("%d more looks at a server that works", got-looks)
			}
		})
	}
}

// Deck #1004: the server is up and the listing is what it can't do. One look
// says so, and the pass stays held back.
func TestAServerThatOnlyFailsTheListingIsLeftAlone(t *testing.T) {
	shortOutageWaits(t)
	s, e, _ := runOutageEngine(t, false)
	s.dav.mu.Lock()
	s.dav.nodes[""] = davNode{isDir: true, etag: "e-root-2"}
	s.dav.mu.Unlock()
	s.mode.Store("heavy")
	e.TriggerSync()
	eventually(t, "the pass never failed", func() bool { return len(e.PairHealths()) == 1 })
	time.Sleep(300 * time.Millisecond)
	refused, looks := s.refused.Load(), s.looks.Load()
	if refused == 0 {
		t.Fatal("no listing was refused, so this proves nothing")
	}
	time.Sleep(1500 * time.Millisecond)
	if n := s.refused.Load(); n != refused {
		t.Errorf("%d more listings asked of a server that can't do them", n-refused)
	}
	if n := s.looks.Load(); n != looks {
		t.Errorf("%d more looks at a server known to be up", n-looks)
	}
}
