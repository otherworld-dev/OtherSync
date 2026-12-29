package state

import (
	"testing"

	"github.com/otherworld-dev/othersync/internal/engine"
)

// A folder moved on the server takes its rows with it, whole, and nothing that
// merely looks like it (Deck d1225).
func TestMoveBaselineUnder(t *testing.T) {
	for _, cache := range []bool{false, true} {
		s := openTemp(t, cache)
		const pk = "k"
		rows := []engine.BaselineState{
			{Path: "p", IsDir: true, RemoteETag: "e-p"},
			{Path: "p/a_b", IsDir: true, RemoteETag: "e-old", RemoteFileID: "7"},
			{Path: "p/a_b/Ünï", IsDir: true, RemoteETag: "e-u", RemoteFileID: "8", MountRoot: true},
			{Path: "p/a_b/Ünï/ß.txt", RemoteETag: "e-f", RemoteFileID: "9", LocalSize: 3, LocalMTimeNanos: 42, ContentSHA1: "aa", ContentKey: "ck"},
			{Path: "p/a_b!/x.txt", RemoteETag: "no"},
			{Path: "p/axb/x.txt", RemoteETag: "no"},
			{Path: "p/A_B/x.txt", RemoteETag: "no"},
			{Path: "q/new/stale.txt", RemoteETag: "left over"},
		}
		if err := s.UpsertBaselineBatch(pk, rows); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertBaseline("other", engine.BaselineState{Path: "p/a_b/z", RemoteETag: "z"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.LoadBaseline(pk); err != nil { // makes the cache resident when on
			t.Fatal(err)
		}
		if err := s.MoveBaselineUnder(pk, "p/a_b", "q/new"); err != nil {
			t.Fatal(err)
		}
		fromDB, err := s.queryBaseline(pk)
		if err != nil {
			t.Fatal(err)
		}
		served, _ := s.LoadBaseline(pk)
		for which, got := range map[string]map[string]engine.BaselineState{"db": fromDB, "served": served} {
			if len(got) != len(rows)-1 {
				t.Errorf("cache=%v %s: %d rows, want %d: %v", cache, which, len(got), len(rows)-1, got)
			}
			if b := got["q/new"]; !b.IsDir || b.RemoteETag != "" || b.RemoteFileID != "7" || b.Path != "q/new" {
				t.Errorf("cache=%v %s: folder row = %+v", cache, which, b)
			}
			if b := got["q/new/Ünï"]; b.RemoteETag != "e-u" || !b.MountRoot {
				t.Errorf("cache=%v %s: subfolder row = %+v", cache, which, b)
			}
			want := rows[3]
			want.Path = "q/new/Ünï/ß.txt"
			if b := got[want.Path]; b != want {
				t.Errorf("cache=%v %s: file row = %+v, want %+v", cache, which, b, want)
			}
			for _, p := range []string{"p/a_b!/x.txt", "p/axb/x.txt", "p/A_B/x.txt", "p"} {
				if _, ok := got[p]; !ok {
					t.Errorf("cache=%v %s: %s was moved too", cache, which, p)
				}
			}
		}
		if o, _ := s.LoadBaseline("other"); len(o) != 1 {
			t.Errorf("cache=%v: another pair's rows were touched: %v", cache, o)
		}
		for _, bad := range [][2]string{{"", "x"}, {"x", ""}, {"a", "a/b"}, {"a/b", "a"}, {"a", "a"}} {
			if err := s.MoveBaselineUnder(pk, bad[0], bad[1]); err == nil {
				t.Errorf("moving %q to %q was accepted", bad[0], bad[1])
			}
		}
	}
}

// Only the capitals change: two different names to the baseline.
func TestMoveBaselineUnderCaseOnly(t *testing.T) {
	s := openTemp(t, true)
	for _, b := range []engine.BaselineState{{Path: "Docs", IsDir: true}, {Path: "Docs/a.txt", LocalSize: 1}} {
		if err := s.UpsertBaseline("k", b); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MoveBaselineUnder("k", "Docs", "docs"); err != nil {
		t.Fatal(err)
	}
	m, _ := s.queryBaseline("k")
	if _, ok := m["docs/a.txt"]; !ok || len(m) != 2 {
		t.Fatalf("rows after the rename: %v", m)
	}
}
