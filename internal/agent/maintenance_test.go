package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/otherworld-dev/othersync/internal/notify"
	"github.com/otherworld-dev/othersync/internal/transfer"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// outageServer puts a fake Nextcloud behind a switch: "up", "maintenance" (as
// Nextcloud 35 answers WebDAV then), or "error" (a 503 that explains nothing,
// with a status page that says all is well), or "heavy" (only the look at the
// root itself works, every listing fails). It serves notify_push too.
type outageServer struct {
	dav     *fakeDAV
	mode    atomic.Value
	refused atomic.Int32 // WebDAV requests answered 503
	looks   atomic.Int32 // looks at the root itself that worked
	status  atomic.Int32
	puts    atomic.Int32  // uploads to refuse with maintenance, which then begins
	drop    chan struct{} // closes the open websocket
	logins  atomic.Int32  // push logins accepted
}

func (s *outageServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode := s.mode.Load().(string)
	switch {
	case r.URL.Path == "/push/ws":
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for range 2 { // user, password
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
		if mode != "up" { // notify_push asks Nextcloud, which refuses
			_ = conn.Write(r.Context(), websocket.MessageText, []byte("err: Error while sending authentication request to nextcloud: Server error: 503 Service Unavailable"))
			return
		}
		s.logins.Add(1)
		_ = conn.Write(r.Context(), websocket.MessageText, []byte("authenticated"))
		gone := make(chan struct{})
		go func() { // answers pings, and takes the client's "listen" message
			defer close(gone)
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		}()
		select {
		case <-gone:
		case <-s.drop:
		}
	case r.URL.Path == "/status.php":
		s.status.Add(1)
		m := "false"
		if mode == "maintenance" {
			m = "true"
		}
		_, _ = io.WriteString(w, `{"installed":true,"maintenance":`+m+`,"needsDbUpgrade":false}`)
	case !strings.HasPrefix(r.URL.Path, davPrefix):
		w.WriteHeader(http.StatusNotFound) // OCS: not part of this
	default:
		if r.Method == http.MethodPut && s.puts.Load() > 0 && s.puts.Add(-1) >= 0 {
			s.mode.Store("maintenance")
			mode = "maintenance"
		}
		look := r.Method == "PROPFIND" && r.Header.Get("Depth") == "0" && strings.TrimSuffix(r.URL.Path, "/") == strings.TrimSuffix(davPrefix, "/")
		if mode == "up" || mode == "heavy" && look {
			if look {
				s.looks.Add(1)
			}
			s.dav.ServeHTTP(w, r)
			return
		}
		s.refused.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		if mode == "maintenance" {
			_, _ = io.WriteString(w, `<d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns"><s:exception>OCA\DAV\Exception\ServerMaintenanceMode</s:exception></d:error>`)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// runOutageEngine runs a whole engine on a folder in step with the server.
func runOutageEngine(t *testing.T, push bool) (*outageServer, *Engine, string) {
	t.Helper()
	old := crawlStagger
	crawlStagger = func() time.Duration { return 50 * time.Millisecond }
	t.Cleanup(func() { crawlStagger = old })
	s := &outageServer{drop: make(chan struct{}), dav: newFakeDAV(map[string]davNode{
		"":         {isDir: true, etag: "e-root"},
		"keep.txt": {etag: "e-keep", body: "k"},
		"old.txt":  {etag: "e-old", body: "old"},
		"gone.txt": {etag: "e-gone", body: "g"},
	})}
	s.mode.Store("up")
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	e, _ := newHookEngine(t, srv.URL)
	e.caps = &transport.Capabilities{}
	if push {
		e.caps.NotifyPush = &transport.NotifyPush{}
		e.caps.NotifyPush.Websocket = "ws" + strings.TrimPrefix(srv.URL, "http") + "/push/ws"
	}
	e.notifier = notify.New(e.client, "a", "alice")
	e.lockMgr = newLockMgr(e.client, e.dirs, "alice")
	dir := t.TempDir()
	p := Pair{LocalDir: dir}
	for range 2 {
		if _, err := e.SyncOnce(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	synced := make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.Run(ctx, []Pair{p}, func(Pair, transfer.Stats) {
			select {
			case synced <- struct{}{}:
			default:
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-synced:
	case <-time.After(15 * time.Second):
		t.Fatal("the engine's first pass never finished")
	}
	if push {
		eventually(t, "push never connected", func() bool { return s.logins.Load() == 1 })
	}
	time.Sleep(300 * time.Millisecond) // the watcher is armed
	return s, e, dir
}

func (s *outageServer) put(rel string) string {
	s.dav.mu.Lock()
	defer s.dav.mu.Unlock()
	return s.dav.puts[rel]
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Everything done locally while the server is in maintenance is on the server
// afterwards, and nothing local is lost on the way.
func TestLocalEditsDuringMaintenanceAllArrive(t *testing.T) {
	s, e, dir := runOutageEngine(t, false)
	s.mode.Store("maintenance")

	write(t, dir, "new.txt", "made in maintenance")
	eventually(t, "the maintenance was never noticed", e.client.InMaintenance)
	write(t, dir, "old.txt", "edited in maintenance")
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // the watcher reports them, and the passes are held
	if n := s.refused.Load(); n != 1 {
		t.Errorf("%d requests were refused during maintenance, want only the first", n)
	}
	e.diagMu.Lock()
	st := e.lastStatus
	e.diagMu.Unlock()
	if st != MaintenanceStatus {
		t.Errorf("status = %q, want %q", st, MaintenanceStatus)
	}
	if d := s.dav.deletePaths(); len(d) != 0 {
		t.Errorf("deleted on the server during maintenance: %v", d)
	}

	s.mode.Store("up")
	e.client.CheckMaintenanceNow() // the next check, without its minute's wait
	eventually(t, "the new file never went up", func() bool { return s.put("new.txt") == "made in maintenance" })
	eventually(t, "the edit never went up", func() bool { return s.put("old.txt") == "edited in maintenance" })
	eventually(t, "the deletion never went up", func() bool { return len(s.dav.deletePaths()) == 1 })
	for name, want := range map[string]string{"new.txt": "made in maintenance", "old.txt": "edited in maintenance", "keep.txt": "k"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("local %s = %q, %v; want %q", name, b, err, want)
		}
	}
	eventually(t, "the status never cleared", func() bool {
		e.diagMu.Lock()
		defer e.diagMu.Unlock()
		return e.lastStatus == "Up to date"
	})
}

// Maintenance can begin between asking about a file and sending it. The pass
// itself reports no error for a failed upload, so the edit would be forgotten.
func TestAnUploadCutOffByMaintenanceArrives(t *testing.T) {
	s, e, dir := runOutageEngine(t, false)
	s.puts.Store(1)
	write(t, dir, "old.txt", "half sent")
	eventually(t, "the maintenance was never noticed", e.client.InMaintenance)
	time.Sleep(700 * time.Millisecond)
	if got := s.put("old.txt"); got != "" {
		t.Fatalf("uploaded during maintenance: %q", got)
	}
	s.mode.Store("up")
	e.client.CheckMaintenanceNow()
	eventually(t, "the upload was never tried again", func() bool { return s.put("old.txt") == "half sent" })
}

// 19 Dec 2026, end to end: a pass fails on the server's own errors, push drops
// and reconnects, and what changed on the server meanwhile arrives at once
// instead of a backoff later.
func TestPushReconnectingAfterServerErrorsCatchesUp(t *testing.T) {
	s, e, dir := runOutageEngine(t, true)
	s.mode.Store("error")
	e.TriggerSync()
	eventually(t, "the failing pass never gave up", func() bool {
		e.diagMu.Lock()
		defer e.diagMu.Unlock()
		return e.lastStatus == "Offline"
	})
	if n := s.refused.Load(); n != 4 && n != 5 { // outageLoop's look may be in already
		t.Errorf("%d tries against an ordinary 503, want 4", n)
	}
	s.dav.mu.Lock()
	s.dav.nodes["theirs.txt"] = davNode{etag: "e-theirs", body: "from elsewhere"}
	s.dav.nodes[""] = davNode{isDir: true, etag: "e-root-2"}
	s.dav.mu.Unlock()
	s.mode.Store("up")
	e.TriggerSync() // an ordinary push: still held back
	time.Sleep(900 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "theirs.txt")); err == nil {
		t.Fatal("the backoff was not in force, so this proves nothing")
	}
	start := time.Now()
	s.drop <- struct{}{}
	eventually(t, "nothing caught up after push reconnected", func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "theirs.txt"))
		return err == nil && string(b) == "from elsewhere"
	})
	if s.logins.Load() != 2 {
		t.Errorf("push logins = %d, want 2", s.logins.Load())
	}
	t.Logf("caught up %v after push dropped", time.Since(start).Round(10*time.Millisecond))
}

// A first sync waits maintenance out, and doesn't take it for the server
// refusing to list a folder in one go, which it would remember.
func TestAFirstSyncWaitsOutMaintenance(t *testing.T) {
	s := &outageServer{dav: newFakeDAV(cloneTree("Big/x/x1", "Big/y/y1"))}
	s.mode.Store("up")
	var once atomic.Bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Depth") == "infinity" && once.CompareAndSwap(false, true) {
			s.mode.Store("maintenance")
		}
		s.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	e, _ := newHookEngine(t, srv.URL)
	old := crawlStagger
	crawlStagger = func() time.Duration { return 0 }
	defer func() { crawlStagger = old }()
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { _, err := e.SyncOnce(context.Background(), Pair{LocalDir: dir}); done <- err }()
	eventually(t, "the maintenance was never noticed", e.client.InMaintenance)
	s.mode.Store("up")
	e.client.CheckMaintenanceNow()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the first sync never carried on")
	}
	for _, f := range []string{"Big/x/x1", "Big/y/y1"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Error(err)
		}
	}
	s.dav.mu.Lock()
	defer s.dav.mu.Unlock()
	if s.dav.infN["Big"] != 1 {
		t.Errorf("Big was listed whole %d times, want once more after maintenance", s.dav.infN["Big"])
	}
}
