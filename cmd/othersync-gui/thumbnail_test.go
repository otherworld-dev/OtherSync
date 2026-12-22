package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/transport"
)

type fakePreviews struct {
	propfinds atomic.Int32
	previews  atomic.Int32
	inFlight  atomic.Int32
	maxSeen   atomic.Int32
	entry     transport.Entry
	propErr   error
	prevErr   error
	hold      chan struct{} // when set, Preview waits on it
}

func (f *fakePreviews) PropFind(ctx context.Context, p string, depth int) ([]transport.Entry, error) {
	f.propfinds.Add(1)
	if depth != 0 {
		return nil, errors.New("thumbnail lookups must be Depth: 0")
	}
	if f.propErr != nil {
		return nil, f.propErr
	}
	return []transport.Entry{f.entry}, nil
}

func (f *fakePreviews) Preview(ctx context.Context, id string, px int) ([]byte, error) {
	f.previews.Add(1)
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		m := f.maxSeen.Load()
		if n <= m || f.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	if f.hold != nil {
		select {
		case <-f.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.prevErr != nil {
		return nil, f.prevErr
	}
	return []byte(id + "@" + string(rune('0'+px%10))), nil
}

func TestThumbFetcherLooksUpIDOnce(t *testing.T) {
	var f thumbFetcher
	src := &fakePreviews{entry: transport.Entry{FileID: "42"}}
	for i := 0; i < 3; i++ {
		if got := f.fetch(context.Background(), src, "acct", "/Photos/a.jpg", 256); string(got) != "42@6" {
			t.Fatalf("fetch = %q", got)
		}
	}
	if n := src.propfinds.Load(); n != 1 {
		t.Errorf("PROPFINDs = %d, want 1 (file id cached)", n)
	}
	if n := src.previews.Load(); n != 3 {
		t.Errorf("previews = %d, want 3", n)
	}
}

func TestThumbFetcherIDCacheIsPerAccount(t *testing.T) {
	var f thumbFetcher
	a := &fakePreviews{entry: transport.Entry{FileID: "1"}}
	b := &fakePreviews{entry: transport.Entry{FileID: "2"}}
	if got := f.fetch(context.Background(), a, "A", "/x.jpg", 96); string(got) != "1@6" {
		t.Fatalf("A = %q", got)
	}
	if got := f.fetch(context.Background(), b, "B", "/x.jpg", 96); string(got) != "2@6" {
		t.Errorf("B = %q (another account's file id was reused)", got)
	}
}

func TestThumbFetcherNoThumbnail(t *testing.T) {
	cases := map[string]*fakePreviews{
		"lookup fails":   {propErr: errors.New("offline")},
		"no file id":     {entry: transport.Entry{}},
		"is a directory": {entry: transport.Entry{FileID: "7", IsDir: true}},
		"no preview":     {entry: transport.Entry{FileID: "7"}, prevErr: errors.New("404")},
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			var f thumbFetcher
			if got := f.fetch(context.Background(), src, "acct", "/a.bin", 256); got != nil {
				t.Errorf("fetch = %q, want nil", got)
			}
		})
	}
}

func TestThumbFetcherCapsConcurrency(t *testing.T) {
	var f thumbFetcher
	src := &fakePreviews{entry: transport.Entry{FileID: "9"}, hold: make(chan struct{})}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.fetch(context.Background(), src, "acct", "/a.jpg", 256)
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(src.hold)
	wg.Wait()
	if m := src.maxSeen.Load(); m > thumbFetchers {
		t.Errorf("%d previews ran at once, cap is %d", m, thumbFetchers)
	}
}

func TestThumbFetcherGivesUpWhenQueueTimesOut(t *testing.T) {
	var f thumbFetcher
	src := &fakePreviews{entry: transport.Entry{FileID: "9"}, hold: make(chan struct{})}
	defer close(src.hold)
	// Fill every slot with requests that never finish.
	for i := 0; i < thumbFetchers; i++ {
		go f.fetch(context.Background(), src, "acct", "/busy.jpg", 256)
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := f.fetch(ctx, src, "acct", "/waiting.jpg", 256); got != nil {
		t.Errorf("fetch = %q, want nil", got)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("queued fetch took %v after its deadline", d)
	}
}
