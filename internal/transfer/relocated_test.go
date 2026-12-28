package transfer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/state"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// A folder went from Old to New and goes file by file. Whatever stops the file
// in New from reaching the server, the server's copy in Old stays, and so does
// the folder around it. A file that has nothing waiting still goes.
func TestTheOldCopyStaysUntilTheNewOneIsThere(t *testing.T) {
	const newer, older = time.Hour, -time.Hour
	conflict := engine.Action{Kind: engine.ActConflict, Path: "New/doc.txt"}
	upload := engine.Action{Kind: engine.ActUpload, Path: "New/doc.txt"}
	for _, tc := range []struct {
		name      string
		act       *engine.Action
		policy    ConflictPolicy
		get, put  int // status to refuse with
		unsent    string
		restarted bool // Relocated is lost
		stopped   bool
		mtime     time.Duration
		goes      bool
	}{
		{name: "sent", act: &upload, goes: true},
		{name: "upload refused", act: &upload, put: 403},
		{name: "stopped before its turn", act: &upload, stopped: true},
		{name: "left out of the plan", unsent: "New/doc.txt"},
		{name: "the folder left out of the plan", unsent: "New"},
		{name: "its conflicted copy left out", unsent: "New/doc (conflicted copy 2026-08-16 000722).txt"},
		{name: "waiting for the user", act: &conflict, policy: PolicyAsk},
		{name: "waiting for the user, after a restart", act: &conflict, policy: PolicyAsk, restarted: true},
		{name: "ask, the check fails", act: &conflict, policy: PolicyAsk, get: 403},
		{name: "newest, the check fails", act: &conflict, policy: PolicyNewest, get: 403},
		{name: "newest is ours, refused", act: &conflict, policy: PolicyNewest, put: 403, mtime: newer},
		{name: "newest is ours", act: &conflict, policy: PolicyNewest, mtime: newer, goes: true},
		{name: "newest is theirs, ours is kept too", act: &conflict, policy: PolicyNewest, mtime: older, goes: true},
		{name: "newest is theirs, ours is refused", act: &conflict, policy: PolicyNewest, put: 403, mtime: older},
		{name: "keep both", act: &conflict, policy: PolicyAuto, goes: true},
		{name: "keep both, refused", act: &conflict, policy: PolicyAuto, put: 403},
		{name: "keep both, their copy can't be read", act: &conflict, policy: PolicyAuto, get: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			var mu sync.Mutex
			var deleted, sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rel := r.URL.Path[strings.Index(r.URL.Path, "/files/u/")+len("/files/u/"):]
				mu.Lock()
				defer mu.Unlock()
				switch r.Method {
				case http.MethodGet:
					if tc.get != 0 {
						w.WriteHeader(tc.get)
						return
					}
					_, _ = w.Write([]byte("theirs"))
				case http.MethodPut:
					if tc.put != 0 {
						w.WriteHeader(tc.put)
						return
					}
					sent = append(sent, rel)
					w.Header().Set("OC-ETag", `"put"`)
					w.WriteHeader(http.StatusCreated)
				case http.MethodDelete:
					deleted = append(deleted, rel)
					w.WriteHeader(http.StatusNoContent)
				case "PROPFIND":
					w.WriteHeader(http.StatusMultiStatus)
					_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>` + r.URL.Path +
						`</d:href><d:propstat><d:prop><d:getlastmodified>` + now.UTC().Format(http.TimeFormat) +
						`</d:getlastmodified><d:getcontentlength>6</d:getcontentlength><d:getetag>"t"</d:getetag><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			root := t.TempDir()
			name := "New/doc.txt"
			if strings.HasPrefix(tc.unsent, "New/") {
				name = tc.unsent
			}
			local := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(local, []byte("moved here"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(local, now.Add(tc.mtime), now.Add(tc.mtime)); err != nil {
				t.Fatal(err)
			}
			st, err := state.Open(filepath.Join(t.TempDir(), "state.db"), "acct", false)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.UpsertBaselineBatch("P", []engine.BaselineState{
				{Path: "Old", IsDir: true},
				{Path: "Old/doc.txt", LocalSize: 10, LocalMTimeNanos: now.Add(tc.mtime).UnixNano()},
				{Path: "Old/gone.txt", LocalSize: 4, LocalMTimeNanos: 1},
			}); err != nil {
				t.Fatal(err)
			}

			e := &Executor{Client: transport.New(srv.URL, "u", "p"), State: st, PairKey: "P", LocalRoot: root, Workers: 2, Policy: tc.policy,
				Relocated: map[string]string{"Old": "New"},
				Remote:    map[string]engine.RemoteState{"New/doc.txt": {Path: "New/doc.txt", ETag: "t", Size: 6}}}
			if tc.restarted {
				e.Relocated = nil
			}
			if tc.unsent != "" {
				e.Unsent = []string{tc.unsent}
			}
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			if tc.stopped {
				stop()
			}
			acts := []engine.Action{{Kind: engine.ActDeleteRemote, Path: "Old"},
				{Kind: engine.ActDeleteRemote, Path: "Old/doc.txt"}, {Kind: engine.ActDeleteRemote, Path: "Old/gone.txt"}}
			if tc.act != nil {
				acts = append(acts, *tc.act)
			}
			if _, err := e.Run(ctx, acts); err != nil {
				t.Fatal(err)
			}
			got := strings.Join(deleted, " ")
			want := "Old/gone.txt"
			switch {
			case tc.goes:
				want = "Old/gone.txt Old/doc.txt Old"
			case tc.stopped, tc.unsent == "New":
				want = ""
			}
			if got != want {
				t.Errorf("deleted %q, want %q (sent %v)", got, want, sent)
			}
			if tc.stopped && len(e.Unsent) == 0 {
				t.Error("an upload that never started isn't marked as unsent")
			}
			if tc.goes && len(sent) == 0 {
				t.Error("the old copy went though nothing was sent")
			}
		})
	}
}

// The server has the file under other capitals, and this disk has one file for
// both names. Whatever planned the old name's deletion, it isn't carried out.
func TestNoDeleteOfWhatTheServerHasInOtherCapitals(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "Doc.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "DOC.txt")); err != nil {
		t.Skip("this disk keeps the two names apart")
	}
	st, err := state.Open(filepath.Join(t.TempDir(), "state.db"), "acct", false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := &Executor{State: st, PairKey: "P", LocalRoot: root, Workers: 1, Remote: map[string]engine.RemoteState{"DOC.txt": {Path: "DOC.txt"}}}
	s, err := e.Run(context.Background(), []engine.Action{{Kind: engine.ActDeleteLocal, Path: "Doc.txt"}})
	if err != nil || s.DelLocal != 0 {
		t.Errorf("%+v, %v", s, err)
	}
	if _, err := os.Stat(filepath.Join(root, "Doc.txt")); err != nil {
		t.Error("the file was deleted")
	}
}

// A folder is deleted here, but the same plan brings a file in it down, or the
// caller held one back. Files that are gone still go; the folder waits.
func TestAFolderStillInUseIsNotDeleted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		act    []engine.Action
		unsent []string
		keep   []string
		want   string
		row    bool // the folder's row stays
	}{
		{"nothing in it", nil, nil, nil, "Old/gone.txt Old", false},
		{"a new folder in it", []engine.Action{{Kind: engine.ActCreateLocalDir, Path: "Old/new"}}, nil, nil, "Old/gone.txt", true},
		{"held back by the caller", nil, []string{"Old/x.txt"}, nil, "Old/gone.txt", true},
		{"not synced", nil, nil, []string{"Old/private"}, "Old/gone.txt", false},
		{"another folder", []engine.Action{{Kind: engine.ActCreateLocalDir, Path: "Older"}}, []string{"Older/x"}, []string{"O"}, "Old/gone.txt Old", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deleted []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted = append(deleted, r.URL.Path[strings.Index(r.URL.Path, "/files/u/")+len("/files/u/"):])
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			st, err := state.Open(filepath.Join(t.TempDir(), "state.db"), "acct", false)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.UpsertBaselineBatch("P", []engine.BaselineState{{Path: "Old", IsDir: true}, {Path: "Old/gone.txt"}}); err != nil {
				t.Fatal(err)
			}
			e := &Executor{Client: transport.New(srv.URL, "u", "p"), State: st, PairKey: "P", LocalRoot: t.TempDir(), Workers: 1, Unsent: tc.unsent, Keep: tc.keep}
			acts := append([]engine.Action{{Kind: engine.ActDeleteRemote, Path: "Old"}, {Kind: engine.ActDeleteRemote, Path: "Old/gone.txt"}}, tc.act...)
			if _, err := e.Run(context.Background(), acts); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(deleted, " "); got != tc.want {
				t.Errorf("deleted %q, want %q", got, tc.want)
			}
			rows, _ := st.LoadBaselinePaths("P", []string{"Old"})
			if _, ok := rows["Old"]; ok != tc.row {
				t.Errorf("row there: %v", ok)
			}
			if skipped := len(e.Skipped) > 0; skipped != (tc.want == "Old/gone.txt") {
				t.Errorf("skipped %v", e.Skipped)
			}
		})
	}
}

// Every file of a big folder can be waiting. Asking about each must not go
// through all of them.
func TestPathSet(t *testing.T) {
	var paths []string
	for i := 0; i < 100000; i++ {
		paths = append(paths, "a/b/"+strconv.Itoa(i%300)+"/"+strconv.Itoa(i))
	}
	start := time.Now()
	s := newPathSet(paths)
	for _, p := range paths {
		if !s.overlaps(p) {
			t.Fatal(p)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	for p, want := range map[string]bool{"a": true, "a/b": true, "a/b/1": true, "a/b/1/1/deep": true, "a/bc": false, "a/b/1/x": false, "b": false} {
		if s.overlaps(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
	if newPathSet(nil).overlaps("a") {
		t.Error("nothing overlaps an empty set")
	}
}
