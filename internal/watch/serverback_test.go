package watch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

var (
	errFault = errors.New("server returned 503 Service Unavailable")
	errMaint = errors.New("the server is in maintenance")
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func backOptions(t *testing.T, back chan time.Duration, ext chan struct{}, poll time.Duration, onPush func(context.Context) error) Options {
	return Options{Root: t.TempDir(), Debounce: 10 * time.Millisecond, PollInterval: poll, RetryChanges: time.Hour,
		OnPush: onPush, External: ext, ServerBack: back,
		ServerFault: func(err error) bool { return errors.Is(err, errFault) },
		Maintenance: func(err error) bool { return errors.Is(err, errMaint) }}
}

// 19 Dec 2026: passes failed on 502s and 503s, push reconnected at 15:34:11,
// and the next look at the server was at 15:47:46, because the catch-up the
// reconnect asked for was dropped by the backoff. It has to follow promptly.
func TestACatchUpFollowsPushReconnectingAfterServerErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	back, ext := make(chan time.Duration, 1), make(chan struct{}, 1)
	var pushes atomic.Int32
	var up atomic.Bool
	opts := backOptions(t, back, ext, time.Hour, func(context.Context) error {
		pushes.Add(1)
		if !up.Load() {
			return errFault
		}
		return nil
	})
	go func() {
		_ = runLoop(ctx, opts, func(context.Context, []string) error { return nil }, make(chan string))
	}()

	ext <- struct{}{}
	waitFor(t, "the failing pass never ran", func() bool { return pushes.Load() == 1 })
	up.Store(true)
	ext <- struct{}{} // what the reconnect used to send
	time.Sleep(100 * time.Millisecond)
	if n := pushes.Load(); n != 1 {
		t.Fatalf("pushes = %d: an ordinary push got through the backoff", n)
	}
	start := time.Now()
	back <- 150 * time.Millisecond
	waitFor(t, "no catch-up after push reconnected", func() bool { return pushes.Load() == 2 })
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Errorf("the catch-up ran after %v, before its random delay", d)
	}
	ext <- struct{}{}
	waitFor(t, "the backoff outlived a pass that worked", func() bool { return pushes.Load() == 3 })
}

// Deck #1004: a pass that itself brings the server down. Each time the server
// comes back push reconnects, and a free lift every time would be the crash
// loop again. After the first, each lift waits longer.
func TestAServerThatKeepsFailingIsNotAskedAtEveryReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	back, ext := make(chan time.Duration, 1), make(chan struct{}, 1)
	var pushes atomic.Int32
	const base = 400 * time.Millisecond
	opts := backOptions(t, back, ext, base, func(context.Context) error { pushes.Add(1); return errFault })
	go func() {
		_ = runLoop(ctx, opts, func(context.Context, []string) error { return nil }, make(chan string))
	}()
	ext <- struct{}{}
	waitFor(t, "the failing pass never ran", func() bool { return pushes.Load() == 1 })
	start := time.Now()
	for time.Since(start) < 1000*time.Millisecond { // flapping: back every 20 ms
		select {
		case back <- 0:
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Lifts at 0, +400 and then +800 ms. Without the growing gap there would
	// be dozens.
	if n := pushes.Load(); n < 2 || n > 4 {
		t.Errorf("%d passes in a second of reconnecting, want 2 to 4", n)
	}
}

// Local changes made during maintenance are kept and go up when it ends, in
// full, and maintenance doesn't count as failures to back off from.
func TestChangesMadeDuringMaintenanceGoUpWhenItEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	back, ext := make(chan time.Duration, 1), make(chan struct{}, 1)
	events := make(chan string, 4)
	var maint atomic.Bool
	got := make(chan []string, 8)
	opts := backOptions(t, back, ext, time.Hour, func(context.Context) error { return nil })
	var refused atomic.Int32
	go func() {
		_ = runLoop(ctx, opts, func(_ context.Context, c []string) error {
			if c == nil {
				return nil
			}
			if maint.Load() {
				refused.Add(1)
				return errMaint
			}
			got <- c
			return nil
		}, events)
	}()
	maint.Store(true)
	events <- "a.txt"
	waitFor(t, "first change never tried", func() bool { return refused.Load() == 1 })
	events <- "b.txt"
	waitFor(t, "second change never tried", func() bool { return refused.Load() == 2 })
	maint.Store(false)
	back <- 0
	select {
	case c := <-got:
		if len(c) != 2 {
			t.Errorf("sent %v, want both changes", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the changes were not tried again when maintenance ended")
	}
}

// The startup pass is the only one that finds what changed while the app was
// closed. If maintenance stopped it, a full pass follows, not a remote one.
func TestAStartupPassStoppedByMaintenanceIsRunAgainInFull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	back := make(chan time.Duration, 1)
	var full atomic.Int32
	opts := backOptions(t, back, nil, time.Hour, func(context.Context) error { return nil })
	go func() {
		_ = runLoop(ctx, opts, func(_ context.Context, c []string) error {
			if c == nil && full.Add(1) == 1 {
				return errMaint
			}
			return nil
		}, make(chan string))
	}()
	waitFor(t, "no startup pass", func() bool { return full.Load() == 1 })
	back <- 0
	waitFor(t, "the full pass was not run again", func() bool { return full.Load() == 2 })
}
