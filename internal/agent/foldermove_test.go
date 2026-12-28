package agent

// A folder moved on this PC goes to the server as one MOVE (Deck d1225).

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/state"
	"github.com/otherworld-dev/othersync/internal/transfer"
)

// moveRig is a settled pair: Big with n files, half of them in Big/sub, beside
// Other with 70, so moving Big is a small share of the whole.
type moveRig struct {
	t  *testing.T
	f  *fakeDAV
	e  *Engine
	st *state.Store
	p  Pair
	pk string
}

func newMoveRig(t *testing.T, n int, extra map[string]davNode, excludes ...string) *moveRig {
	t.Helper()
	nodes := map[string]davNode{
		"":        {isDir: true, etag: "e-root", fileid: "0"},
		"Big":     {isDir: true, etag: "e-big", fileid: "d1"},
		"Big/sub": {isDir: true, etag: "e-sub", fileid: "d2"},
		"Other":   {isDir: true, etag: "e-other", fileid: "d3"},
	}
	for i := 0; i < n; i++ {
		nodes[bigFile("Big", i)] = davNode{etag: fmt.Sprint("e-b", i), body: fmt.Sprint("big ", i), fileid: fmt.Sprint("b", i)}
	}
	for i := 0; i < 70; i++ {
		nodes[fmt.Sprintf("Other/o%03d.txt", i)] = davNode{etag: fmt.Sprint("e-o", i), body: fmt.Sprint("other ", i), fileid: fmt.Sprint("o", i)}
	}
	for p, node := range extra {
		nodes[p] = node
	}
	f := newFakeDAV(nodes)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	e, st := newHookEngine(t, srv.URL)
	t.Cleanup(e.closeLane)
	r := &moveRig{t: t, f: f, e: e, st: st, p: Pair{LocalDir: t.TempDir()}}
	r.pk = PairKey(r.p.LocalDir, "")
	if len(excludes) > 0 {
		if err := e.dirs.SavePairs([]config.SyncPair{{LocalDir: r.p.LocalDir, Excludes: excludes}}); err != nil {
			t.Fatal(err)
		}
	}
	r.settle(r.p, "")
	return r
}

// settle lays pair p out as a finished first sync leaves it: every file here
// and every row recorded. Written directly, since a real first sync of each
// test's files took most of the test's time.
func (r *moveRig) settle(p Pair, under string) {
	r.t.Helper()
	ig := r.e.ignoreFor(p)
	if ex, ok := r.e.excludesFor(p.LocalDir, p.RemoteRoot); ok {
		ig = r.e.ignoreFor(Pair{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot, Excludes: ex})
	}
	var rows []engine.BaselineState
	for rp, n := range r.f.nodes {
		if !davUnder(rp, under) {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(rp, under), "/")
		if ig.Match(rel) {
			continue
		}
		b := engine.BaselineState{Path: rel, IsDir: n.isDir, RemoteETag: n.etag, RemoteFileID: n.fileid,
			MountRoot: strings.ContainsAny(n.perm, "SM") && davParent(rp) == ""}
		abs := filepath.Join(p.LocalDir, filepath.FromSlash(rel))
		if n.isDir {
			if err := os.MkdirAll(abs, 0o755); err != nil {
				r.t.Fatal(err)
			}
		} else {
			writeLocal(r.t, p.LocalDir, rel, n.body)
			fi, err := os.Stat(abs)
			if err != nil {
				r.t.Fatal(err)
			}
			sum := sha1.Sum([]byte(n.body))
			b.LocalSize, b.LocalMTimeNanos, b.ContentSHA1 = fi.Size(), fi.ModTime().UnixNano(), hex.EncodeToString(sum[:])
		}
		rows = append(rows, b)
	}
	st, err := r.e.getStore()
	if err != nil {
		r.t.Fatal(err)
	}
	pk := PairKey(p.LocalDir, p.RemoteRoot)
	if err := st.UpsertBaselineBatch(pk, rows); err != nil {
		r.t.Fatal(err)
	}
	if err := st.SetCloneStatus(pk, "done"); err != nil {
		r.t.Fatal(err)
	}
}

func bigFile(dir string, i int) string {
	if i%2 == 0 {
		return fmt.Sprintf("%s/f%03d.txt", dir, i)
	}
	return fmt.Sprintf("%s/sub/f%03d.txt", dir, i)
}

func (r *moveRig) full() transfer.Stats {
	r.t.Helper()
	s, err := r.e.SyncOnce(context.Background(), r.p)
	if err != nil {
		r.t.Fatalf("full pass: %v", err)
	}
	return s
}

func (r *moveRig) quick(rels ...string) transfer.Stats {
	r.t.Helper()
	s, err := r.e.SyncPaths(context.Background(), r.p, rels)
	if err != nil {
		r.t.Fatalf("quick pass of %v: %v", rels, err)
	}
	return s
}

func (r *moveRig) abs(rel string) string {
	return filepath.Join(r.p.LocalDir, filepath.FromSlash(rel))
}

func (r *moveRig) rename(from, to string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.abs(to)), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(r.abs(from), r.abs(to)); err != nil {
		r.t.Fatal(err)
	}
}

// watched makes the pair look watched, as when the app runs: held folders are
// asked about again through the returned channel.
func (r *moveRig) watched() chan string {
	ch, done := make(chan string, 64), make(chan struct{})
	r.e.watchMu.Lock()
	r.e.nudges = map[string]chan string{r.pk: ch}
	r.e.watchDone = map[string]chan struct{}{r.pk: done}
	r.e.watchMu.Unlock()
	r.t.Cleanup(func() { close(done) })
	return ch
}

// wantTree checks that the server holds folder dir with n files under their
// old ids, and that nothing of it is left at gone.
func (r *moveRig) wantTree(dir, gone string, n int) {
	r.t.Helper()
	for i := 0; i < n; i++ {
		if node, ok := r.f.node(bigFile(dir, i)); !ok || node.fileid != fmt.Sprint("b", i) || node.body != fmt.Sprint("big ", i) {
			r.t.Fatalf("%s on the server: %+v (there: %v)", bigFile(dir, i), node, ok)
		}
	}
	if _, ok := r.f.node(gone); ok {
		r.t.Errorf("%s is still on the server", gone)
	}
}

func (r *moveRig) wantMoves(want ...string) {
	r.t.Helper()
	if got := r.f.moveLog(); !reflect.DeepEqual(got, want) && len(got)+len(want) > 0 {
		r.t.Errorf("MOVEs %v, want %v", got, want)
	}
}

// wantNothingLost: no delete and no upload reached the server.
func (r *moveRig) wantNoTraffic() {
	r.t.Helper()
	if d := r.f.deletePaths(); len(d) > 0 {
		r.t.Errorf("deleted on the server: %v", d)
	}
	if u := r.f.putPaths(); len(u) > 0 {
		r.t.Errorf("uploaded: %v", u)
	}
}

// wantSettled: another full pass finds nothing to do.
func (r *moveRig) wantSettled() {
	r.t.Helper()
	r.f.forgetDeletes()
	gets, moves, puts := len(r.f.gets()), r.f.moveCount(), len(r.f.putPaths())
	if s := r.full(); s != (transfer.Stats{}) {
		r.t.Errorf("the next pass still had work: %+v", s)
	}
	if len(r.f.gets()) != gets || r.f.moveCount() != moves || len(r.f.putPaths()) != puts || len(r.f.deletePaths()) > 0 {
		r.t.Error("the next pass sent something")
	}
}

func TestAMovedFolderIsOneMove(t *testing.T) {
	const n = 60
	for _, tc := range []struct{ name, to string }{
		{"renamed", "Bigger"},
		{"into another folder", "Other/Big"},
		{"into another folder and renamed", "Other/Small"},
		{"into folders that are new too", "New/Er/Big"},
	} {
		for _, pass := range []string{"quick", "full"} {
			t.Run(tc.name+", "+pass+" pass", func(t *testing.T) {
				r := newMoveRig(t, n, nil)
				r.rename("Big", tc.to)
				var s transfer.Stats
				if pass == "quick" {
					rels := []string{"Big", tc.to}
					for d := dirParent(tc.to); d != ""; d = dirParent(d) {
						rels = append(rels, d)
					}
					s = r.quick(rels...)
				} else {
					s = r.full()
				}
				r.wantMoves("Big -> " + tc.to)
				r.wantTree(tc.to, "Big", n)
				r.wantNoTraffic()
				if s.Moved != 1 || s.Failed+s.DelRemote+s.Uploaded != 0 {
					t.Errorf("stats %+v", s)
				}
				rows, _ := r.st.LoadBaseline(r.pk)
				if _, old := rows["Big"]; old || rows[bigFile(tc.to, 1)].RemoteFileID != "b1" {
					t.Error("the baseline was not renamed with it")
				}
				r.wantSettled()
			})
		}
	}
}

func TestChangesInsideAMovedFolder(t *testing.T) {
	const n = 60
	for _, pass := range []string{"quick", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, n, nil)
			r.rename("Big", "Moved")
			writeLocal(t, r.p.LocalDir, bigFile("Moved", 0), "edited after the move")
			writeLocal(t, r.p.LocalDir, "Moved/fresh/new.txt", "new")
			if err := os.Remove(r.abs(bigFile("Moved", 2))); err != nil {
				t.Fatal(err)
			}
			r.rename(bigFile("Moved", 4), "Moved/sub/renamed.txt")
			if pass == "quick" {
				r.quick("Big", "Moved")
			} else {
				r.full()
			}
			if got := r.f.moveLog(); len(got) != 2 || got[0] != "Big -> Moved" || got[1] != bigFile("Moved", 4)+" -> Moved/sub/renamed.txt" {
				t.Errorf("MOVEs %v", got)
			}
			if got := r.f.putBody(bigFile("Moved", 0)); got != "edited after the move" {
				t.Errorf("the edit on the server is %q", got)
			}
			if got := r.f.putBody("Moved/fresh/new.txt"); got != "new" {
				t.Errorf("the new file on the server is %q", got)
			}
			if got := r.f.deletePaths(); !reflect.DeepEqual(got, []string{bigFile("Moved", 2)}) {
				t.Errorf("deleted %v", got)
			}
			if got := len(r.f.putPaths()); got != 2 {
				t.Errorf("%d uploads, want 2: %v", got, r.f.putPaths())
			}
			r.wantSettled()
		})
	}
}

// What changed on the server meanwhile comes down in the new place.
func TestServerChangesInsideAMovedFolder(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	r.rename("Big", "Moved")
	r.f.setNode("Big/theirs.txt", davNode{etag: "t1", body: "theirs", fileid: "t"})
	r.f.setNode(bigFile("Big", 0), davNode{etag: "t2", body: "their edit", fileid: "b0"})
	r.f.setNode("Big", davNode{isDir: true, etag: "e-big2", fileid: "d1"})
	r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
	r.quick("Big", "Moved")
	if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{"Moved/theirs.txt": "theirs", bigFile("Moved", 0): "their edit"} {
		if b, err := os.ReadFile(r.abs(rel)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", rel, b, err, want)
		}
	}
	r.wantNoTraffic()
	r.wantSettled()
}

// A folder inside the moved one went somewhere else in the same go.
func TestAFolderTakenOutOfAMovedFolder(t *testing.T) {
	r := newMoveRig(t, 60, map[string]davNode{
		"Big/few":       {isDir: true, etag: "e-few", fileid: "d9"},
		"Big/few/x.txt": {etag: "e-x", body: "x", fileid: "x"},
	})
	r.rename("Big", "Moved")
	r.rename("Moved/few", "Few")
	r.full()
	r.wantMoves("Big -> Moved", "Moved/few -> Few")
	r.wantNoTraffic()
	r.wantSettled()
}

// Two folders, one now inside the other.
func TestAFolderMovedIntoAMovedFolder(t *testing.T) {
	r := newMoveRig(t, 60, map[string]davNode{
		"A":       {isDir: true, etag: "e-a", fileid: "d9"},
		"A/x.txt": {etag: "e-x", body: "x", fileid: "x"},
	})
	r.rename("Big", "Moved")
	r.rename("A", "Moved/A")
	r.full()
	r.wantMoves("Big -> Moved", "A -> Moved/A")
	r.wantNoTraffic()
	r.wantSettled()
}

// The destination is on the server already: its file is never replaced, and
// the old copy stays until the new one is up.
func TestAMoveOntoAFolderTheServerHas(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, nil)
	r.rename("Big", "Dest")
	r.f.setNode("Dest", davNode{isDir: true, etag: "e-dest", fileid: "z"})
	r.f.setNode("Dest/theirs.txt", davNode{etag: "e-t", body: "theirs", fileid: "t"})
	r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
	r.quick("Big", "Dest")
	r.wantTree("Dest", "Big", n)
	if b, err := os.ReadFile(r.abs("Dest/theirs.txt")); err != nil || string(b) != "theirs" {
		t.Errorf("their file: %q, %v", b, err)
	}
	for _, m := range r.f.moveLog() {
		if m == "Big -> Dest" {
			t.Error("the folder was moved over the one there")
		}
	}
	r.wantSettled()
}

// Into a folder that isn't synced: gone from the synced part, as before.
func TestAMoveIntoAnExcludedFolderIsNotAMove(t *testing.T) {
	r := newMoveRig(t, 60, nil, "Private")
	r.rename("Big", "Private/Big")
	r.quick("Big", "Private/Big", "Private")
	r.wantMoves()
	if got := r.f.deletePaths(); !reflect.DeepEqual(got, []string{"Big"}) {
		t.Errorf("deleted %v, want Big", got)
	}
	if got := r.f.putPaths(); len(got) > 0 {
		t.Errorf("uploaded from an excluded folder: %v", got)
	}
}

// A folder in it that the user chose not to sync goes along on the server, and
// stays unsynced under its new name.
func TestAnExcludedFolderInsideAMovedOne(t *testing.T) {
	r := newMoveRig(t, 60, map[string]davNode{
		"Big/huge":       {isDir: true, etag: "e-h", fileid: "d9"},
		"Big/huge/x.iso": {etag: "e-x", body: "iso", fileid: "x"},
	}, "Big/huge")
	r.rename("Big", "Moved")
	r.quick("Big", "Moved")
	r.wantMoves("Big -> Moved")
	if _, ok := r.f.node("Moved/huge/x.iso"); !ok {
		t.Error("the folder that isn't synced was lost on the server")
	}
	r.wantNoTraffic()
	r.wantSettled()
	if _, err := os.Stat(r.abs("Moved/huge")); err == nil {
		t.Error("the folder that isn't synced was downloaded under its new name")
	}
}

// A share is another storage: the files go one by one, as before.
func TestAMoveIntoAShareIsNotOneMove(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, map[string]davNode{"Shared": {isDir: true, etag: "e-s", fileid: "s", perm: "SRGDNVCK"}})
	r.rename("Big", "Shared/Big")
	r.quick("Big", "Shared/Big")
	r.wantTree("Shared/Big", "Big", n)
	for _, m := range r.f.moveLog() {
		if m == "Big -> Shared/Big" {
			t.Error("the folder went into the share in one MOVE")
		}
	}
	r.wantSettled()
}

// A shared folder itself, renamed, stays the share it is.
func TestARenamedShareIsMoved(t *testing.T) {
	r := newMoveRig(t, 4, map[string]davNode{
		"Shared":       {isDir: true, etag: "e-s", fileid: "s", perm: "SRGDNVCK"},
		"Shared/x.txt": {etag: "e-x", body: "x", fileid: "x", perm: "SRGDNVW"},
	})
	r.rename("Shared", "Ours")
	r.quick("Shared", "Ours")
	r.wantMoves("Shared -> Ours")
	r.wantNoTraffic()
	rows, _ := r.st.LoadBaseline(r.pk)
	if !rows["Ours"].MountRoot {
		t.Error("the folder is no longer known as a share")
	}
}

// The destination takes nothing (a read-only share, no permission): the only
// copy the server has must stay.
func TestAMoveTheServerRefusesKeepsTheOldCopy(t *testing.T) {
	const n = 60
	for _, pass := range []string{"quick", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, n, map[string]davNode{"RO": {isDir: true, etag: "e-ro", fileid: "ro"}})
			inRO := func(rel string) int {
				if relUnder(rel, "RO") {
					return 403
				}
				return 0
			}
			r.f.onMOVE = func(_, to string) (int, bool) { return inRO(to), false }
			r.f.failPUT, r.f.failMK = inRO, inRO
			r.rename("Big", "RO/Big")
			writeLocal(t, r.p.LocalDir, bigFile("RO/Big", 0), "edited: no match for a file move")
			if pass == "quick" {
				r.quick("Big", "RO/Big")
			}
			for i := 0; i < 3; i++ {
				r.full()
			}
			for i := 0; i < n; i++ {
				if _, ok := r.f.node(bigFile("Big", i)); !ok {
					t.Fatalf("%s was deleted though its new copy was refused", bigFile("Big", i))
				}
			}
			// Allowed after all: it all gets there, and only then the old goes.
			r.f.onMOVE, r.f.failPUT, r.f.failMK = nil, nil, nil
			r.full()
			r.full()
			if _, ok := r.f.node("Big"); ok {
				t.Error("the old folder is still on the server")
			}
			for i := 0; i < n; i++ {
				if _, ok := r.f.node(bigFile("RO/Big", i)); !ok {
					t.Errorf("%s is not on the server", bigFile("RO/Big", i))
				}
			}
			r.wantSettled()
		})
	}
}

// Locked or broken for a moment: both halves are left alone and tried again.
func TestAMoveThatFailsForNowIsTriedAgain(t *testing.T) {
	const n = 60
	for _, code := range []int{423, 500, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			r := newMoveRig(t, n, nil)
			r.f.onMOVE = func(string, string) (int, bool) { return code, false }
			r.rename("Big", "Moved")
			writeLocal(t, r.p.LocalDir, "Other/new.txt", "unrelated")
			if s := r.quick("Big", "Moved", "Other/new.txt"); s.Failed != 1 {
				t.Errorf("stats %+v, want one failure", s)
			}
			if d := r.f.deletePaths(); len(d) > 0 {
				t.Fatalf("deleted %v after a failed MOVE", d)
			}
			if got := r.f.putPaths(); !reflect.DeepEqual(got, []string{"Other/new.txt"}) {
				t.Errorf("uploads %v, want only the unrelated file", got)
			}
			// Polls and full passes in between change nothing.
			if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
				t.Fatal(err)
			}
			r.full()
			if r.f.moveCount() != 1 || len(r.f.deletePaths()) > 0 {
				t.Errorf("%d MOVEs, deletes %v before the retry was due", r.f.moveCount(), r.f.deletePaths())
			}
			if s := statusOf(r.e); !strings.Contains(s, "Big") {
				t.Errorf("status %q hides that a folder waits", s)
			}
			r.f.onMOVE = nil
			r.expire("Big")
			r.quick("Big", "Moved")
			r.wantTree("Moved", "Big", n)
			r.wantSettled()
		})
	}
}

func (r *moveRig) expire(from string) {
	h, ok := r.e.folderHold(r.pk, from)
	if !ok {
		r.t.Fatalf("nothing held for %s", from)
	}
	h.until = time.Now().Add(-time.Second)
	r.e.setFolderHold(r.pk, from, h)
}

// It never works: after a few tries the files go one by one.
func TestAMoveThatKeepsFailingEnds(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, nil)
	r.f.onMOVE = func(from, _ string) (int, bool) {
		if from == "Big" {
			return 500, false
		}
		return 0, true
	}
	r.rename("Big", "Moved")
	r.quick("Big", "Moved")
	for i := 1; i < folderTries; i++ {
		r.expire("Big")
		r.quick("Big", "Moved")
	}
	r.wantTree("Moved", "Big", n)
	if u := r.f.putPaths(); len(u) > 0 {
		t.Errorf("uploaded again: %v", u)
	}
	r.wantSettled()
}

// The server did it, but the answer was an error.
func TestAMoveDoneDespiteTheError(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, nil)
	r.f.onMOVE = func(string, string) (int, bool) { return 504, true }
	r.rename("Big", "Moved")
	if s := r.quick("Big", "Moved"); s.Moved != 1 || s.Failed != 0 {
		t.Errorf("stats %+v", s)
	}
	r.wantTree("Moved", "Big", n)
	r.wantNoTraffic()
	r.wantSettled()
}

// As above, but the app was stopped before it could note it: the first full
// pass of the next start puts the names right without any traffic.
func TestAMoveDoneButNeverNoted(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, nil)
	r.rename("Big", "Moved")
	r.f.mu.Lock()
	r.f.move("Big", "Moved", false)
	r.f.mu.Unlock()
	gets := len(r.f.gets())
	r.full()
	if r.f.moveCount() != 0 || len(r.f.gets()) != gets {
		t.Errorf("%d MOVEs, %d downloads", r.f.moveCount(), len(r.f.gets())-gets)
	}
	r.wantTree("Moved", "Big", n)
	r.wantNoTraffic()
	r.wantSettled()
}

// The folder it went into, and the ones above, are where they were: a quick
// pass must not take them for gone because it only looked at the new one.
func TestTheFolderMovedIntoIsNotTakenForGone(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	r.watched()
	r.rename("Big", "Other/In here")
	r.quick("Big", "Other/In here")
	r.wantMoves("Big -> Other/In here")
	if h := r.e.folderHoldsFor(r.pk); len(h) > 0 {
		t.Errorf("held: %+v", h)
	}
	r.wantTree("Other/In here", "Big", 60)
	r.wantNoTraffic()
	r.wantSettled()
}

// Windows has one folder where the server has room for two.
func TestOnlyTheCapitalsChange(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, nil)
	r.rename("Big", "BIG")
	r.quick("Big", "BIG")
	r.wantMoves("Big -> BIG")
	r.wantTree("BIG", "Big", n)
	r.wantNoTraffic()
	r.wantSettled()
}

// Refused for good, the folder goes on under the name the server has: edits go
// both ways, nothing is deleted, and "Can't sync" says so.
func TestARefusedChangeOfCapitalsKeepsSyncing(t *testing.T) {
	const n = 60
	for _, pass := range []string{"quick", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, n, nil)
			if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
				t.Skip("this disk keeps the two names apart")
			}
			r.watched()
			r.f.onMOVE = func(string, string) (int, bool) { return 403, false }
			r.rename("Big", "BIG")
			look := func(rels ...string) {
				if pass == "quick" {
					r.quick(rels...)
				} else {
					r.full()
				}
			}
			look("Big", "BIG")
			writeLocal(t, r.p.LocalDir, bigFile("BIG", 0), "edited here")
			writeLocal(t, r.p.LocalDir, "BIG/new/x.txt", "new here")
			if err := os.Remove(r.abs(bigFile("BIG", 4))); err != nil {
				t.Fatal(err)
			}
			look(bigFile("BIG", 0), "BIG/new", "BIG/new/x.txt", bigFile("BIG", 4))
			r.f.setNode(bigFile("Big", 1), davNode{etag: "t2", body: "edited there", fileid: "b1"})
			r.touchServer("Big/sub", "Big", "")
			r.onePass("poll")
			r.full()
			if r.e.folderRetrying(r.pk) {
				t.Error("every poll is a full pass while the server refuses")
			}
			if got := r.f.putBody(bigFile("Big", 0)); got != "edited here" {
				t.Errorf("the edit on the server: %q", got)
			}
			if got := r.f.putBody("Big/new/x.txt"); got != "new here" {
				t.Errorf("the new file on the server: %q", got)
			}
			if b, _ := os.ReadFile(r.abs(bigFile("BIG", 1))); string(b) != "edited there" {
				t.Errorf("their edit here: %q", b)
			}
			if got := r.f.deletePaths(); !reflect.DeepEqual(got, []string{bigFile("Big", 4)}) {
				t.Errorf("deleted %v", got)
			}
			if got := dirNames(t, r.p.LocalDir); got != "BIG Other" {
				t.Errorf("folders here: %s", got)
			}
			var shown bool
			for _, b := range r.e.BlockedFiles() {
				shown = shown || b.Path == "BIG"
			}
			if !shown {
				t.Error("nothing says that the server refuses the name")
			}
			if r.f.moveCount() != 1 {
				t.Errorf("%d MOVEs, want no more until the next try", r.f.moveCount())
			}
			// The server takes it after all.
			r.f.onMOVE = nil
			r.expire("Big")
			r.full()
			r.wantMoves("Big -> BIG")
			for _, b := range r.e.BlockedFiles() {
				t.Errorf("still shown: %+v", b)
			}
			r.wantSettled()
		})
	}
}

// Locked for a moment, it is tried again and then goes through.
func TestAChangeOfCapitalsIsTriedAgain(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	ch := r.watched()
	old := folderRetry
	folderRetry = 20 * time.Millisecond
	defer func() { folderRetry = old }()
	r.f.onMOVE = func(string, string) (int, bool) { return 423, false }
	r.rename("Big", "BIG")
	r.quick("Big", "BIG")
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody asked about the folder again")
	}
	r.f.onMOVE = nil
	r.expire("Big")
	r.quick("Big", "BIG")
	r.wantMoves("Big -> BIG")
	r.wantTree("BIG", "Big", 60)
	r.wantNoTraffic()
	r.wantSettled()
}

func (r *moveRig) touchServer(dirs ...string) {
	for _, d := range dirs {
		node, _ := r.f.node(d)
		node.etag += "x"
		r.f.setNode(d, node)
	}
}

// Someone else works in the folder while its MOVE waits for another try. Their
// work arrives once it is through, and isn't written over later.
func TestServerChangesWhileAMoveWaits(t *testing.T) {
	for _, pass := range []string{"poll", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, 60, nil)
			r.watched()
			r.f.onMOVE = func(string, string) (int, bool) { return 423, false }
			r.rename("Big", "Moved")
			r.quick("Big", "Moved")
			r.f.setNode(bigFile("Big", 1), davNode{etag: "t2", body: "their edit", fileid: "b1"})
			r.f.setNode("Big/sub/theirs.txt", davNode{etag: "t3", body: "theirs", fileid: "th"})
			r.f.setNode("Big/new", davNode{isDir: true, etag: "t4", fileid: "nd"})
			r.f.setNode("Big/new/deep.txt", davNode{etag: "t5", body: "deep", fileid: "nf"})
			r.touchServer("Big/sub", "Big", "")
			r.onePass(pass)
			r.onePass(pass)
			r.f.onMOVE = nil
			r.expire("Big")
			r.quick("Big", "Moved")
			r.onePass("poll")
			for rel, want := range map[string]string{bigFile("Moved", 1): "their edit", "Moved/sub/theirs.txt": "theirs", "Moved/new/deep.txt": "deep"} {
				if b, err := os.ReadFile(r.abs(rel)); err != nil || string(b) != want {
					t.Errorf("%s here: %q, %v", rel, b, err)
				}
			}
			r.wantNoTraffic()
			r.wantSettled()
		})
	}
}

// Every file of an archive carries the same time. The next version of a package
// has the names and sizes of the last one, but it is not the last one moved.
func TestAnotherVersionIsNotTheOldOneMoved(t *testing.T) {
	when := time.Date(1985, 10, 26, 8, 15, 0, 0, time.UTC)
	for _, same := range []int{0, 20} { // files that didn't change between the versions
		t.Run(fmt.Sprint(same, " the same"), func(t *testing.T) {
			r := newMoveRig(t, 4, nil)
			unpack := func(version string) {
				files := map[string]string{"index.js": "code " + version, "package.json": "version " + version}
				for i := 0; i < same; i++ {
					files[fmt.Sprintf("lib/f%02d.js", i)] = fmt.Sprint("unchanged ", i)
				}
				for f, body := range files {
					if len(files) > 2 && f == "index.js" {
						continue // one changed file in 21 still leaves it one folder
					}
					rel := "lib-" + version + "/" + f
					writeLocal(t, r.p.LocalDir, rel, body)
					if err := os.Chtimes(r.abs(rel), when, when); err != nil {
						t.Fatal(err)
					}
				}
			}
			unpack("1.0.1")
			r.full()
			r.full()
			if err := os.RemoveAll(r.abs("lib-1.0.1")); err != nil {
				t.Fatal(err)
			}
			unpack("1.0.2")
			r.quick("lib-1.0.1", "lib-1.0.2")
			r.full()
			if node, _ := r.f.node("lib-1.0.2/package.json"); node.body != "version 1.0.2" {
				t.Errorf("the server has %q", node.body)
			}
			if _, old := r.f.node("lib-1.0.1"); old {
				t.Error("the old version is still on the server")
			}
			if moved := reflect.DeepEqual(r.f.moveLog(), []string{"lib-1.0.1 -> lib-1.0.2"}); moved != (same > 0) {
				t.Errorf("MOVEs %v", r.f.moveLog())
			}
			r.wantSettled()
		})
	}
}

// The app stops between the MOVE and the upload of a file that only looked the
// same. The next start still knows it has to go.
func TestAChangedFileIsSentAfterARestart(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	when := time.Unix(499162500, 0)
	rows, err := r.st.LoadBaseline(r.pk)
	if err != nil {
		t.Fatal(err)
	}
	var set []engine.BaselineState
	for i := 0; i < 60; i++ {
		b := rows[bigFile("Big", i)]
		b.LocalMTimeNanos = when.UnixNano()
		set = append(set, b)
		if err := os.Chtimes(r.abs(b.Path), when, when); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.st.UpsertBaselineBatch(r.pk, set); err != nil {
		t.Fatal(err)
	}
	r.rename("Big", "Moved")
	writeLocal(t, r.p.LocalDir, bigFile("Moved", 0), "gib 0")
	if err := os.Chtimes(r.abs(bigFile("Moved", 0)), when, when); err != nil {
		t.Fatal(err)
	}
	r.f.failPUT = func(string) int { return 507 }
	r.quick("Big", "Moved")
	r.wantMoves("Big -> Moved")
	r.e.folderMu.Lock()
	r.e.folderHolds = nil // a new process
	r.e.folderMu.Unlock()
	r.f.failPUT = nil
	r.full()
	if node, _ := r.f.node(bigFile("Moved", 0)); node.body != "gib 0" {
		t.Errorf("the server has %q", node.body)
	}
	r.wantSettled()
}

// The folder goes file by file, and in it is one that isn't synced here. The
// server has the only copy of that: it stays, and so does the folder around it.
func TestARefusedMoveKeepsWhatIsNotSynced(t *testing.T) {
	r := newMoveRig(t, 60, map[string]davNode{
		"Big/keep":       {isDir: true, etag: "k", fileid: "k"},
		"Big/keep/a.txt": {etag: "ka", body: "only there", fileid: "ka"},
	}, "Big/keep")
	r.f.onMOVE = func(from, _ string) (int, bool) {
		if from == "Big" {
			return 403, false
		}
		return 0, true
	}
	r.rename("Big", "Moved")
	r.quick("Big", "Moved")
	for i := 0; i < 3; i++ {
		r.e.folderMu.Lock()
		r.e.folderHolds = nil // a new process each time
		r.e.folderMu.Unlock()
		r.full()
	}
	if node, _ := r.f.node("Big/keep/a.txt"); node.body != "only there" {
		t.Error("the folder that isn't synced was deleted")
	}
	for i := 0; i < 60; i++ {
		if _, ok := r.f.node(bigFile("Moved", i)); !ok {
			t.Fatalf("%s did not arrive", bigFile("Moved", i))
		}
		if _, ok := r.f.node(bigFile("Big", i)); ok {
			t.Fatalf("%s is still there", bigFile("Big", i))
		}
	}
	r.wantSettled()
}

// A folder is deleted here while someone edits a file in it. The edit comes back
// down; deleting the folder in the same pass took it away again.
func TestAFolderWithAnEditInItIsNotDeleted(t *testing.T) {
	r := newMoveRig(t, 40, nil)
	if err := os.RemoveAll(r.abs("Big")); err != nil {
		t.Fatal(err)
	}
	r.f.setNode(bigFile("Big", 1), davNode{etag: "t2", body: "their edit", fileid: "b1"})
	r.touchServer("Big/sub", "Big", "")
	r.full()
	r.touchServer("Big/sub", "Big", "") // the deletions give them new etags
	r.full()
	if node, _ := r.f.node(bigFile("Big", 1)); node.body != "their edit" {
		t.Errorf("the server has %q", node.body)
	}
	if b, _ := os.ReadFile(r.abs(bigFile("Big", 1))); string(b) != "their edit" {
		t.Errorf("here: %q", b)
	}
	if _, ok := r.f.node(bigFile("Big", 3)); ok {
		t.Error("a deleted file is still on the server")
	}
	r.wantSettled()
}

// The two halves come in different batches: deleted, and sent again.
func TestAMoveInTwoBatchesIsDeletedAndSent(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	r.watched()
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(r.abs("Big"), aside); err != nil {
		t.Skip("cannot move between the temp folders:", err)
	}
	r.quick("Big")
	if d := r.f.deletePaths(); !reflect.DeepEqual(d, []string{"Big"}) {
		t.Fatalf("deleted %v, want Big at once", d)
	}
	if err := os.Rename(aside, r.abs("Moved")); err != nil {
		t.Fatal(err)
	}
	r.quick("Moved")
	r.full()
	for i := 0; i < 60; i++ {
		if node, _ := r.f.node(bigFile("Moved", i)); node.body != fmt.Sprint("big ", i) {
			t.Fatalf("%s on the server: %q", bigFile("Moved", i), node.body)
		}
	}
	r.wantSettled()
}

// A deletion that has nothing to do with a move goes as it always did: at once,
// one request in a quick pass, and nothing is remembered.
func TestADeletedFolderGoesAtOnce(t *testing.T) {
	for _, watched := range []bool{false, true} {
		for _, dirs := range [][]string{{"Big"}, {"Big/sub"}, {"Big/sub", "Big"}} {
			for _, pass := range []string{"quick", "full"} {
				t.Run(fmt.Sprint(dirs, " ", pass, " ", watched), func(t *testing.T) {
					r := newMoveRig(t, 60, nil)
					if watched {
						r.watched()
					}
					for _, d := range dirs {
						if err := os.RemoveAll(r.abs(d)); err != nil {
							t.Fatal(err)
						}
						if pass == "quick" {
							r.quick(d)
						} else {
							r.full()
						}
						if _, ok := r.f.node(d); ok {
							t.Errorf("%s is still on the server", d)
						}
					}
					want := append([]string(nil), dirs...)
					sort.Strings(want)
					if got := r.f.deletePaths(); pass == "quick" && !reflect.DeepEqual(got, want) {
						t.Errorf("deleted %v", got)
					}
					if h := r.e.folderHoldsFor(r.pk); len(h) > 0 {
						t.Errorf("held: %+v", h)
					}
					r.full()
					r.wantSettled()
				})
			}
		}
	}
}

// Two folders go together, more than half of everything. The guard sees both.
func TestTheGuardJudgesDeletionsTogether(t *testing.T) {
	small := map[string]davNode{"Small": {isDir: true, etag: "s", fileid: "sm"}}
	for i := 0; i < 49; i++ {
		small[fmt.Sprintf("Small/s%02d.txt", i)] = davNode{etag: fmt.Sprint("s", i), body: fmt.Sprint("small ", i), fileid: fmt.Sprint("s", i)}
	}
	r := newMoveRig(t, 50, small)
	r.watched()
	for _, d := range []string{"Big", "Small"} {
		if err := os.RemoveAll(r.abs(d)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.e.SyncPaths(context.Background(), r.p, []string{"Big", "Small"}); err == nil {
		t.Error("not refused")
	}
	if d := r.f.deletePaths(); len(d) > 0 {
		t.Errorf("deleted %v", d)
	}
}

// A sync folder that is removed takes what it waited for with it.
func TestHoldsEndWithTheSyncFolder(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	r.watched()
	r.f.onMOVE = func(string, string) (int, bool) { return 423, false }
	r.rename("Big", "Moved")
	r.quick("Big", "Moved")
	if len(r.e.folderHoldsFor(r.pk)) != 1 {
		t.Fatal("nothing held")
	}
	r.e.stopWatcher(r.pk)
	if h := r.e.folderHoldsFor(r.pk); len(h) > 0 || r.e.folderStatus() != "" {
		t.Errorf("still held: %+v, %q", h, r.e.folderStatus())
	}
}

// While its MOVE waits the folder is deleted here, or comes back.
func TestAWaitingFolderIsDeletedOrComesBack(t *testing.T) {
	for _, back := range []bool{false, true} {
		for _, pass := range []string{"quick", "full"} {
			t.Run(fmt.Sprint(back, pass), func(t *testing.T) {
				r := newMoveRig(t, 60, nil)
				r.watched()
				r.f.onMOVE = func(string, string) (int, bool) { return 423, false }
				r.rename("Big", "Moved")
				r.quick("Big", "Moved")
				if back {
					r.rename("Moved", "Big")
					writeLocal(t, r.p.LocalDir, bigFile("Big", 0), "edited")
				} else if err := os.RemoveAll(r.abs("Moved")); err != nil {
					t.Fatal(err)
				}
				if pass == "quick" {
					r.expire("Big")
					r.quick("Big", "Moved")
				} else {
					r.full()
				}
				r.full()
				if _, ok := r.f.node("Big"); ok != back {
					t.Errorf("on the server: %v", ok)
				}
				if back && (len(r.f.deletePaths()) > 0 || r.f.putBody(bigFile("Big", 0)) != "edited") {
					t.Errorf("deleted %v, sent %v", r.f.deletePaths(), r.f.putPaths())
				}
				if h := r.e.folderHoldsFor(r.pk); len(h) > 0 {
					t.Errorf("still held: %+v", h)
				}
				r.wantSettled()
			})
		}
	}
}

// The guard on bulk deletions judges a real one, at once.
func TestTheBulkDeleteGuardStillStopsAMassDeletion(t *testing.T) {
	r := newMoveRig(t, 120, nil) // more than half of everything
	r.watched()
	if err := os.RemoveAll(r.abs("Big")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := r.e.SyncPaths(context.Background(), r.p, []string{"Big"}); err == nil {
			t.Error("a quick pass was not refused")
		}
		if _, err := r.e.SyncOnce(context.Background(), r.p); err == nil {
			t.Error("a full pass was not refused")
		}
	}
	if d := r.f.deletePaths(); len(d) > 0 {
		t.Errorf("deleted %v", d)
	}
}

// And a move that size is a move, not a deletion.
func TestMovingMostOfTheAccountIsNotADeletion(t *testing.T) {
	r := newMoveRig(t, 120, nil)
	r.rename("Big", "Moved")
	r.quick("Big", "Moved")
	r.wantTree("Moved", "Big", 120)
	r.wantNoTraffic()
}

// From one sync folder into another: two servers' worth of difference, so
// never a MOVE. The new pair gets an upload, the old one a deletion.
func TestAMoveBetweenTwoSyncFolders(t *testing.T) {
	const n = 60
	r := newMoveRig(t, n, map[string]davNode{"Second": {isDir: true, etag: "e-2", fileid: "2"}}, "Second")
	p2 := Pair{LocalDir: t.TempDir(), RemoteRoot: "Second"}
	ctx := context.Background()
	r.settle(p2, "Second")
	if err := os.Rename(r.abs("Big"), filepath.Join(p2.LocalDir, "Big")); err != nil {
		t.Skip("cannot move between the temp folders:", err)
	}
	if _, err := r.e.SyncPaths(ctx, p2, []string{"Big"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.e.SyncOnce(ctx, p2); err != nil {
		t.Fatal(err)
	}
	r.quick("Big")
	r.wantMoves()
	if got := len(r.f.putPaths()); got != n {
		t.Errorf("%d uploads into the second folder, want %d", got, n)
	}
	if got := r.f.deletePaths(); !reflect.DeepEqual(got, []string{"Big"}) {
		t.Errorf("deleted %v", got)
	}
	if _, ok := r.f.node(path.Join("Second", bigFile("Big", 0))); !ok {
		t.Error("the files are not in the second folder")
	}
}

// A MOVE doesn't loosen what a paused folder is.
func TestAFrozenFolderSendsNoMove(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	if err := r.e.freezePair(r.p, config.Freeze{AtUnix: 1, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	r.rename("Big", "Moved")
	if _, err := r.e.SyncPaths(context.Background(), r.p, []string{"Big", "Moved"}); err == nil {
		t.Error("a paused folder synced")
	}
	if r.f.moveCount() != 0 {
		t.Error("a paused folder sent a MOVE")
	}
}

// Another computer gets the move as a rename: nothing removed, nothing fetched
// again, nothing for its damage guard to stop.
func TestTheOtherComputerSeesARename(t *testing.T) {
	const n = 120
	r := newMoveRig(t, n, nil)
	e2, st2 := newHookEngine(t, r.e.client.Server())
	p2 := Pair{LocalDir: t.TempDir()}
	ctx := context.Background()
	(&moveRig{t: t, f: r.f, e: e2, st: st2}).settle(p2, "")
	r.rename("Big", "Other/Moved")
	r.quick("Big", "Other/Moved")
	gets := len(r.f.gets())
	s, err := e2.syncRemoteDelta(ctx, p2)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.f.gets()) != gets || s.Downloaded+s.Failed != 0 || s.Moved != n {
		t.Errorf("stats %+v, %d downloads", s, len(r.f.gets())-gets)
	}
	if _, err := os.Stat(filepath.Join(p2.LocalDir, "Other", "Moved", "sub", "f001.txt")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(p2.LocalDir, "Big")); err == nil {
		t.Error("the old folder is still there")
	}
}

// newCapitals renames Big to BIG on the server alone, as the web page does.
func (r *moveRig) newCapitals(n int) {
	for _, d := range []string{"Big", "Big/sub"} {
		node, _ := r.f.node(d)
		r.f.delNode(d)
		r.f.setNode("BIG"+d[3:], node)
	}
	for i := 0; i < n; i++ {
		node, _ := r.f.node(bigFile("Big", i))
		r.f.delNode(bigFile("Big", i))
		r.f.setNode(bigFile("BIG", i), node)
	}
	r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
}

func (r *moveRig) onePass(kind string) {
	r.t.Helper()
	switch kind {
	case "poll":
		if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
			r.t.Fatal(err)
		}
	case "scoped":
		if _, err := r.e.SyncScope(context.Background(), r.p, ""); err != nil {
			r.t.Fatal(err)
		}
	default:
		r.full()
	}
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, n := range ents {
		names = append(names, n.Name())
	}
	return strings.Join(names, " ")
}

// Only the capitals change on the server. Windows has the same folder under both
// names, so taking the old one for gone deleted the files, and then the server's.
func TestTheOtherComputerSeesNewCapitals(t *testing.T) {
	const n = 40
	for _, pass := range []string{"poll", "full", "scoped"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, n, nil)
			if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
				t.Skip("this disk keeps the two names apart")
			}
			r.newCapitals(n)
			// One file is edited here, another there, and one is new there.
			writeLocal(t, r.p.LocalDir, bigFile("Big", 0), "edited here")
			r.f.setNode(bigFile("BIG", 2), davNode{etag: "e-new", body: "edited there", fileid: "b2"})
			r.f.setNode("BIG/extra.txt", davNode{etag: "e-x", body: "extra", fileid: "x"})
			r.onePass(pass)
			r.full()
			r.full()
			for i := 0; i < n; i++ {
				want := map[int]string{0: "edited here", 2: "edited there"}[i]
				if want == "" {
					want = fmt.Sprint("big ", i)
				}
				if b, err := os.ReadFile(r.abs(bigFile("BIG", i))); err != nil || string(b) != want {
					t.Fatalf("%s here: %q, %v", bigFile("BIG", i), b, err)
				}
				if node, _ := r.f.node(bigFile("BIG", i)); node.body != want {
					t.Fatalf("%s on the server: %q", bigFile("BIG", i), node.body)
				}
			}
			if b, _ := os.ReadFile(r.abs("BIG/extra.txt")); string(b) != "extra" {
				t.Errorf("the new file here: %q", b)
			}
			if d := r.f.deletePaths(); len(d) > 0 {
				t.Errorf("deleted on the server: %v", d)
			}
			if got := dirNames(t, r.p.LocalDir); got != "BIG Other" {
				t.Errorf("folders here: %s", got)
			}
			r.wantSettled()
		})
	}
}

// The same for a file.
func TestTheOtherComputerSeesAFilesNewCapitals(t *testing.T) {
	for _, pass := range []string{"poll", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, 4, nil)
			node, _ := r.f.node("Other/o001.txt")
			r.f.delNode("Other/o001.txt")
			r.f.setNode("Other/O001.TXT", node)
			r.f.setNode("Other", davNode{isDir: true, etag: "e-other2", fileid: "d3"})
			r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
			r.onePass(pass)
			r.full()
			if b, err := os.ReadFile(r.abs("Other/O001.TXT")); err != nil || string(b) != "other 1" {
				t.Fatalf("here: %q, %v", b, err)
			}
			if got := dirNames(t, r.abs("Other")); !strings.Contains(got, "O001.TXT") {
				t.Errorf("still the old name here: %s", got)
			}
			if _, ok := r.f.node("Other/O001.TXT"); !ok {
				t.Error("gone from the server")
			}
			r.wantNoTraffic()
			r.wantSettled()
		})
	}
}

// A program has a file in it open, so Windows won't rename the folder yet.
func TestNewCapitalsWaitForAnOpenFile(t *testing.T) {
	const n = 40
	r := newMoveRig(t, n, map[string]davNode{"Other/Deep": {isDir: true, etag: "e-deep", fileid: "dd"}})
	open, err := os.Open(r.abs(bigFile("Big", 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if os.Rename(r.abs("Big"), r.abs("Big2")) == nil {
		_ = os.Rename(r.abs("Big2"), r.abs("Big"))
		t.Skip("this system renames a folder with an open file")
	}
	r.newCapitals(n)
	writeLocal(t, r.p.LocalDir, "Other/new.txt", "unrelated")
	writeLocal(t, r.p.LocalDir, bigFile("Big", 2), "edited here")
	r.onePass("poll")
	r.f.setNode(bigFile("BIG", 4), davNode{etag: "t2", body: "edited there", fileid: "b4"})
	r.touchServer("BIG", "")
	r.full()
	r.onePass("poll")
	if r.f.putBody("Other/new.txt") != "unrelated" {
		t.Error("an unrelated file waited")
	}
	for i := 0; i < n; i++ {
		if _, err := os.Stat(r.abs(bigFile("Big", i))); err != nil {
			t.Fatal(err)
		}
	}
	if d := r.f.deletePaths(); len(d) > 0 {
		t.Fatalf("deleted %v", d)
	}
	open.Close()
	for i := 0; i < 3; i++ {
		r.onePass("poll")
	}
	if got := dirNames(t, r.p.LocalDir); got != "BIG Other" {
		t.Errorf("folders here: %s", got)
	}
	if h := r.e.folderHoldsFor(r.pk); len(h) > 0 {
		t.Errorf("still held: %+v", h)
	}
	for i := 0; i < n; i++ {
		want := map[int]string{2: "edited here", 4: "edited there"}[i]
		if want == "" {
			want = fmt.Sprint("big ", i)
		}
		if b, err := os.ReadFile(r.abs(bigFile("BIG", i))); err != nil || string(b) != want {
			t.Errorf("%s here: %q, %v", bigFile("BIG", i), b, err)
		}
		if node, _ := r.f.node(bigFile("BIG", i)); node.body != want {
			t.Errorf("%s on the server: %q", bigFile("BIG", i), node.body)
		}
	}
	r.wantSettled()
}

func TestDropHeldFoldersLeavesTheRest(t *testing.T) {
	e := &Engine{}
	e.setFolderHold("k", "a", folderHold{kind: holdRetry, to: "b"})
	e.setFolderHold("k", "gone", folderHold{kind: holdSpelling, to: "x"})
	acts := []engine.Action{
		{Kind: engine.ActDeleteRemote, Path: "a/f"},
		{Kind: engine.ActUpload, Path: "b/f"},
		{Kind: engine.ActMoveRemote, Path: "c", Dest: "b/c"},
		{Kind: engine.ActUpload, Path: "bb"},
		{Kind: engine.ActDeleteRemote, Path: "gone"},
	}
	got, dropped := e.dropHeldFolders("k", acts, true)
	if want := []string{"a/f", "b/f", "c", "b/c"}; !reflect.DeepEqual(dropped, want) {
		t.Errorf("dropped %v, want %v", dropped, want)
	}
	if len(got) != 2 || got[0].Path != "bb" || got[1].Path != "gone" {
		t.Errorf("kept %+v", got)
	}
	if got, dropped := e.dropHeldFolders("other pair", acts, false); len(got) != len(acts) || len(dropped) > 0 {
		t.Errorf("another pair's plan was cut to %+v", got)
	}
}

// The folder a held one was in goes too. Deleting it on the server would take
// the held folder's only copy there along with it.
func TestTheFolderAroundAHeldOneIsNotDeleted(t *testing.T) {
	for _, pass := range []string{"quick", "full"} {
		t.Run(pass, func(t *testing.T) {
			r := newMoveRig(t, 60, nil)
			r.f.onMOVE = func(string, string) (int, bool) { return 423, false }
			r.rename("Big/sub", "Moved")
			r.quick("Big/sub", "Moved")
			if err := os.RemoveAll(r.abs("Big")); err != nil {
				t.Fatal(err)
			}
			if pass == "quick" {
				r.quick("Big")
			} else {
				r.full()
			}
			r.touchServer("Big", "") // deletions in it give it a new etag
			if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < 60; i += 2 {
				if _, ok := r.f.node(bigFile("Big", i)); !ok {
					t.Fatalf("%s was deleted before its move was settled", bigFile("Big", i))
				}
			}
			// The move goes through, and the deletion right after it.
			r.f.onMOVE = nil
			r.expire("Big/sub")
			r.quick("Big/sub", "Moved")
			r.wantMoves("Big/sub -> Moved")
			if _, ok := r.f.node("Big"); ok {
				t.Error("the folder around it is still on the server")
			}
			if got := r.f.putPaths(); len(got) > 0 {
				t.Errorf("uploaded %v", got)
			}
			r.wantSettled()
		})
	}
}

// A file whose new place holds a different one waits for the user. Until then
// the server's old copy is the only one it has, after a restart too.
func TestAConflictInTheNewPlaceKeepsTheOldCopy(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	r.e.SetConflictPolicy(transfer.PolicyAsk)
	r.rename("Big", "Dest")
	r.f.setNode("Dest", davNode{isDir: true, etag: "e-dest", fileid: "z"})
	r.f.setNode(bigFile("Dest", 0), davNode{etag: "e-t", body: "theirs, and different", fileid: "t"})
	r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
	kept := func(when string) {
		t.Helper()
		if node, ok := r.f.node(bigFile("Big", 0)); !ok || node.body != "big 0" {
			t.Fatalf("%s: the old copy is gone though its conflict still waits", when)
		}
		if node, _ := r.f.node(bigFile("Dest", 0)); node.body != "theirs, and different" {
			t.Fatalf("%s: their file was replaced by %q", when, node.body)
		}
	}
	r.quick("Big", "Dest")
	kept("first pass")
	r.quick("Big")
	kept("the old place alone")
	if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
		t.Fatal(err)
	}
	r.full()
	kept("later passes")
	r.e.folderMu.Lock()
	r.e.folderHolds = nil // a new process
	r.e.folderMu.Unlock()
	r.e.setConflicts(r.p, nil)
	r.full()
	kept("after a restart")
	r.full()
	kept("and the pass after that")

	r.e.SetConflictPolicy(transfer.PolicyAuto)
	r.full()
	r.full()
	if _, ok := r.f.node("Big"); ok {
		t.Error("the old folder is still there with the conflict settled")
	}
	r.wantSettled()
}

// While a folder goes file by file, a pass over a few paths doesn't know which
// of its files are still to be sent. It must not delete their old copies.
func TestAQuickPassKeepsWhatIsStillToBeSent(t *testing.T) {
	r := newMoveRig(t, 60, map[string]davNode{"RO": {isDir: true, etag: "e-ro", fileid: "ro"}})
	refuse := func(rel string) int {
		if relUnder(rel, "RO") {
			return 403
		}
		return 0
	}
	r.f.onMOVE = func(_, to string) (int, bool) { return refuse(to), false }
	r.f.failPUT, r.f.failMK = refuse, refuse
	r.rename("Big", "RO/Big")
	r.quick("Big", "RO/Big")
	r.quick(bigFile("Big", 0), bigFile("Big", 1))
	r.f.setNode(bigFile("Big", 2), davNode{etag: "e-b2", body: "big 2", fileid: "b2"})
	r.f.setNode("Big", davNode{isDir: true, etag: "e-big2", fileid: "d1"})
	r.f.setNode("", davNode{isDir: true, etag: "e-root2", fileid: "0"})
	if _, err := r.e.syncRemoteDelta(context.Background(), r.p); err != nil {
		t.Fatal(err)
	}
	if d := r.f.deletePaths(); len(d) > 0 {
		t.Errorf("deleted %v", d)
	}
}

// The server tells Docs and docs apart and has both; this disk has one item for
// the two. That is no change of capitals: nothing is renamed or deleted on the
// server, whichever of the two the baseline knows, and the pass ends.
func TestTwoNamesOnTheServerForOneItemHere(t *testing.T) {
	for _, tracked := range []string{"both", "the old one"} {
		for _, pass := range []string{"full", "quick", "poll"} {
			for _, kind := range []string{"folder", "file"} {
				t.Run(tracked+", "+pass+", "+kind, func(t *testing.T) {
					r := newMoveRig(t, 4, nil)
					if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
						t.Skip("this disk keeps the two names apart")
					}
					one, two := "Docs", "docs"
					nodes := map[string]davNode{}
					if kind == "folder" {
						nodes["Docs"] = davNode{isDir: true, etag: "D", fileid: "D"}
						nodes["docs"] = davNode{isDir: true, etag: "d", fileid: "d"}
						nodes["Docs/a.txt"] = davNode{etag: "Da", body: "same", fileid: "Da"}
						nodes["docs/a.txt"] = davNode{etag: "da", body: "same", fileid: "da"}
					} else {
						one, two = "Docs.txt", "docs.txt"
						nodes[one] = davNode{etag: "Da", body: "same", fileid: "Da"}
						nodes[two] = davNode{etag: "da", body: "same", fileid: "da"}
					}
					item := two
					if kind == "folder" {
						item += "/a.txt"
					}
					writeLocal(t, r.p.LocalDir, item, "same")
					fi, err := os.Stat(r.abs(item))
					if err != nil {
						t.Fatal(err)
					}
					var rows []engine.BaselineState
					for rel, node := range nodes {
						r.f.setNode(rel, node)
						if tracked != "both" && relUnder(rel, two) {
							continue
						}
						b := engine.BaselineState{Path: rel, IsDir: node.isDir, RemoteETag: node.etag, RemoteFileID: node.fileid}
						if !node.isDir {
							sum := sha1.Sum([]byte(node.body))
							b.LocalSize, b.LocalMTimeNanos, b.ContentSHA1 = fi.Size(), fi.ModTime().UnixNano(), hex.EncodeToString(sum[:])
						}
						rows = append(rows, b)
					}
					if err := r.st.UpsertBaselineBatch(r.pk, rows); err != nil {
						t.Fatal(err)
					}
					r.touchServer("")
					done := make(chan struct{})
					go func() {
						defer close(done)
						for i := 0; i < 3; i++ {
							if pass == "quick" {
								_, _ = r.e.SyncPaths(context.Background(), r.p, []string{one, two, item})
							} else {
								r.onePass(pass)
							}
						}
						r.full()
						r.full()
					}()
					select {
					case <-done:
					case <-time.After(20 * time.Second):
						t.Fatal("the pass never ends")
					}
					for rel, node := range nodes {
						if got, ok := r.f.node(rel); !ok || got.body != node.body {
							t.Errorf("%s on the server: %+v (there: %v)", rel, got, ok)
						}
					}
					if r.f.moveCount() > 0 || len(r.f.deletePaths()) > 0 {
						t.Errorf("MOVEs %v, deleted %v", r.f.moveLog(), r.f.deletePaths())
					}
					if b, _ := os.ReadFile(r.abs(item)); string(b) != "same" {
						t.Errorf("here: %q", b)
					}

					// The server drops one of them. What is here is the other.
					for rel := range nodes {
						if relUnder(rel, one) {
							r.f.delNode(rel)
						}
					}
					r.touchServer("")
					r.onePass("poll")
					r.full()
					r.full()
					if b, _ := os.ReadFile(r.abs(item)); string(b) != "same" {
						t.Errorf("after one was dropped, here: %q", b)
					}
					if _, ok := r.f.node(item); !ok {
						t.Error("the one that stayed was deleted on the server")
					}
				})
			}
		}
	}
}

func TestSpellingsThatPointAtEachOther(t *testing.T) {
	e := &Engine{}
	later := time.Now().Add(time.Hour)
	e.setFolderHold("k", "Docs", folderHold{kind: holdSpelling, to: "docs", until: later})
	e.setFolderHold("k", "docs", folderHold{kind: holdSpelling, to: "Docs", until: later})
	if h := e.folderHoldsFor("k"); len(h) != 1 {
		t.Errorf("both held: %+v", h)
	}
	if got := e.serverSpelling("k", "Docs/a.txt", false); got != "docs/a.txt" {
		t.Errorf("spelled %q", got)
	}
}

// The server's new capitals wait on an open file. That the folder is still here
// under its old name is what such a wait looks like, not its end: another folder
// going in the same batch must not end it, or the folder was deleted here with
// work in it that was never sent.
func TestAnotherFolderDoesNotEndTheWaitForCapitals(t *testing.T) {
	const n = 40
	for _, how := range []string{"nothing", "delete", "move"} {
		t.Run(how, func(t *testing.T) {
			r := newMoveRig(t, n, map[string]davNode{
				"Third":       {isDir: true, etag: "e-t", fileid: "t"},
				"Third/a.txt": {etag: "e-ta", body: "a", fileid: "ta"},
			})
			r.watched()
			open, err := os.Open(r.abs(bigFile("Big", 0)))
			if err != nil {
				t.Fatal(err)
			}
			defer open.Close()
			if os.Rename(r.abs("Big"), r.abs("Big2")) == nil {
				_ = os.Rename(r.abs("Big2"), r.abs("Big"))
				t.Skip("this system renames a folder with an open file")
			}
			r.newCapitals(n)
			r.onePass("poll")
			if h, ok := r.e.folderHold(r.pk, "Big"); !ok || h.kind != holdCapitals {
				t.Fatalf("not waiting: %+v", h)
			}
			writeLocal(t, r.p.LocalDir, "Big/sub/mynew.txt", "never sent")
			writeLocal(t, r.p.LocalDir, bigFile("Big", 1), "my edit")
			r.quick("Big/sub/mynew.txt", bigFile("Big", 1), "Big/sub")
			open.Close()
			batch := []string{"Big"}
			switch how {
			case "delete":
				if err := os.RemoveAll(r.abs("Third")); err != nil {
					t.Fatal(err)
				}
				batch = append(batch, "Third")
			case "move":
				r.rename("Third", "Fourth")
				batch = append(batch, "Third", "Fourth")
			}
			r.quick(batch...)
			if b, _ := os.ReadFile(r.abs("Big/sub/mynew.txt")); string(b) != "never sent" {
				t.Fatalf("the unsent file here: %q", b)
			}
			r.onePass("poll")
			r.full()
			r.full()
			for rel, want := range map[string]string{"BIG/sub/mynew.txt": "never sent", bigFile("BIG", 1): "my edit"} {
				if b, _ := os.ReadFile(r.abs(rel)); string(b) != want {
					t.Errorf("%s here: %q", rel, b)
				}
				if node, _ := r.f.node(rel); node.body != want {
					t.Errorf("%s on the server: %q", rel, node.body)
				}
			}
			r.wantSettled()
		})
	}
}

// A quick pass hears that the server no longer has a folder that is still here.
// It only asked about a few names, so it can't tell a deletion from a rename.
func TestAFolderTheServerLostIsForAFullPass(t *testing.T) {
	const n = 40
	t.Run("new capitals", func(t *testing.T) {
		r := newMoveRig(t, n, nil)
		if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
			t.Skip("this disk keeps the two names apart")
		}
		r.newCapitals(n)
		writeLocal(t, r.p.LocalDir, "Big/mynew.txt", "never sent")
		r.quick("Big/mynew.txt", "Big")
		r.full()
		if b, _ := os.ReadFile(r.abs("BIG/mynew.txt")); string(b) != "never sent" {
			t.Errorf("here: %q", b)
		}
		if node, _ := r.f.node("BIG/mynew.txt"); node.body != "never sent" {
			t.Errorf("on the server: %q", node.body)
		}
		if d := r.f.deletePaths(); len(d) > 0 {
			t.Errorf("deleted %v", d)
		}
		r.wantSettled()
	})
	t.Run("really deleted", func(t *testing.T) {
		r := newMoveRig(t, 4, nil)
		r.f.delNode("Big")
		r.f.delNode("Big/sub")
		for i := 0; i < 4; i++ {
			r.f.delNode(bigFile("Big", i))
		}
		r.touchServer("")
		r.quick("Big")
		if _, err := os.Stat(r.abs("Big")); err == nil {
			t.Error("a folder deleted on the server is still here")
		}
		r.wantSettled()
	})
}

// While a failed MOVE waits, so much in the folder is edited that it no longer
// counts as the same one. Its files go one by one, and the old copies are all
// the server has until it takes the new ones.
func TestEditsWhileAMoveWaitsKeepTheOldCopies(t *testing.T) {
	const n = 20
	for _, edited := range []int{5, n} {
		t.Run(fmt.Sprint(edited), func(t *testing.T) {
			r := newMoveRig(t, n, nil)
			r.watched()
			r.f.onMOVE = func(from, _ string) (int, bool) {
				if from == "Big" {
					return 423, false
				}
				return 0, true
			}
			r.rename("Big", "Moved")
			r.quick("Big", "Moved")
			for i := 0; i < edited; i++ {
				writeLocal(t, r.p.LocalDir, bigFile("Moved", i), fmt.Sprint("edited here ", i))
			}
			r.f.failPUT = func(string) int { return 507 }
			r.expire("Big")
			r.quick("Big", "Moved")
			r.full()
			r.full()
			for i := 0; i < n; i++ {
				_, old := r.f.node(bigFile("Big", i))
				if _, now := r.f.node(bigFile("Moved", i)); !old && !now {
					t.Fatalf("the server has no copy of file %d", i)
				}
			}
			r.f.failPUT = nil
			for i := 0; i < 3; i++ {
				r.full()
			}
			for i := 0; i < n; i++ {
				want := fmt.Sprint("big ", i)
				if i < edited {
					want = fmt.Sprint("edited here ", i)
				}
				if node, _ := r.f.node(bigFile("Moved", i)); node.body != want {
					t.Errorf("file %d on the server: %q", i, node.body)
				}
			}
			if _, ok := r.f.node("Big"); ok {
				t.Error("the old folder is still on the server")
			}
			r.wantSettled()
		})
	}
}

// The server keeps refusing a folder's new capitals, which is shown in "Can't
// sync". That isn't something unsent: the folder around it can still be deleted.
func TestDeletingTheFolderAroundRefusedCapitals(t *testing.T) {
	r := newMoveRig(t, 60, nil)
	if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
		t.Skip("this disk keeps the two names apart")
	}
	r.watched()
	r.f.onMOVE = func(string, string) (int, bool) { return 403, false }
	r.rename("Big/sub", "Big/SUB")
	r.quick("Big/sub", "Big/SUB")
	if len(r.e.refusedCapitals(r.pk)) != 1 {
		t.Fatal("the refusal isn't shown")
	}
	if err := os.RemoveAll(r.abs("Big")); err != nil {
		t.Fatal(err)
	}
	r.quick("Big/SUB", "Big")
	if _, ok := r.f.node("Big"); ok {
		t.Error("the deletion never reached the server")
	}
	r.full()
	if got := r.e.refusedCapitals(r.pk); len(got) > 0 {
		t.Errorf("still shown: %+v", got)
	}
	r.wantSettled()
}

// twins puts two names on the server and records both, while this disk has one
// item, spelled one, holding here.
func (r *moveRig) twins(nodes map[string]davNode, one, two string, here map[string]string) {
	r.t.Helper()
	if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
		r.t.Skip("this disk keeps the two names apart")
	}
	for rel, body := range here {
		writeLocal(r.t, r.p.LocalDir, rel, body)
	}
	var rows []engine.BaselineState
	for rel, node := range nodes {
		r.f.setNode(rel, node)
		b := engine.BaselineState{Path: rel, IsDir: node.isDir, RemoteETag: node.etag, RemoteFileID: node.fileid}
		if !node.isDir {
			sum := sha1.Sum([]byte(node.body))
			b.LocalSize, b.ContentSHA1 = int64(len(node.body)), hex.EncodeToString(sum[:])
			fi, err := os.Stat(r.abs(rel))
			if err != nil {
				r.t.Fatal(err)
			}
			b.LocalMTimeNanos = fi.ModTime().UnixNano()
			if got, _ := os.ReadFile(r.abs(rel)); string(got) != node.body {
				b.LocalMTimeNanos -= int64(time.Hour) // written before the other one
			}
		}
		rows = append(rows, b)
	}
	if err := r.st.UpsertBaselineBatch(r.pk, rows); err != nil {
		r.t.Fatal(err)
	}
	r.touchServer("")
}

// Of two names that are one item here, the server drops the one this disk
// spells it with. The other one stays on the server, and its content too.
func TestTheServerDropsTheSpellingWeHave(t *testing.T) {
	for _, pass := range []string{"full", "poll", "quick"} {
		for _, kind := range []string{"folder", "file"} {
			for _, same := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, same=%v", pass, kind, same), func(t *testing.T) {
					theirs := "the other one's"
					mine := theirs
					if !same {
						mine = "the dropped one's"
					}
					one, two, in := "Docs.txt", "docs.txt", ""
					nodes := map[string]davNode{}
					if kind == "folder" {
						one, two, in = "Docs", "docs", "/a.txt"
						nodes[one] = davNode{isDir: true, etag: "D", fileid: "D"}
						nodes[two] = davNode{isDir: true, etag: "d", fileid: "d"}
					}
					nodes[one+in] = davNode{etag: "Da", body: mine, fileid: "Da"}
					nodes[two+in] = davNode{etag: "da", body: theirs, fileid: "da"}
					r := newMoveRig(t, 4, nil)
					r.twins(nodes, one, two, map[string]string{one + in: mine})
					r.f.delNode(one + in)
					r.f.delNode(one)
					r.touchServer("")
					if pass == "quick" {
						r.e.askedByName.Store(filepath.Clean(r.abs(one)), struct{}{})
						batch := []string{one}
						if in != "" {
							batch = append(batch, one+in)
						}
						r.quick(batch...)
					} else {
						r.onePass(pass)
					}
					for i := 0; i < 3; i++ {
						r.full()
					}
					if node, ok := r.f.node(two + in); !ok || node.body != theirs {
						t.Errorf("the one that stayed is %q on the server (there: %v)", node.body, ok)
					}
					if d := r.f.deletePaths(); len(d) > 0 {
						t.Errorf("deleted on the server: %v", d)
					}
					if got := dirNames(t, r.p.LocalDir); !strings.Contains(got, two) {
						t.Errorf("here: %s", got)
					}
					// What was here is still somewhere, whichever way it was settled.
					found := false
					_ = filepath.WalkDir(r.p.LocalDir, func(p string, d os.DirEntry, err error) error {
						if err == nil && !d.IsDir() {
							b, _ := os.ReadFile(p)
							found = found || string(b) == mine
						}
						return nil
					})
					if !found {
						t.Errorf("%q is gone from this disk", mine)
					}
				})
			}
		}
	}
}

// Two folders on the server that are one here, each with a file the other
// lacks. The one folder here holds both files, and neither is missing.
func TestTwoServerFoldersInOneHere(t *testing.T) {
	nodes := map[string]davNode{
		"Docs":           {isDir: true, etag: "D", fileid: "D"},
		"docs":           {isDir: true, etag: "d", fileid: "d"},
		"Docs/a.txt":     {etag: "Da", body: "a", fileid: "Da"},
		"docs/b.txt":     {etag: "db", body: "b", fileid: "db"},
		"docs/sub":       {isDir: true, etag: "ds", fileid: "ds"},
		"docs/sub/c.txt": {etag: "dc", body: "c", fileid: "dc"},
	}
	files := map[string]string{"Docs/a.txt": "a", "Docs/b.txt": "b", "Docs/sub/c.txt": "c"}
	check := func(t *testing.T, r *moveRig) {
		t.Helper()
		for rel, want := range nodes {
			if got, ok := r.f.node(rel); !ok || got.body != want.body {
				t.Errorf("%s on the server: %q (there: %v)", rel, got.body, ok)
			}
		}
		for rel, want := range files {
			if b, _ := os.ReadFile(r.abs(rel)); string(b) != want {
				t.Errorf("%s here: %q", rel, b)
			}
		}
		if r.f.moveCount() > 0 || len(r.f.deletePaths()) > 0 {
			t.Errorf("MOVEs %v, deleted %v", r.f.moveLog(), r.f.deletePaths())
		}
	}
	for _, known := range []bool{true, false} {
		for _, first := range []string{"full", "poll", "quick"} {
			t.Run(fmt.Sprintf("known=%v, %s", known, first), func(t *testing.T) {
				r := newMoveRig(t, 4, nil)
				if known {
					r.twins(nodes, "Docs", "docs", files)
				} else {
					if !sameOnDisk(r.abs("Big"), r.abs("BIG")) {
						t.Skip("this disk keeps the two names apart")
					}
					for rel, node := range nodes {
						r.f.setNode(rel, node)
					}
					r.touchServer("")
					r.onePass("poll")
				}
				for i := 0; i < 3; i++ {
					if first == "quick" {
						r.quick("Docs", "Docs/a.txt", "Docs/b.txt", "Docs/sub", "Docs/sub/c.txt")
					} else {
						r.onePass(first)
					}
				}
				r.full()
				r.onePass("poll")
				r.full()
				check(t, r)
			})
		}
	}
	// One of the server's folders loses a file that the other one has as well.
	for _, pass := range []string{"full", "poll"} {
		t.Run("a file dropped from one, "+pass, func(t *testing.T) {
			r := newMoveRig(t, 4, nil)
			with := map[string]davNode{"docs/a.txt": {etag: "da", body: "a", fileid: "da"}}
			for rel, node := range nodes {
				with[rel] = node
			}
			r.twins(with, "Docs", "docs", files)
			r.f.delNode("Docs/a.txt")
			r.touchServer("Docs", "")
			r.onePass(pass)
			r.full()
			r.full()
			if b, _ := os.ReadFile(r.abs("Docs/a.txt")); string(b) != "a" {
				t.Errorf("here: %q", b)
			}
			if _, ok := r.f.node("docs/a.txt"); !ok {
				t.Error("the other folder's file was deleted on the server")
			}
		})
	}
	// Someone renames a file here. It arrives under its new name.
	t.Run("a rename here", func(t *testing.T) {
		r := newMoveRig(t, 4, nil)
		r.twins(nodes, "Docs", "docs", files)
		r.rename("Docs/b.txt", "Docs/new.txt")
		r.full()
		r.full()
		if n, _ := r.f.node("Docs/new.txt"); n.body != "b" {
			t.Errorf("on the server: %q", n.body)
		}
	})
}
