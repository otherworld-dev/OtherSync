package agent

// What the remote-delta poll plans after a pass that met conflicts (Deck
// d1156: every poll logged the same "actions=2" with nothing done after it).

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/transfer"
)

const conflictDir = "a/b/c/d/e" // five folders deep, so a waiting file dirties five rows

// conflictFixture is a synced pair with files in conflictDir.
func conflictFixture(t *testing.T, policy transfer.ConflictPolicy, files ...string) (*fakeDAV, *Engine, Pair) {
	t.Helper()
	nodes := map[string]davNode{"": {isDir: true, etag: "e-root"}}
	for d := conflictDir; d != ""; d = davParent(d) {
		nodes[d] = davNode{isDir: true, etag: "e-" + d}
	}
	for _, name := range files {
		nodes[conflictDir+"/"+name] = davNode{etag: "e1-" + name, body: "old " + name, fileid: "id-" + name}
	}
	f := newFakeDAV(nodes)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	e, _ := newHookEngine(t, srv.URL)
	e.SetConflictPolicy(policy)
	p := Pair{LocalDir: t.TempDir()}
	for _, pass := range []string{"seed", "settle"} {
		if _, err := e.SyncOnce(context.Background(), p); err != nil {
			t.Fatalf("%s sync: %v", pass, err)
		}
	}
	return f, e, p
}

// changeOnServer rewrites a file on the server, with new folder etags up the tree.
func changeOnServer(f *fakeDAV, name, body, tag string, listSHA bool) {
	n := davNode{etag: "e-" + tag + "-" + name, body: body, fileid: "id-" + name}
	if listSHA {
		sum := sha1.Sum([]byte(body))
		n.listSHA = hex.EncodeToString(sum[:])
	}
	f.setNode(conflictDir+"/"+name, n)
	for d := conflictDir; d != ""; d = davParent(d) {
		f.setNode(d, davNode{isDir: true, etag: "e-" + tag + "-" + d})
	}
	f.setNode("", davNode{isDir: true, etag: "e-" + tag + "-root"})
}

func changeHere(t *testing.T, p Pair, name, body string) {
	t.Helper()
	writeLocal(t, p.LocalDir, conflictDir+"/"+name, body)
	when := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(p.LocalDir, filepath.FromSlash(conflictDir), name), when, when); err != nil {
		t.Fatal(err)
	}
}

var deltaLine = regexp.MustCompile(`msg="remote-delta timing( \(no changes\))?".*`)

// deltaLog runs one remote-delta pass and returns its log.
func deltaLog(t *testing.T, e *Engine, p Pair) (transfer.Stats, string) {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	stats, err := e.syncRemoteDelta(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return stats, buf.String()
}

// The guess on the card: the same bytes saved on both sides, under a new etag
// and a new modified time, are recognised as no conflict but keep being
// planned because their row isn't rewritten. It is, whichever way the server's
// content was checked.
func TestIdenticalContentIsNotPlannedAgain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  transfer.ConflictPolicy
		listSHA bool
	}{
		{"ask, server lists a checksum", transfer.PolicyAsk, true},
		{"ask, content downloaded to compare", transfer.PolicyAsk, false},
		{"keep both", transfer.PolicyAuto, false},
		{"newest, server lists a checksum", transfer.PolicyNewest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := []string{"one.txt", "two.md"}
			f, e, p := conflictFixture(t, tc.policy, files...)
			for _, name := range files {
				changeOnServer(f, name, "new "+name, "2", tc.listSHA)
				changeHere(t, p, name, "new "+name)
			}
			stats, log := deltaLog(t, e, p)
			if stats.ConflictsIdentical != 2 {
				t.Fatalf("first pass merged %d files as identical, want 2: %+v\n%s", stats.ConflictsIdentical, stats, log)
			}
			_, log = deltaLog(t, e, p)
			if m := deltaLine.FindString(log); m == "" || !regexp.MustCompile(`no changes|actions=0`).MatchString(m) {
				t.Errorf("the second pass still plans something: %s", m)
			}
		})
	}
}

// What does give the card's lines: two files that really differ, waiting for
// the user's decision. A waiting conflict is found again on every poll on
// purpose, since forgetting it would hide an unsynced edit: 2 files and their
// 5 folders on both sides are 14 changed paths, 2 actions, 5 rows dirtied.
func TestTwoWaitingConflictsAreWhatTheCardSaw(t *testing.T) {
	files := []string{"one.txt", "two.md"}
	f, e, p := conflictFixture(t, transfer.PolicyAsk, files...)
	for _, name := range files {
		changeOnServer(f, name, "server "+name, "2", true)
		changeHere(t, p, name, "mine "+name)
	}
	_, _ = deltaLog(t, e, p)
	if n := len(waiting(e, p)); n != 2 {
		t.Fatalf("%d conflicts waiting, want 2", n)
	}
	for i := 0; i < 2; i++ {
		_, log := deltaLog(t, e, p)
		for _, want := range []string{"changed_paths=14 actions=2", "healed=0 dirtied=5"} {
			if !bytes.Contains([]byte(log), []byte(want)) {
				t.Errorf("poll %d: want %q in\n%s", i+1, want, log)
			}
		}
	}

	// Once the server's copy is made the same as ours, it settles by itself.
	for _, name := range files {
		changeOnServer(f, name, "mine "+name, "3", true)
	}
	_, _ = deltaLog(t, e, p)
	if n := len(waiting(e, p)); n != 0 {
		t.Fatalf("%d conflicts still waiting after the copies became the same", n)
	}
	_, log := deltaLog(t, e, p)
	if m := deltaLine.FindString(log); !regexp.MustCompile(`no changes|actions=0`).MatchString(m) {
		t.Errorf("a settled conflict is still planned: %s", m)
	}
}

func waiting(e *Engine, p Pair) []ConflictItem {
	e.conflictMu.Lock()
	defer e.conflictMu.Unlock()
	return e.conflicts[p.LocalDir]
}
