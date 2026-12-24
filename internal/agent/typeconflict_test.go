package agent

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otherworld-dev/othersync/internal/transfer"
)

// A file here and a new, empty folder of the same name on the server: the file
// was set aside but the folder was never made here, while a row saying it was
// synced was written all the same. The next pass read that as the user deleting
// the folder and deleted it on the server.
func TestAFolderThatClashedWithAFileIsNotDeletedOnTheServer(t *testing.T) {
	for _, policy := range []transfer.ConflictPolicy{transfer.PolicyAuto, transfer.PolicyAsk} {
		f := newFakeDAV(map[string]davNode{
			"":         {isDir: true, etag: "e-root"},
			"keep.txt": {etag: "e-keep", body: "k"},
		})
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		e, _ := newHookEngine(t, srv.URL)
		e.SetConflictPolicy(policy)
		p := Pair{LocalDir: t.TempDir()}
		sync := func(what string) {
			t.Helper()
			if _, err := e.SyncOnce(context.Background(), p); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		sync("seed")

		if err := os.WriteFile(filepath.Join(p.LocalDir, "Plans"), []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.setNode("Plans", davNode{isDir: true, etag: "e-plans"})
		f.setNode("", davNode{isDir: true, etag: "e-root2"})
		for _, what := range []string{"clash", "second", "third"} {
			sync(what)
		}

		if d := f.deletePaths(); len(d) != 0 {
			t.Fatalf("policy %v: deleted on the server: %v", policy, d)
		}
		if fi, err := os.Stat(filepath.Join(p.LocalDir, "Plans")); err != nil || !fi.IsDir() {
			t.Errorf("policy %v: the server's folder is not here: %v", policy, err)
		}
		aside := ""
		for _, put := range f.putPaths() {
			if strings.Contains(put, "conflicted copy") {
				aside = put
			}
		}
		if aside == "" || f.putBody(aside) != "mine" {
			t.Errorf("policy %v: the user's file was not kept and sent: %v", policy, f.putPaths())
		}
	}
}
