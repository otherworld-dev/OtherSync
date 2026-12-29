package main

import (
	"path/filepath"
	"testing"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/config"
)

// A file in a background account's folder belongs to that account, whichever
// account the windows show.
func TestRemotePathForLocalNamesTheOwningAccount(t *testing.T) {
	t.Chdir(t.TempDir()) // the bare engines below read their pairs from here
	root := t.TempDir()
	a := &App{eng: &agent.Engine{Account: account.Account{ID: "a"}}}
	a.addSecondary("b", &secondaryEngine{eng: &agent.Engine{Account: account.Account{ID: "b"}}})
	a.addMount(filepath.Join(root, "A"), &odMount{accountID: "a"})
	a.addMount(filepath.Join(root, "B"), &odMount{accountID: "b", remoteRoot: "/Work/"})

	for _, c := range []struct {
		path, acct, remote string
		ok                 bool
	}{
		{filepath.Join(root, "A", "x.txt"), "a", "x.txt", true},
		{filepath.Join(root, "B", "sub", "y.txt"), "b", "Work/sub/y.txt", true},
		{filepath.Join(root, "B"), "b", "Work", true},
		{filepath.Join(root, "B2", "y.txt"), "", "", false},
		{filepath.Join(root, "z.txt"), "", "", false},
	} {
		acct, remote, ok := a.remotePathForLocal(c.path)
		if acct != c.acct || remote != c.remote || ok != c.ok {
			t.Errorf("%s = %q, %q, %v; want %q, %q, %v", c.path, acct, remote, ok, c.acct, c.remote, c.ok)
		}
	}
}

// The same for a live folder, which used not to be found at all.
func TestRemotePathForLocalFindsABackgroundLiveFolder(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "Docs")
	if err := (config.Dirs{}).SavePairs([]config.SyncPair{{LocalDir: dir, RemoteRoot: "/Docs"}}); err != nil {
		t.Fatal(err)
	}
	a := &App{}
	a.addSecondary("b", &secondaryEngine{eng: &agent.Engine{Account: account.Account{ID: "b"}}})
	acct, remote, ok := a.remotePathForLocal(filepath.Join(dir, "x.txt"))
	if acct != "b" || remote != "Docs/x.txt" || !ok {
		t.Fatalf("got %q, %q, %v", acct, remote, ok)
	}
	if got := a.syncFolders(); len(got) != 1 || got[0] != dir {
		t.Fatalf("syncFolders = %v, want %q", got, dir)
	}
}

// The Explorer menu keeps to the sync folders, but shows everywhere while
// they aren't known.
func TestInsideSyncFolder(t *testing.T) {
	t.Chdir(t.TempDir())
	root := t.TempDir()
	in, out := filepath.Join(root, "A", "x.txt"), filepath.Join(root, "x.txt")
	a := &App{}
	a.addMount(filepath.Join(root, "A"), &odMount{accountID: "a"})
	if !a.insideSyncFolder(out) {
		t.Error("said no while the accounts were still starting")
	}
	a.menu.open()
	if !a.insideSyncFolder(in) || a.insideSyncFolder(out) {
		t.Error("want yes inside the folder and no outside it")
	}
	a.dropMount(filepath.Join(root, "A"))
	if !a.insideSyncFolder(out) {
		t.Error("said no with no sync folder at all")
	}
}

// Started by the menu: every request is kept, not just the last of each kind,
// and handed back once, in order.
func TestMenuRequestsWaitForTheAccounts(t *testing.T) {
	a := &App{}
	want := []menuItem{{"--keep", "a"}, {"--keep", "b"}, {"--free", "c"}, {"--share", "d"}, {"--sync-first", "e"}}
	for _, it := range want {
		a.runMenuVerb(it.verb, it.path)
	}
	a.runMenuVerb("--share", "") // an empty argument is nothing
	got := a.menu.open()
	if len(got) != len(want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("kept %v, want %v", got, want)
		}
	}
	if again := a.menu.open(); len(again) != 0 {
		t.Fatalf("handed back twice: %v", again)
	}
	if a.menu.hold(menuItem{"--keep", "x"}) {
		t.Fatal("still holding requests once open")
	}

	var full menuQueue
	for range menuQueueMax + 10 {
		full.hold(menuItem{"--keep", "x"})
	}
	if n := len(full.open()); n != menuQueueMax {
		t.Fatalf("kept %d, want at most %d", n, menuQueueMax)
	}
}

func TestMenuRequest(t *testing.T) {
	for _, v := range menuVerbs {
		if verb, p := menuRequest([]string{"app.exe", v, `C:\a b.txt`}); verb != v || p != `C:\a b.txt` {
			t.Errorf("%s: got %q, %q", v, verb, p)
		}
	}
	if verb, p := menuRequest([]string{"app.exe", "--app", "calendar"}); verb != "" || p != "" {
		t.Errorf("got %q, %q for something else", verb, p)
	}
}
