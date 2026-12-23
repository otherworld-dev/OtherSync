//go:build dockerint

// Folder moves against a real local Nextcloud, with the real file watcher.
// Opt-in, like internal/transfer's dockerint tests, and only at a server that
// may be written to: NIMBO_IT_URL, NIMBO_IT_USER and NIMBO_IT_PASS have no
// defaults here, and NIMBO_IT_ROOT names a folder there that already holds a
// folder Big with a few thousand files and a folder Other, with more files than
// Big. NIMBO_IT_COPY is a copy of that folder on this PC: both clients start
// from it, as if they had synced it, since a first download is not the point.
//
//	go test -tags dockerint -run DockerFolderMove ./internal/agent/
package agent

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/transport"
)

func dockerEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	url, user, pass, root := os.Getenv("NIMBO_IT_URL"), os.Getenv("NIMBO_IT_USER"), os.Getenv("NIMBO_IT_PASS"), os.Getenv("NIMBO_IT_ROOT")
	if url == "" || root == "" {
		t.Skip("NIMBO_IT_URL and NIMBO_IT_ROOT are not set")
	}
	e, _ := newHookEngine(t, url)
	e.Account = account.Account{ID: "a", ServerURL: url, LoginName: user}
	e.client = transport.New(url, user, pass)
	e.caps = &transport.Capabilities{NotifyPush: &transport.NotifyPush{}} // so a pass does not go on to the notifications
	return e, root
}

func TestDockerFolderMove(t *testing.T) {
	e, root := dockerEngine(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	listing := func() map[string]string { // path -> file id
		m, err := engine.RemoteScan(ctx, e.client, root, engine.ScanOpts{})
		if err != nil {
			t.Fatal(err)
		}
		ids := make(map[string]string, len(m))
		for k, r := range m {
			ids[k] = r.FileID
		}
		return ids
	}
	remote, err := engine.RemoteScan(ctx, e.client, root, engine.ScanOpts{})
	if err != nil {
		t.Fatal(err)
	}
	synced := func(e *Engine) Pair {
		p := Pair{LocalDir: t.TempDir(), RemoteRoot: root}
		if err := os.CopyFS(p.LocalDir, os.DirFS(os.Getenv("NIMBO_IT_COPY"))); err != nil {
			t.Fatal(err)
		}
		local, err := engine.LocalScan(p.LocalDir)
		if err != nil {
			t.Fatal(err)
		}
		var rows []engine.BaselineState
		for k, r := range remote {
			l, ok := local[k]
			if !ok || l.Size != r.Size && !r.IsDir {
				t.Fatalf("%s differs from the copy", k)
			}
			b := engine.BaselineState{Path: k, IsDir: r.IsDir, RemoteETag: r.ETag, RemoteFileID: r.FileID}
			if !r.IsDir {
				body, err := os.ReadFile(filepath.Join(p.LocalDir, filepath.FromSlash(k)))
				if err != nil {
					t.Fatal(err)
				}
				sum := sha1.Sum(body)
				b.LocalSize, b.LocalMTimeNanos, b.ContentSHA1 = l.Size, l.MTime.UnixNano(), hex.EncodeToString(sum[:])
			}
			rows = append(rows, b)
		}
		st, err := e.getStore()
		if err != nil {
			t.Fatal(err)
		}
		pk := PairKey(p.LocalDir, root)
		if err := st.UpsertBaselineBatch(pk, rows); err != nil {
			t.Fatal(err)
		}
		if err := st.SetCloneStatus(pk, "done"); err != nil {
			t.Fatal(err)
		}
		if s, err := e.SyncOnce(ctx, p); err != nil || s.Uploaded+s.Downloaded+s.DelRemote+s.DelLocal+s.Conflicts > 0 {
			t.Fatalf("not in step to begin with: %+v, %v", s, err)
		}
		return p
	}
	p := synced(e)
	e2, _ := dockerEngine(t)
	p2 := synced(e2)

	content := func(dir string) map[string]string {
		out := map[string]string{}
		l, err := engine.LocalScan(dir)
		if err != nil {
			t.Fatal(err)
		}
		for k, s := range l {
			if !s.IsDir {
				b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(k)))
				if err != nil {
					t.Fatal(err)
				}
				out[k] = string(b)
			}
		}
		return out
	}
	before, want := listing(), content(p.LocalDir)
	t.Logf("%d items on the server, %d files here", len(before), len(want))

	e.watchMu.Lock()
	e.runCtx, e.pollInterval = ctx, time.Hour
	e.watchers, e.triggers, e.triggersFull = map[string]context.CancelFunc{}, map[string]chan struct{}{}, map[string]chan struct{}{}
	e.nudges, e.watchDone = map[string]chan string{}, map[string]chan struct{}{}
	e.watchMu.Unlock()
	e.startWatcher(p)
	pk := PairKey(p.LocalDir, root)
	defer e.stopWatcherSync(pk)
	time.Sleep(20 * time.Second) // the startup pass

	at := "Big"
	for _, to := range []string{"Bigger", "Other/In here", "New one/Ünder/Big", "Big", "BIG"} {
		counts := e.client.RequestCounts()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.LocalDir, filepath.FromSlash(to))), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(p.LocalDir, filepath.FromSlash(at)), filepath.Join(p.LocalDir, filepath.FromSlash(to))); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		for {
			rows, _ := e.store.LoadBaselinePaths(pk, []string{at, to})
			if _, old := rows[at]; !old && rows[to].IsDir {
				break
			}
			if time.Since(start) > 10*time.Minute {
				t.Fatalf("%s -> %s never settled", at, to)
			}
			time.Sleep(100 * time.Millisecond)
		}
		took := time.Since(start)
		time.Sleep(3 * time.Second)
		after := e.client.RequestCounts()
		t.Logf("%s -> %s in %v: MOVE %d, PUT %d, DELETE %d, PROPFIND %d", at, to, took.Round(time.Millisecond),
			after["MOVE"]-counts["MOVE"], after["PUT"]-counts["PUT"], after["DELETE"]-counts["DELETE"], after["PROPFIND"]-counts["PROPFIND"])
		if after["MOVE"]-counts["MOVE"] != 1 || after["PUT"] != counts["PUT"] || after["DELETE"] != counts["DELETE"] {
			t.Errorf("%s -> %s was not one MOVE", at, to)
		}
		now := listing()
		for k, id := range before {
			if relUnder(k, "Big") {
				if got := now[to+k[len("Big"):]]; got != id {
					t.Fatalf("%s has file id %q now, had %q", to+k[len("Big"):], got, id)
				}
			} else if now[k] != id {
				t.Fatalf("%s changed", k)
			}
		}
		if _, ok := now[at]; ok {
			t.Errorf("%s is still on the server", at)
		}

		if s, err := e.SyncOnce(ctx, p); err != nil || s.Uploaded+s.DelRemote+s.DelLocal+s.Downloaded+s.Moved > 0 {
			t.Errorf("a full pass still had work: %+v, %v", s, err)
		}
		at = to
		if strings.Contains(to, "/") {
			continue // the other client sees these two and the next as one move
		}

		// The other client.
		counts = e2.client.RequestCounts()
		s, err := e2.syncRemoteDelta(ctx, p2)
		if err != nil {
			t.Fatal(err)
		}
		after = e2.client.RequestCounts()
		t.Logf("  second client: %+v, GET %d, PROPFIND %d", s, after["GET"]-counts["GET"], after["PROPFIND"]-counts["PROPFIND"])
		got := content(p2.LocalDir)
		for k, body := range want {
			if relUnder(k, "Big") {
				k = to + k[len("Big"):]
			}
			if got[k] != body {
				t.Fatalf("second client: %s is %q, want %q", k, got[k], body)
			}
		}
		if len(got) != len(want) || after["GET"] != counts["GET"] {
			t.Errorf("second client: %d files, want %d; %d downloads", len(got), len(want), after["GET"]-counts["GET"])
		}
	}

	// A real deletion still goes, once, after the wait.
	counts := e.client.RequestCounts()
	start := time.Now()
	if err := os.RemoveAll(filepath.Join(p.LocalDir, at)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, there, err := e.client.Stat(ctx, root+"/"+at); err == nil && !there {
			break
		}
		if time.Since(start) > 10*time.Minute {
			t.Fatal("the deletion never reached the server")
		}
		time.Sleep(time.Second)
	}
	after := e.client.RequestCounts()
	t.Log(strings.TrimSpace(fmt.Sprintf("deleted after %v with %d DELETEs", time.Since(start).Round(time.Second), after["DELETE"]-counts["DELETE"])))
}
