package main

import (
	"os"
	"strings"
	"testing"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/config"
)

func TestAcctEngineNeverFallsBack(t *testing.T) {
	ea := &agent.Engine{Account: account.Account{ID: "a"}}
	eb := &agent.Engine{Account: account.Account{ID: "b"}}
	a := &App{eng: ea}
	a.addSecondary("b", &secondaryEngine{eng: eb})
	a.addSecondary("c", &secondaryEngine{})

	for _, id := range []string{"", "a"} {
		if got, err := a.acctEngine(id); err != nil || got != ea {
			t.Fatalf("acctEngine(%q) = %v, %v; want A", id, got, err)
		}
	}
	if got, err := a.acctEngine("b"); err != nil || got != eb {
		t.Fatalf("acctEngine(b) = %v, %v; want B", got, err)
	}
	for _, id := range []string{"c", "zz"} {
		if got, err := a.acctEngine(id); got != nil || err != errAccountNotRunning {
			t.Fatalf("acctEngine(%q) = %v, %v; want nil, errAccountNotRunning", id, got, err)
		}
	}
	if !a.isShown(ea) || a.isShown(eb) || a.isShown(nil) {
		t.Fatal("isShown wrong")
	}
}

func TestAcctEngineSignedOut(t *testing.T) {
	if got, err := (&App{}).acctEngine(""); got != nil || err == nil {
		t.Fatalf("got %v, %v; want nil and an error", got, err)
	}
}

func TestPairsAndBaseDirFromDisk(t *testing.T) {
	d := config.Dirs{Config: t.TempDir(), Data: t.TempDir()}
	_ = d.WithAccount("b").SavePairs([]config.SyncPair{{LocalDir: `C:\B\Docs`, RemoteRoot: "/Docs"}})
	_ = d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) { s.BaseDir = `C:\B` })

	got := pairsFromDisk(d, "b")
	if len(got) != 1 || got[0].LocalDir != `C:\B\Docs` {
		t.Fatalf("pairsFromDisk(b) = %v", got)
	}
	if len(pairsFromDisk(d, "a")) != 0 {
		t.Fatal("account a should have no pairs")
	}
	if g := baseDirFromDisk(d, "b"); g != `C:\B` {
		t.Fatalf("baseDir = %q", g)
	}
	_ = d.WithAccount("b").SavePairs([]config.SyncPair{
		{LocalDir: `C:\B\Docs`, RemoteRoot: "/Docs"},
		{LocalDir: `C:\B\All`, RemoteRoot: ""},
	})
	if g := baseDirFromDisk(d, "b"); g != `C:\B\All` {
		t.Fatalf("baseDir with whole-account pair = %q", g)
	}
	// "/" is the whole account too, as baseDirOf and healedBaseDir read it.
	_ = d.WithAccount("b").SavePairs([]config.SyncPair{
		{LocalDir: `C:\B\Docs`, RemoteRoot: "/Docs"},
		{LocalDir: `C:\B\Root`, RemoteRoot: "/"},
	})
	if g := baseDirFromDisk(d, "b"); g != `C:\B\Root` {
		t.Fatalf(`baseDir with a "/" whole-account pair = %q`, g)
	}
}

// A write aimed at an account with no running engine must refuse before it
// touches any engine. A's engine is a zero value, so reaching it would panic.
func TestWritesOnNotRunningAccountRefuse(t *testing.T) {
	a := &App{eng: &agent.Engine{Account: account.Account{ID: "a"}}}
	want := errAccountNotRunning.Error()
	for name, got := range map[string]func() string{
		"AddSyncPair":      func() string { return a.AddSyncPair("b", `C:\x`, "/x") },
		"DeselectFolder":   func() string { return a.DeselectFolder("b", `C:\x`, "y", false) },
		"MoveSyncFolder":   func() string { return a.MoveSyncFolder("b", `C:\x`, `C:\y`) },
		"SaveLocalAddress": func() string { return a.SaveLocalAddress("b", "", "") },
		"SetOfflinePin":    func() string { return a.SetOfflinePin("b", "x", true) },
		"resumeFrozen":     func() string { return a.resumeFrozen("b", `C:\x`) },
	} {
		if g := got(); g != want {
			t.Errorf("%s(b) = %q; want %q", name, g, want)
		}
	}
	a.RemoveSyncFolder("b", "/x", false)
	a.RemoveExclude("b", `C:\x`, "y")
	a.SetBaseDir("b", `C:\x`)
}

// Reads for a configured account with no engine come from its saved settings
// on disk, never from the shown account's engine (a zero value here, which
// would panic if touched). An id that isn't a configured account reads nothing.
func TestReadsOnNotRunningAccount(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	d, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	seedAccounts(t, d,
		account.Account{ID: "a", ServerURL: "https://one.example.com", LoginName: "adam"},
		account.Account{ID: "b", ServerURL: "https://two.example.com", LoginName: "bob"},
	)
	_ = d.WithAccount("b").SavePairs([]config.SyncPair{{LocalDir: `C:\B\Docs`, RemoteRoot: "/Docs"}})
	_ = d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) { s.BaseDir = `C:\B` })

	a := &App{eng: &agent.Engine{Account: account.Account{ID: "a"}}}
	if got := a.GetPairs("b"); len(got) != 1 || got[0].LocalDir != `C:\B\Docs` {
		t.Errorf("GetPairs(b) = %v", got)
	}
	if got := a.SyncedRemotes("b"); len(got) != 1 || got[0] != "Docs" {
		t.Errorf("SyncedRemotes(b) = %v", got)
	}
	if got := a.GetBaseDir("b"); got != `C:\B` {
		t.Errorf("GetBaseDir(b) = %q", got)
	}
	if got := a.GetPairs("zz"); got != nil {
		t.Errorf("GetPairs(zz) = %v; want nil", got)
	}
	if got := a.GetBaseDir("zz"); got != "" {
		t.Errorf("GetBaseDir(zz) = %q; want empty", got)
	}
	if got := a.BrowseRemote("b", "/"); got != nil {
		t.Errorf("BrowseRemote(b) = %v; want nil", got)
	}
	if got := a.BrowseOffline("b", ""); got != nil {
		t.Errorf("BrowseOffline(b) = %v; want nil", got)
	}
	if got := a.TestLocalAddress("b", "nc.lan", ""); got.Result != "error" || got.Message != errAccountNotRunning.Error() {
		t.Errorf("TestLocalAddress(b) = %+v", got)
	}
}

func TestParseGuardResume(t *testing.T) {
	for _, c := range []struct{ in, acct, dir string }{
		{`C:\Users\x\Nimbo`, "", `C:\Users\x\Nimbo`},
		{"b\n" + `C:\B\Docs`, "b", `C:\B\Docs`},
		{"\n" + `C:\A`, "", `C:\A`},
	} {
		if acct, dir := parseGuardResume(c.in); acct != c.acct || dir != c.dir {
			t.Errorf("parseGuardResume(%q) = %q, %q; want %q, %q", c.in, acct, dir, c.acct, c.dir)
		}
	}
}

// healedBaseDir picks the whole-account pair's folder when the stored baseDir
// has drifted from it, and leaves everything else alone.
func TestHealedBaseDir(t *testing.T) {
	whole := []config.SyncPair{
		{LocalDir: `C:\B\Docs`, RemoteRoot: "/Docs"},
		{LocalDir: `D:\B`, RemoteRoot: "/"},
	}
	if dir, ok := healedBaseDir(whole, `C:\B`); !ok || dir != `D:\B` {
		t.Errorf("drifted: got %q, %v; want D:\\B, true", dir, ok)
	}
	if dir, ok := healedBaseDir(whole, `D:\B`); ok || dir != "" {
		t.Errorf("in step: got %q, %v; want no change", dir, ok)
	}
	if dir, ok := healedBaseDir(whole[:1], `C:\B`); ok || dir != "" {
		t.Errorf("no whole-account pair: got %q, %v; want no change", dir, ok)
	}
	if dir, ok := healedBaseDir(nil, ""); ok || dir != "" {
		t.Errorf("no pairs: got %q, %v; want no change", dir, ok)
	}
}

func TestAccountEntryFromStoreWithoutEngine(t *testing.T) {
	ac := account.Account{ID: "b", LoginName: "bob", ServerURL: "https://x",
		Local: &account.LocalRoute{Address: "192.168.0.5", Pin: "ab"}}
	e := accountEntry(ac, []account.Account{ac}, "a", "Sign in again", nil)
	if e.Running || e.Active || e.Syncing {
		t.Fatalf("running/active/syncing = %v/%v/%v; want all false", e.Running, e.Active, e.Syncing)
	}
	if e.Status != "Sign in again" {
		t.Fatalf("Status = %q", e.Status)
	}
	if e.LocalAddress != "192.168.0.5" || !e.LocalPinned {
		t.Fatalf("local = %q pinned %v", e.LocalAddress, e.LocalPinned)
	}
	if e.Route != "" || e.RouteReason != "" {
		t.Fatalf("route = %q / %q; want empty", e.Route, e.RouteReason)
	}
}

func TestForgetAccountFilesKeepsOrClearsData(t *testing.T) {
	for _, clearData := range []bool{false, true} {
		d := config.Dirs{Config: t.TempDir(), Data: t.TempDir()}
		err := account.Update(d.AccountsFile(), func(s *account.Store) error {
			s.Upsert(account.Account{ID: "a", ServerURL: "https://a.example", LoginName: "a"})
			s.Upsert(account.Account{ID: "b", ServerURL: "https://b.example", LoginName: "b"})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		da, db := d.WithAccount("a"), d.WithAccount("b")
		for _, p := range []string{da.PairsFile(), db.PairsFile(), db.AccountStateFile()} {
			if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var deleted []string
		fakeDel := func(id string) error { deleted = append(deleted, id); return nil }
		if err := forgetAccountFiles(d, "b", "a", clearData, fakeDel, (&App{}).clearSyncData); err != nil {
			t.Fatal(err)
		}
		st, err := account.LoadStore(d.AccountsFile())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := st.Find("b"); ok {
			t.Fatalf("clearData=%v: b still in the store", clearData)
		}
		if _, ok := st.Find("a"); !ok {
			t.Fatalf("clearData=%v: a was removed", clearData)
		}
		if len(deleted) != 1 || deleted[0] != "b" {
			t.Fatalf("clearData=%v: deleted secrets %v, want [b]", clearData, deleted)
		}
		exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
		if !exists(da.PairsFile()) {
			t.Fatalf("clearData=%v: a's pairs file was removed", clearData)
		}
		if got := exists(db.PairsFile()); got == clearData {
			t.Fatalf("clearData=%v: b's pairs file exists=%v", clearData, got)
		}
		if got := exists(db.AccountStateFile()); got == clearData {
			t.Fatalf("clearData=%v: b's account state exists=%v", clearData, got)
		}
	}
}

// Which account a sign-out acts on: "" and the shown account take the full
// teardown; any other configured account is signed out on its own, even the
// store default while another account's engine is the shown one.
func TestSignOutRoute(t *testing.T) {
	st := &account.Store{DefaultID: "a", Accounts: []account.Account{{ID: "a"}, {ID: "b"}, {ID: "c"}}}
	for _, c := range []struct {
		shownID, acct string
		target        string
		shown         bool
		errMsg        string
	}{
		{"a", "", "a", true, ""},
		{"a", "a", "a", true, ""},
		{"a", "b", "b", false, ""},
		{"a", "zz", "", false, "no such account"},
		{"b", "b", "b", true, ""},  // shown but not (yet) the default: still the shown path
		{"b", "", "b", true, ""},   // "" is the shown engine's account
		{"b", "a", "a", false, ""}, // the default, but another engine is shown: leave that one alone
		{"", "", "a", true, ""},    // nothing running: the default goes
		{"", "a", "a", true, ""},
		{"", "b", "b", false, ""},
	} {
		target, shown, errMsg := signOutRoute(st, c.shownID, c.acct)
		if target != c.target || shown != c.shown || errMsg != c.errMsg {
			t.Errorf("signOutRoute(shown %q, acct %q) = %q, %v, %q; want %q, %v, %q",
				c.shownID, c.acct, target, shown, errMsg, c.target, c.shown, c.errMsg)
		}
	}
	if target, shown, errMsg := signOutRoute(&account.Store{}, "", ""); target != "" || !shown || errMsg != "" {
		t.Errorf("empty store: %q, %v, %q; want the plain teardown", target, shown, errMsg)
	}
}

// RemoveAccount is for an account that isn't the shown one: no id, an unknown
// id, the default and the shown account are all refused.
func TestRemoveAccountRefusal(t *testing.T) {
	st := &account.Store{DefaultID: "a", Accounts: []account.Account{{ID: "a"}, {ID: "b"}, {ID: "c"}}}
	active := "that account is active — use Sign out instead"
	for _, c := range []struct{ shownID, id, want string }{
		{"a", "", "no such account"},
		{"a", "zz", "no such account"},
		{"a", "a", active},
		{"b", "b", active},
		{"b", "a", active},
		{"a", "c", ""},
	} {
		if got := removeAccountRefusal(st, c.shownID, c.id); got != c.want {
			t.Errorf("removeAccountRefusal(shown %q, %q) = %q; want %q", c.shownID, c.id, got, c.want)
		}
	}
}

// signOutOther must never act on the shown engine's account: it would clear
// state from under a running engine. A refusal leaves the store untouched.
func TestSignOutOtherRefusesShownAccount(t *testing.T) {
	d := config.Dirs{Config: t.TempDir(), Data: t.TempDir()}
	if err := account.Update(d.AccountsFile(), func(s *account.Store) error {
		s.Upsert(account.Account{ID: "a", ServerURL: "https://a.example", LoginName: "a"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a := &App{eng: &agent.Engine{Account: account.Account{ID: "a"}}}
	if got := a.signOutOther(d, "a", true); got == "" {
		t.Fatal("signOutOther on the shown account succeeded; want a refusal")
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Find("a"); !ok {
		t.Fatal("the shown account was removed from the store")
	}
}

// Signing out the store default while another account is shown makes the shown
// one the default, so the next launch opens on it and not on whichever account
// is first in the file.
func TestForgetDefaultAccountKeepsShownOne(t *testing.T) {
	for _, c := range []struct{ name, def, forget, shown, want string }{
		{"default goes, another is shown", "b", "b", "c", "c"},
		{"a background account goes", "c", "b", "c", "c"},
		{"nothing shown: first account, as before", "b", "b", "", "a"},
		{"shown account no longer configured", "b", "b", "gone", "a"},
	} {
		d := config.Dirs{Config: t.TempDir(), Data: t.TempDir()}
		if err := account.Update(d.AccountsFile(), func(s *account.Store) error {
			for _, id := range []string{"a", "b", "c"} {
				s.Upsert(account.Account{ID: id, ServerURL: "https://" + id + ".example", LoginName: id})
			}
			return s.SetDefault(c.def)
		}); err != nil {
			t.Fatal(err)
		}
		noSecret := func(string) error { return nil }
		if err := forgetAccountFiles(d, c.forget, c.shown, false, noSecret, (&App{}).clearSyncData); err != nil {
			t.Fatal(err)
		}
		st, err := account.LoadStore(d.AccountsFile())
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := st.Default(); got.ID != c.want {
			t.Errorf("%s: default is %q, want %q", c.name, got.ID, c.want)
		}
	}
}

// The shown sign-out stops the target as a background account too, before its
// data goes: a switch can finish between choosing the route and stopping the
// engine. The flow needs a live app, so this checks the order in the source.
func TestSignOutStopsTargetBeforeClearing(t *testing.T) {
	src, err := os.ReadFile("service.go")
	if err != nil {
		t.Fatal(err)
	}
	_, fn, ok := strings.Cut(string(src), "func (a *App) SignOut(acct string, clearData bool) string {")
	if !ok {
		t.Fatal("SignOut not found")
	}
	fn, _, _ = strings.Cut(fn, "\n}")
	engine, second, clear := strings.Index(fn, "a.stopEngine()"), strings.Index(fn, "a.stopSecondary(target)"), strings.Index(fn, "a.clearSyncData(")
	if engine < 0 || second < engine || clear < second {
		t.Errorf("order is stopEngine %d, stopSecondary %d, clearSyncData %d; want them rising", engine, second, clear)
	}
}

// An account that signed out while its engine was being built must be stopped
// again, but a file that can't be read isn't a sign-out.
func TestAccountConfigured(t *testing.T) {
	d := config.Dirs{Config: t.TempDir(), Data: t.TempDir()}
	if err := account.Update(d.AccountsFile(), func(s *account.Store) error {
		s.Upsert(account.Account{ID: "a", ServerURL: "https://a.example", LoginName: "a"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !accountConfigured(d, "a") || accountConfigured(d, "b") {
		t.Errorf("a = %v, b = %v; want true, false", accountConfigured(d, "a"), accountConfigured(d, "b"))
	}
	if err := os.WriteFile(d.AccountsFile(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !accountConfigured(d, "a") {
		t.Error("an unreadable accounts file counted as signed out")
	}
}
