package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/pace"
)

const davMaintenance = `<?xml version="1.0" encoding="utf-8"?>
<d:error xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns">
  <s:exception>OCA\DAV\Exception\ServerMaintenanceMode</s:exception>
  <s:message>System is in maintenance mode.</s:message>
</d:error>`

// maintServer answers like Nextcloud 35 in and out of maintenance.
type maintServer struct {
	mode     atomic.Value // "up" | "maintenance" | "upgrade" | "broken"
	noStatus atomic.Bool  // status.php is blocked by a proxy
	dav      atomic.Int32
	status   atomic.Int32
	authed   atomic.Int32 // status.php requests that carried credentials
}

func (s *maintServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode := s.mode.Load().(string)
	if r.URL.Path == "/status.php" {
		s.status.Add(1)
		if _, _, ok := r.BasicAuth(); ok {
			s.authed.Add(1)
		}
		if s.noStatus.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		maint, upg := "false", "false"
		switch mode {
		case "maintenance":
			maint = "true"
		case "upgrade":
			upg = "true"
		}
		_, _ = io.WriteString(w, `{"installed":true,"maintenance":`+maint+`,"needsDbUpgrade":`+upg+`,"version":"35.0.4.1"}`)
		return
	}
	s.dav.Add(1)
	switch mode {
	case "up":
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`)
	case "maintenance":
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, davMaintenance)
	default: // an upgrade waiting, or a server that is simply broken: both give this
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<d:error xmlns:d="DAV:"><s:message>Service unavailable</s:message></d:error>`)
	}
}

func newMaintServer(t *testing.T, mode string) (*maintServer, *Client) {
	t.Helper()
	s := &maintServer{}
	s.mode.Store(mode)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, New(srv.URL, "u", "p")
}

func shortMaintenance(t *testing.T, waits []time.Duration, settleMin, settle time.Duration) {
	t.Helper()
	w, a, b := maintenanceWaits, maintenanceSettleMin, maintenanceSettle
	maintenanceWaits, maintenanceSettleMin, maintenanceSettle = waits, settleMin, settle
	t.Cleanup(func() { maintenanceWaits, maintenanceSettleMin, maintenanceSettle = w, a, b })
}

// The 1 Jan 2027 burst: one poll sent its PROPFIND four times. Now it is sent
// once, and nothing else is sent at all until the server is back.
func TestMaintenanceStopsAfterOneRequest(t *testing.T) {
	s, c := newMaintServer(t, "maintenance")
	_, err := c.PacedPropFind(context.Background(), "", 1)
	if !IsMaintenance(err) {
		t.Fatalf("err = %v, want ErrMaintenance", err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.PropFind(context.Background(), "x", 1); !IsMaintenance(err) {
				t.Errorf("held request: err = %v", err)
			}
		}()
	}
	wg.Wait()
	if n := s.dav.Load(); n != 1 {
		t.Errorf("%d WebDAV requests reached the server, want 1", n)
	}
	if n := s.status.Load(); n != 0 {
		t.Errorf("%d status checks before one was due, want 0", n)
	}
	if r := c.ListPacer().Rate(); r != pace.DefaultRate {
		t.Errorf("listing rate = %v, want it untouched by maintenance", r)
	}
}

// The callers that tell "could not ask" from "not there" go by these two. An
// error that read as a refusal would have SyncPaths take a path for absent.
func TestMaintenanceStillReadsAsAServerThatCouldNotBeAsked(t *testing.T) {
	_, c := newMaintServer(t, "maintenance")
	for i := range 2 { // as answered, then as held
		_, _, err := c.Stat(context.Background(), "a.txt")
		if !IsMaintenance(err) || !Retryable(err) || StatusCode(err) != 503 || errors.Is(err, ErrNotFound) {
			t.Errorf("try %d: %v: maintenance=%v retryable=%v code=%d", i, err, IsMaintenance(err), Retryable(err), StatusCode(err))
		}
	}
}

func TestMaintenanceIsRecognisedFromTheHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Nextcloud-Maintenance-Mode", "1")
		w.Header().Set("Retry-After", "120") // the web pages send this too
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := New(srv.URL, "u", "p")
	start := time.Now()
	if err := c.UserStatusHeartbeat(context.Background()); !IsMaintenance(err) {
		t.Fatalf("err = %v, want ErrMaintenance", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v; the Retry-After was slept out", d)
	}
}

// While an upgrade waits to run WebDAV says only "Service unavailable", and the
// status page is what tells it from a broken server.
func TestAWaitingUpgradeIsMaintenance(t *testing.T) {
	s, c := newMaintServer(t, "upgrade")
	if _, err := c.PropFind(context.Background(), "", 1); !IsMaintenance(err) {
		t.Fatalf("err = %v, want ErrMaintenance", err)
	}
	if d, st := s.dav.Load(), s.status.Load(); d != 1 || st != 1 {
		t.Errorf("requests: %d WebDAV, %d status; want one of each", d, st)
	}
	if s.authed.Load() != 0 {
		t.Error("the status check sent the account's credentials")
	}
}

// A 503 that isn't maintenance keeps its four tries, and costs one look at the
// status page a minute, not one per try.
func TestAnotherKindOf503IsRetriedAsBefore(t *testing.T) {
	s, c := newMaintServer(t, "broken")
	_, err := c.PropFind(context.Background(), "", 1)
	if IsMaintenance(err) || !errors.Is(err, ErrRetriesExhausted) || StatusCode(err) != 503 {
		t.Fatalf("err = %v, want exhausted retries on a 503", err)
	}
	if d, st := s.dav.Load(), s.status.Load(); d != 4 || st != 1 {
		t.Errorf("requests: %d WebDAV, %d status; want 4 and 1", d, st)
	}
}

// However many things wait, the account makes one check at a time; the gate
// opens once the server says it is back, and requests go through again.
func TestWaitMaintenanceMakesOneSharedCheck(t *testing.T) {
	shortMaintenance(t, []time.Duration{100 * time.Millisecond}, 10*time.Millisecond, 20*time.Millisecond)
	s, c := newMaintServer(t, "maintenance")
	_, _ = c.PropFind(context.Background(), "", 1)
	start := time.Now()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.WaitMaintenance(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	time.Sleep(550 * time.Millisecond)
	s.mode.Store("up")
	wg.Wait()
	// Gaps of 75-125 ms: with ten separate waiters it would be ten times this.
	if n, most := s.status.Load(), int32(time.Since(start)/(75*time.Millisecond))+1; n < 2 || n > most {
		t.Errorf("%d status checks, want between 2 and %d", n, most)
	}
	if c.InMaintenance() {
		t.Error("still held after the wait")
	}
	if _, err := c.PropFind(context.Background(), "", 1); err != nil {
		t.Errorf("request after maintenance: %v", err)
	}
	if n := s.dav.Load(); n != 2 {
		t.Errorf("%d WebDAV requests, want 2 (the first, and the one after)", n)
	}
}

// Hearing the server is back isn't the moment to use it: every client held by
// the same maintenance would arrive at once.
func TestTheGateOpensAfterASettlingWait(t *testing.T) {
	shortMaintenance(t, []time.Duration{time.Millisecond}, 300*time.Millisecond, 301*time.Millisecond)
	s, c := newMaintServer(t, "maintenance")
	_, _ = c.PropFind(context.Background(), "", 1)
	s.mode.Store("up")
	start := time.Now()
	if err := c.WaitMaintenance(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 290*time.Millisecond {
		t.Errorf("opened after %v, want the 300 ms settling wait", d)
	}
}

// "Sync now" looks at once, and skips the settling wait.
func TestCheckMaintenanceNow(t *testing.T) {
	shortMaintenance(t, []time.Duration{time.Hour}, time.Hour, 2*time.Hour)
	s, c := newMaintServer(t, "maintenance")
	_, _ = c.PropFind(context.Background(), "", 1)
	done := make(chan error, 1)
	go func() { done <- c.WaitMaintenance(context.Background()) }()
	s.mode.Store("up")
	c.CheckMaintenanceNow()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check still waits for its hour")
	}
}

// A proxy that blocks the status page must not hold the account for ever: a
// request finds out instead, one per check.
func TestABlockedStatusPageLetsARequestFindOut(t *testing.T) {
	shortMaintenance(t, []time.Duration{20 * time.Millisecond}, time.Millisecond, 2*time.Millisecond)
	s, c := newMaintServer(t, "maintenance")
	s.noStatus.Store(true)
	for i := range 3 {
		if _, err := c.PropFind(context.Background(), "", 1); !IsMaintenance(err) {
			t.Fatalf("round %d: err = %v", i, err)
		}
		if err := c.WaitMaintenance(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.dav.Load(); n != 3 {
		t.Errorf("%d WebDAV requests over three rounds, want 3", n)
	}
	s.mode.Store("up")
	if _, err := c.PropFind(context.Background(), "", 1); err != nil {
		t.Errorf("after maintenance: %v", err)
	}
}

// The gaps between checks grow to five minutes and no further.
func TestMaintenanceChecksGetFurtherApart(t *testing.T) {
	var m maintenance
	now := time.Now()
	for i, want := range []time.Duration{1, 2, 4, 5, 5, 5} {
		want *= time.Minute
		m.checks = i
		m.schedule(now)
		if d := m.next.Sub(now); d < want*3/4 || d > want*5/4 {
			t.Errorf("gap %d = %v, want %v give or take a quarter", i, d, want)
		}
	}
}

func TestAHeldUploadClosesItsBody(t *testing.T) {
	_, c := newMaintServer(t, "maintenance")
	_, _ = c.PropFind(context.Background(), "", 1)
	b := &closeNoter{Reader: strings.NewReader("x")}
	req, err := c.NewRequest(context.Background(), http.MethodPut, c.Server()+"/x", b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DoOnce(req); !IsMaintenance(err) {
		t.Fatalf("err = %v", err)
	}
	if !b.closed {
		t.Error("the request's body was left open")
	}
}

type closeNoter struct {
	io.Reader
	closed bool
}

func (c *closeNoter) Close() error { c.closed = true; return nil }

// Retry waits differ between clients, and stay near the wait they vary.
func TestJitter(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 200 {
		d := Jitter(time.Second)
		if d < 750*time.Millisecond || d > 1250*time.Millisecond {
			t.Fatalf("Jitter(1s) = %v", d)
		}
		seen[d] = true
	}
	if len(seen) < 50 {
		t.Errorf("only %d different waits in 200", len(seen))
	}
	if Jitter(0) != 0 {
		t.Error("Jitter(0) is not 0")
	}
}
