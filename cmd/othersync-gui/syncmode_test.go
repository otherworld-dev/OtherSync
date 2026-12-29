package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/vfs"
)

// modeRig is an app with two accounts, "a" shown and "b" in the background,
// whose engines and roots are stand-ins: every outside step of a switch is
// recorded as "<step> <account>" instead of done.
type modeRig struct {
	*App
	d         config.Dirs
	home      string
	calls     []string
	steps     modeSteps
	noMount   bool
	changed   bool
	heldBusy  map[string]string // step -> why the account's folder was held while it ran
	clearErr  error
	otherApp  string // the sync app that has every folder
	stopHangs bool
	rooted    map[string]bool             // the roots Windows has registered
	convert   func(context.Context) error // turning what is left in one back
}

func newModeRig(t *testing.T) *modeRig {
	t.Helper()
	for _, k := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(k, t.TempDir())
	}
	d, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	seedAccounts(t, d,
		account.Account{ID: "a", ServerURL: "https://one.example.com", LoginName: "amy"},
		account.Account{ID: "b", ServerURL: "https://two.example.com", LoginName: "bob"},
	)
	r := &modeRig{App: &App{ctx: context.Background()}, d: d, home: t.TempDir(), heldBusy: map[string]string{},
		rooted: map[string]bool{}, convert: func(context.Context) error { return nil }}
	_ = d.UpdateSettings(func(s *config.Settings) { s.MuteNotifications = true }) // no toasts from tests
	r.eng = &agent.Engine{Account: account.Account{ID: "a", LoginName: "amy"}}
	r.addSecondary("b", &secondaryEngine{eng: &agent.Engine{Account: account.Account{ID: "b", LoginName: "bob"}}, cancel: func() {}})
	note := func(step, id string) {
		r.calls = append(r.calls, step+" "+id)
		r.heldBusy[step] = r.heldAccount(id)
	}
	r.steps = modeSteps{
		supported: func() bool { return true },
		otherApp:  func(string) string { return r.otherApp },
		stopFolders: func(e *agent.Engine) bool {
			note("stopFolders", e.Account.ID)
			return !r.stopHangs
		},
		resetBaselines: func(e *agent.Engine, dir string) error { note("reset", e.Account.ID); return nil },
		disconnect: func(id string) {
			note("disconnect", id)
			if dir, m := r.mountOf(id); m != nil {
				r.dropMount(dir)
			}
		},
		unmount: func(id string) {
			note("unmount", id)
			if dir, m := r.mountOf(id); m != nil {
				r.dropMount(dir)
			}
		},
		registered: func(root string) bool { return r.rooted[root] },
		unregister: func(root string) { delete(r.rooted, root) },
		convertBack: func(ctx context.Context, id, root string, progress func(done, total int)) error {
			return r.convert(ctx)
		},
		stopEngine: func(id string, shown bool) {
			note("stop", id)
			if shown {
				r.stopShown()
			} else {
				r.dropSecondary(id)
			}
		},
		startEngine: func(id string, shown bool, prev *agent.Engine) {
			note("start", id)
			if shown {
				r.eng = &agent.Engine{Account: prev.Account}
			} else {
				r.addSecondary(id, &secondaryEngine{eng: &agent.Engine{Account: prev.Account}, cancel: func() {}})
			}
			s, _ := d.WithAccount(id).LoadAccountState()
			if mode, err := r.modeOf(id); err == nil && mode == config.ModeOnDemand && !r.noMount {
				r.addMount(s.OnDemandRoot, &odMount{accountID: id})
			}
		},
		mount: func(e *agent.Engine) {
			note("mount", e.Account.ID)
			s, _ := d.WithAccount(e.Account.ID).LoadAccountState()
			r.addMount(s.OnDemandRoot, &odMount{accountID: e.Account.ID})
			r.refuseMount(e.Account.ID, "")
		},
		clearDir: func(dir string) error { note("clear", filepath.Base(dir)); return r.clearErr },
		settled: func(id, mode string, before map[string]string, rootChanged bool) {
			note("settled", id)
			r.changed = rootChanged
		},
	}
	r.steps.hasSecret = func(string) bool { return true }
	r.steps.start = func() { // the default account shown, the others behind it
		r.calls = append(r.calls, "start all")
		_, st, _ := accountsAndDirs()
		def, _ := st.Default()
		r.eng = &agent.Engine{Account: def}
		for _, ac := range st.Accounts {
			if ac.ID != def.ID && !r.isAuthLost(ac.ID) {
				r.addSecondary(ac.ID, &secondaryEngine{eng: &agent.Engine{Account: ac}, cancel: func() {}})
			}
		}
	}
	r.testSteps = &r.steps
	return r
}

// oneEngineEach checks what every restart must leave behind: shown runs as the
// shown account, and behind it only the accounts in back.
func (r *modeRig) oneEngineEach(t *testing.T, shown string, back ...string) {
	t.Helper()
	if r.eng == nil || r.eng.Account.ID != shown {
		t.Fatalf("%q isn't the shown account", shown)
	}
	got := []string{}
	for id := range r.secs() {
		got = append(got, id)
	}
	slices.Sort(got)
	if !slices.Equal(got, back) {
		t.Fatalf("running behind it: %v, want %v", got, back)
	}
}

// use sets an account up: its mode, its folder and its whole-account pair or,
// with virtual files, its mounted root.
func (r *modeRig) use(t *testing.T, id, mode, dir string) {
	t.Helper()
	ad := r.d.WithAccount(id)
	if err := ad.UpdateAccountState(func(s *config.AccountState) {
		s.SyncMode, s.BaseDir = mode, dir
		if mode == config.ModeOnDemand {
			s.OnDemandRoot = dir
		}
	}); err != nil {
		t.Fatal(err)
	}
	if mode == config.ModeOnDemand {
		r.addMount(dir, &odMount{accountID: id})
		return
	}
	if err := ad.SavePairs([]config.SyncPair{{LocalDir: dir}}); err != nil {
		t.Fatal(err)
	}
}

// folderState is everything saved about an account's folders.
func (r *modeRig) folderState(t *testing.T, id string) (config.AccountState, []config.SyncPair) {
	t.Helper()
	s, err := r.d.WithAccount(id).LoadAccountState()
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := r.d.WithAccount(id).LoadPairs()
	if err != nil {
		t.Fatal(err)
	}
	return s, pairs
}

func TestPlanStart(t *testing.T) {
	for _, c := range []struct {
		name      string
		mode      string
		err       error
		supported bool
		want      startPlan
	}{
		{"live", "live", nil, true, startLive},
		{"live without virtual files support", "live", nil, false, startLive},
		{"virtual", "ondemand", nil, true, startVirtual},
		{"virtual, unsupported: never falls back to downloading it all", "ondemand", nil, false, startNothing},
		{"unreadable: neither", "", errors.New("locked"), true, startNothing},
		{"unknown value", "backup", nil, true, startNothing},
	} {
		if got := planStart(c.mode, c.err, c.supported); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestModeOfIsPerAccountAndPolicyWins(t *testing.T) {
	r := newModeRig(t)
	if m, err := r.modeOf("a"); err != nil || m != "live" {
		t.Fatalf("nothing set: %q, %v", m, err)
	}
	_ = r.d.UpdateSettings(func(s *config.Settings) { s.SyncMode = "ondemand" })
	_ = r.d.WithAccount("b").SetAccountSyncMode("live")
	if m, _ := r.modeOf("a"); m != "ondemand" {
		t.Fatalf("a has no mode of its own, so the app-wide one: %q", m)
	}
	if m, _ := r.modeOf("b"); m != "live" {
		t.Fatalf("b has its own: %q", m)
	}
	if r.GetSyncMode() != "ondemand" {
		t.Fatal("GetSyncMode isn't the shown account's")
	}
	if err := os.WriteFile(r.d.WithAccount("b").AccountStateFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := r.modeOf("b"); err == nil {
		t.Fatalf("an unreadable mode was guessed as %q", m)
	}
	withPolicyMode(r.App, "live")
	for _, id := range []string{"a", "b"} {
		if m, err := r.modeOf(id); err != nil || m != "live" {
			t.Fatalf("policy, %s: %q, %v", id, m, err)
		}
	}
	if msg := r.SetSyncMode("acct:a\nlive"); msg != msgModeManaged {
		t.Fatalf("a switch under a policy: %q", msg)
	}
}

func TestParseAcctCommand(t *testing.T) {
	for _, c := range []struct{ in, acct, cmd string }{
		{"live", "", "live"},
		{"acct:bob@two.example.com\nondemand-scan", "bob@two.example.com", "ondemand-scan"},
		{"acct:bob", "", ""}, // malformed: not a command for the shown account
		{"acct:\nlive", "", ""},
	} {
		if acct, cmd := parseAcctCommand(c.in); acct != c.acct || cmd != c.cmd {
			t.Errorf("%q: got %q, %q", c.in, acct, cmd)
		}
	}
}

func TestUnknownCommandsAreRefused(t *testing.T) {
	r := newModeRig(t)
	for _, cmd := range []string{"", "backup", "acct:zz\nlive", "acct:b"} {
		if msg := r.SetSyncMode(cmd); msg == "" {
			t.Errorf("%q was accepted", cmd)
		}
	}
	if s, _ := r.d.LoadSettings(); s.SyncMode != "" || len(r.calls) != 0 {
		t.Fatalf("something changed: %q %v", s.SyncMode, r.calls)
	}
}

// The point of the whole thing (and of GitHub #11): a switch works on its own
// account and leaves the other's mount, engine and settings exactly alone.
func TestSwitchTouchesOnlyItsAccount(t *testing.T) {
	for _, c := range []struct {
		name, id, from, to, otherMode string
		want                          []string
	}{
		{"background to virtual, shown virtual", "b", "live", "ondemand", "ondemand", []string{"stopFolders b", "disconnect b", "stop b", "start b", "settled b"}},
		{"background to live, shown virtual", "b", "ondemand", "live", "ondemand", []string{"stopFolders b", "disconnect b", "stop b", "start b", "settled b"}},
		{"shown to live, background virtual", "a", "ondemand", "live", "ondemand", []string{"stopFolders a", "disconnect a", "stop a", "start a", "settled a"}},
		{"shown to virtual, background live", "a", "live", "ondemand", "live", []string{"stopFolders a", "disconnect a", "stop a", "start a", "settled a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newModeRig(t)
			other := map[string]string{"a": "b", "b": "a"}[c.id]
			mine, theirs := filepath.Join(r.home, "mine"), filepath.Join(r.home, "theirs")
			r.use(t, c.id, c.from, mine)
			r.use(t, other, c.otherMode, theirs)
			otherEng, _ := r.acctEngine(other)
			otherState, otherPairs := r.folderState(t, other)
			_, otherMount := r.mountOf(other)

			if msg := r.SetSyncMode("acct:" + c.id + "\n" + c.to); msg != "" {
				t.Fatal(msg)
			}

			if !slices.Equal(r.calls, c.want) {
				t.Errorf("steps %v, want %v", r.calls, c.want)
			}
			if m, _ := r.modeOf(c.id); m != c.to {
				t.Errorf("mode is %q", m)
			}
			if got := r.accountMounted(c.id); got != (c.to == "ondemand") {
				t.Errorf("mounted = %v in %s", got, c.to)
			}
			// Going live the root is only given up later, and offers it then.
			if r.changed != (c.to == "ondemand") {
				t.Errorf("Explorer's restart offered: %v", r.changed)
			}
			if c.to == "live" && r.holdFolder(c.id, mine) == "" {
				t.Error("the folder may sync while its root is still there")
			}
			if e, _ := r.acctEngine(other); e != otherEng {
				t.Error("the other account's engine was restarted")
			}
			if _, m := r.mountOf(other); m != otherMount {
				t.Error("the other account's mount changed")
			}
			if s, p := r.folderState(t, other); !reflect.DeepEqual(s, otherState) || !reflect.DeepEqual(p, otherPairs) {
				t.Errorf("the other account's setup changed: %+v %v", s, p)
			}
			// Held for as long as anything about the folder is changing, free
			// again by the time it restarts.
			for _, step := range []string{"stopFolders", "disconnect", "unmount", "stop"} {
				if why, ran := r.heldBusy[step]; ran && why == "" {
					t.Errorf("the account's folders were free to sync during %q", step)
				}
			}
			if r.heldBusy["start"] != "" || r.heldAccount(c.id) != "" {
				t.Error("the account's folders are still held")
			}
			if r.jobOf(c.id) != nil {
				t.Error("the switch still counts as running")
			}
		})
	}
}

// Leaving virtual files: every folder that comes back is marked, so the first
// live pass restores what is missing rather than deleting it on the server.
func TestSwitchToLiveMarksEveryFolder(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "root")
	docs := filepath.Join(root, "Docs")
	r.use(t, "b", "ondemand", root)
	_ = r.d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) {
		s.RememberedPairs = []config.SyncPair{{LocalDir: docs, RemoteRoot: "Docs"}}
	})
	if msg := r.SetSyncMode("acct:b\nlive"); msg != "" {
		t.Fatal(msg)
	}
	for _, dir := range []string{root, docs} {
		if !r.d.IsPostRevert(dir) {
			t.Errorf("%s isn't marked", dir)
		}
	}
}

// Everything that refuses a switch does it with nothing changed.
func TestSwitchRefusalsChangeNothing(t *testing.T) {
	type tc struct {
		name, cmd string
		prep      func(t *testing.T, r *modeRig)
	}
	for _, c := range []tc{
		{"a live folder of the other account is inside", "acct:a\nondemand", func(t *testing.T, r *modeRig) {
			r.use(t, "a", "live", r.home)
			r.use(t, "b", "live", filepath.Join(r.home, "b"))
		}},
		{"it is inside the other account's virtual root", "acct:b\nondemand", func(t *testing.T, r *modeRig) {
			r.use(t, "a", "ondemand", r.home)
			r.use(t, "b", "live", filepath.Join(r.home, "b"))
		}},
		{"a put-away folder would come back into the other's root", "acct:b\nlive", func(t *testing.T, r *modeRig) {
			r.use(t, "a", "ondemand", filepath.Join(r.home, "a"))
			r.use(t, "b", "ondemand", filepath.Join(r.home, "b"))
			_ = r.d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) {
				s.RememberedPairs = []config.SyncPair{{LocalDir: filepath.Join(r.home, "a", "x"), RemoteRoot: "x"}}
			})
		}},
		{"its settings can't be read", "acct:b\nondemand", func(t *testing.T, r *modeRig) {
			if err := os.WriteFile(r.d.WithAccount("b").PairsFile(), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"not supported here", "acct:b\nondemand", func(t *testing.T, r *modeRig) {
			r.use(t, "b", "live", filepath.Join(r.home, "b"))
			r.steps.supported = func() bool { return false }
		}},
		{"a sync won't end", "acct:b\nondemand", func(t *testing.T, r *modeRig) {
			r.use(t, "b", "live", filepath.Join(r.home, "b"))
			r.stopHangs = true
		}},
		{"start fresh over a folder the other account claims", "acct:b\nondemand-fresh", func(t *testing.T, r *modeRig) {
			r.use(t, "b", "live", filepath.Join(r.home, "b"))
			_ = r.d.WithAccount("a").UpdateAccountState(func(s *config.AccountState) {
				s.RememberedPairs = []config.SyncPair{{LocalDir: filepath.Join(r.home, "b", "x"), RemoteRoot: "x"}}
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newModeRig(t)
			c.prep(t, r)
			type setup struct{ state, pairs string }
			read := func(id string) setup { // as on disk: one case is unreadable on purpose
				ad := r.d.WithAccount(id)
				s, _ := os.ReadFile(ad.AccountStateFile())
				p, _ := os.ReadFile(ad.PairsFile())
				return setup{string(s), string(p)}
			}
			before := map[string]setup{"a": read("a"), "b": read("b")}
			if before["a"] == before["b"] {
				t.Fatal("the accounts are set up alike, so this would prove little")
			}
			if msg := r.SetSyncMode(c.cmd); msg == "" {
				t.Fatal("it went ahead")
			}
			for _, call := range r.calls {
				if !strings.HasPrefix(call, "stopFolders") {
					t.Errorf("it did %q", call)
				}
			}
			for id, was := range before {
				if now := read(id); now != was {
					t.Errorf("%s was changed: %+v, was %+v", id, now, was)
				}
			}
			if r.heldAccount("a")+r.heldAccount("b") != "" || r.switchUnderWay("") != "" {
				t.Error("the account is left held or busy")
			}
		})
	}
}

// Side by side is fine as long as the folders are apart, whatever the modes,
// and a "choose"-mode parent folder that syncs nothing itself is no clash.
func TestSwitchClashGoesByEachAccountsOwnMode(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "live", filepath.Join(r.home, "nc", "docs"))
	_ = r.d.WithAccount("a").UpdateAccountState(func(s *config.AccountState) { s.BaseDir = filepath.Join(r.home, "nc") })
	r.use(t, "b", "live", filepath.Join(r.home, "nc", "bob"))
	if msg := r.SetSyncMode("acct:b\nondemand"); msg != "" {
		t.Fatal(msg)
	}
	// Now that a's folder is live and b's is a root, neither may enter the other's.
	if r.syncClashFor("a", filepath.Join(r.home, "nc", "bob", "sub")) == "" {
		t.Error("a live folder inside another account's root was allowed")
	}
	if r.syncClashFor("b", filepath.Join(r.home, "nc", "docs", "sub")) == "" {
		t.Error("a root inside another account's live folder was allowed")
	}
}

func TestActiveAccountFoldersCountsBothWhenTheModeIsUnknown(t *testing.T) {
	r := newModeRig(t)
	live, root := filepath.Join(r.home, "live"), filepath.Join(r.home, "root")
	_ = r.d.WithAccount("b").SavePairs([]config.SyncPair{{LocalDir: live, RemoteRoot: "x"}})
	_ = r.d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) { s.OnDemandRoot = root })
	_, st, _ := accountsAndDirs()
	got := activeAccountFolders(r.d, st, "a", func(string) (string, error) { return "", errors.New("locked") })
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

// A folder another sync app is connected to is refused before anything changes:
// going ahead left the account on virtual files with nothing mounted, and could
// take the folder's registration from the other app.
func TestSwitchRefusesAnotherAppsFolder(t *testing.T) {
	for _, cmd := range []string{"ondemand", "ondemand-fresh"} {
		r := newModeRig(t)
		dir := filepath.Join(r.home, "bob")
		r.use(t, "b", "live", dir)
		r.otherApp = "Some Drive"
		if msg := r.SetSyncMode("acct:b\n" + cmd); !strings.Contains(msg, "Some Drive") {
			t.Fatalf("%s: message %q", cmd, msg)
		}
		if len(r.calls) != 0 {
			t.Errorf("%s: steps taken all the same: %v", cmd, r.calls)
		}
		if s, pairs := r.folderState(t, "b"); s.SyncMode != "live" || len(pairs) != 1 {
			t.Errorf("%s: account changed: %+v %v", cmd, s, pairs)
		}
		// Leaving virtual files needs nothing from the folder's owner.
		r.otherApp = ""
		if msg := r.SetSyncMode("acct:b\nondemand"); msg != "" {
			t.Fatal(msg)
		}
		r.otherApp = "Some Drive"
		if msg := r.SetSyncMode("acct:b\nlive"); msg != "" {
			t.Errorf("going live refused: %s", msg)
		}
	}
}

// Start fresh to virtual files: baselines go while the engine is up, the engine
// stops before anything is deleted, and only then is the setup forgotten.
func TestStartFreshOrder(t *testing.T) {
	r := newModeRig(t)
	dir := filepath.Join(r.home, "bob")
	r.use(t, "b", "live", dir)
	if msg := r.SetSyncMode("acct:b\nondemand-fresh"); msg != "" {
		t.Fatal(msg)
	}
	want := []string{"stopFolders b", "reset b", "disconnect b", "stop b", "clear bob", "start b", "settled b"}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("steps %v, want %v", r.calls, want)
	}
	s, pairs := r.folderState(t, "b")
	if len(pairs)+len(s.RememberedPairs) != 0 || s.OnDemandRoot != dir || s.SyncMode != "ondemand" {
		t.Fatalf("%+v %v", s, pairs)
	}

	r.calls = nil
	_ = r.d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) {
		s.RememberedPairs = []config.SyncPair{{LocalDir: dir}}
	})
	if msg := r.SetSyncMode("acct:b\nlive-fresh"); msg != "" {
		t.Fatal(msg)
	}
	want = []string{"stopFolders b", "reset b", "unmount b", "stop b", "clear bob", "start b", "settled b"}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("steps %v, want %v", r.calls, want)
	}
	if s, _ := r.folderState(t, "b"); len(s.RememberedPairs) != 0 {
		t.Fatal("the old folder setup would come back")
	}
}

// A folder that can't be emptied leaves the account live with its setup, syncing
// again: its baselines are gone, so what was removed downloads again.
func TestStartFreshDeleteFailureKeepsTheOldMode(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	r.clearErr = errors.New("in use")
	if msg := r.SetSyncMode("acct:b\nondemand-fresh"); !strings.Contains(msg, "in use") {
		t.Fatalf("got %q", msg)
	}
	s, pairs := r.folderState(t, "b")
	if s.SyncMode != "live" || len(pairs) != 1 || r.accountMounted("b") {
		t.Fatalf("%+v %v", s, pairs)
	}
	if e, err := r.acctEngine("b"); err != nil || e == nil {
		t.Fatal("the account isn't running")
	}
}

// Going live the setup is forgotten either way: nothing may sync a folder that
// was left half deleted.
func TestStartFreshLiveDeleteFailureSyncsNothing(t *testing.T) {
	r := newModeRig(t)
	dir := filepath.Join(r.home, "bob")
	r.use(t, "b", "ondemand", dir)
	_ = r.d.WithAccount("b").UpdateAccountState(func(s *config.AccountState) {
		s.RememberedPairs = []config.SyncPair{{LocalDir: dir}}
	})
	r.clearErr = errors.New("in use")
	if msg := r.SetSyncMode("acct:b\nlive-fresh"); !strings.Contains(msg, "in use") {
		t.Fatalf("got %q", msg)
	}
	if s, pairs := r.folderState(t, "b"); s.SyncMode != "live" || len(pairs)+len(s.RememberedPairs) != 0 {
		t.Fatalf("%+v %v", s, pairs)
	}
}

func TestFailedMountIsReported(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	r.noMount = true
	if msg := r.SetSyncMode("acct:b\nondemand"); !strings.Contains(msg, "Couldn't take over") {
		t.Fatalf("got %q", msg)
	}
	r.refuseMount("b", "because")
	r.refuseMount("a", "someone else's reason")
	if msg := r.SetSyncMode("acct:b\nondemand"); msg != "because" {
		t.Fatalf("got %q", msg)
	}
}

// The gate is what keeps live watchers off a virtual-files account, however and
// whenever something tries to start one.
func TestHoldFolder(t *testing.T) {
	r := newModeRig(t)
	dir := filepath.Join(r.home, "bob")
	r.use(t, "b", "live", dir)
	if why := r.holdFolder("b", dir); why != "" {
		t.Fatalf("an ordinary live folder is held: %q", why)
	}
	release := r.holdAccount("b")
	if r.holdFolder("b", dir) == "" || r.holdFolder("a", filepath.Join(r.home, "amy")) != "" {
		t.Error("the hold isn't on b alone")
	}
	release()
	release()

	_ = r.d.WithAccount("b").SetAccountSyncMode("ondemand")
	if r.holdFolder("b", dir) == "" {
		t.Error("virtual files, but free to sync live")
	}
	// Live by now (a switch cut short), but its root is still mounted.
	_ = r.d.WithAccount("b").SetAccountSyncMode("live")
	r.addMount(dir, &odMount{accountID: "b"})
	if r.holdFolder("b", dir) == "" {
		t.Error("mounted, but free to sync live")
	}
	r.dropMount(dir)
	if err := os.WriteFile(r.d.WithAccount("b").AccountStateFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r.holdFolder("b", dir) == "" {
		t.Error("mode unreadable, but free to sync live")
	}
}

// Mounting asks for the mode itself, so no route in can mount a live account.
func TestMountRefusesALiveAccount(t *testing.T) {
	r := newModeRig(t)
	_ = r.d.WithAccount("a").SetAccountSyncMode("ondemand")
	_ = r.d.WithAccount("b").SetAccountSyncMode("live")
	eng, _ := r.acctEngine("b")
	dir := filepath.Join(r.home, "bob")
	if err := r.mountOnDemandWith(eng, nil, nil, nil, dir, ""); err == nil {
		t.Fatal("mounted")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("it made the folder")
	}
}

// leaving sets an account up as live with a root it still has to give up.
func (r *modeRig) leaving(t *testing.T, id, own, root string) {
	t.Helper()
	if err := r.d.WithAccount(id).UpdateAccountState(func(s *config.AccountState) { s.SyncMode, s.OnDemandRoot = own, root }); err != nil {
		t.Fatal(err)
	}
	r.rooted[root] = true
}

// finish starts giving the root up, as every start of the account does, and
// waits for it.
func (r *modeRig) finish(id string) {
	r.engineMu.Lock()
	r.finishLeavingVirtual(id)
	j := r.jobOf(id)
	r.engineMu.Unlock()
	if j != nil {
		<-j.ended
	}
}

// The folders in a root wait until no virtual file is left in it and Windows
// has let go of it, in that order.
func TestRootIsGivenUpBeforeItsFoldersSync(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	docs, apart := filepath.Join(root, "Docs"), filepath.Join(r.home, "elsewhere")
	r.leaving(t, "b", "live", root)
	r.convert = func(context.Context) error {
		if !r.rooted[root] {
			t.Error("unregistered while it may still hold virtual files")
		}
		if !r.d.IsPostRevert(root) {
			t.Error("the folder isn't marked")
		}
		for _, dir := range []string{root, docs, r.home} {
			if r.holdFolder("b", dir) == "" {
				t.Errorf("%s may sync during the conversion", dir)
			}
		}
		if r.holdFolder("a", docs) == "" {
			t.Error("another account may sync inside it")
		}
		if why := r.holdFolder("b", apart); why != "" {
			t.Errorf("a folder outside it is held: %s", why)
		}
		if msg := r.SetSyncMode("acct:b\nondemand"); msg == "" {
			t.Error("a second change was let in")
		}
		return nil
	}
	r.finish("b")
	if s, _ := r.folderState(t, "b"); s.OnDemandRoot != "" || r.rooted[root] {
		t.Error("the root wasn't given up")
	}
	if why := r.holdFolder("b", docs); why != "" {
		t.Errorf("still held: %s", why)
	}
	if !slices.Contains(r.calls, "settled b") || !r.changed {
		t.Error("held folders aren't asked again, or Explorer isn't offered a restart")
	}
	calls := len(r.calls)
	if r.finish("b"); len(r.calls) != calls {
		t.Error("it was done twice")
	}
}

// A folder held at the start of its account is still handed to the engine: the
// reason can go before the engine is up, and then nobody else would start it.
type fakeLiveEngine struct {
	pairs []config.SyncPair
	held  func(string) string
}

func (e fakeLiveEngine) RestoreRememberedPairs() []config.SyncPair { return nil }
func (e fakeLiveEngine) Pairs() ([]config.SyncPair, error)         { return e.pairs, nil }
func (e fakeLiveEngine) HeldReason(dir string) string              { return e.held(dir) }

func TestAHeldFolderIsHandedToTheEngine(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	r.leaving(t, "b", "live", root)
	eng := fakeLiveEngine{[]config.SyncPair{{LocalDir: root}}, func(dir string) string { return r.holdFolder("b", dir) }}
	if eng.HeldReason(root) == "" {
		t.Fatal("it isn't held")
	}
	if got := r.prepareLivePairs(eng, account.Account{ID: "b"}); len(got) != 1 {
		t.Fatalf("handed over %v", got)
	}
}

// Signing out while a root is being given up waits until the job has let go of
// the folder: it may be about to register it again.
func TestStoppingTheFinishingJobWaitsForIt(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	r.leaving(t, "b", "live", root)
	connected := make(chan struct{})
	r.convert = func(ctx context.Context) error {
		close(connected)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // the file it is on
		r.rooted[root] = true
		return nil // it finished: giving the root up is next, and must not wait for the lock
	}
	r.engineMu.Lock() // as signing out does
	defer r.engineMu.Unlock()
	r.finishLeavingVirtual("b")
	<-connected
	start := time.Now()
	if !r.stopFinish("b") {
		t.Fatal("it didn't stop")
	}
	if took := time.Since(start); took < 50*time.Millisecond || took > 10*time.Second {
		t.Errorf("waited %v", took)
	}
	if r.jobOf("b") != nil {
		t.Error("it still runs")
	}
	if s, _ := r.folderState(t, "b"); s.OnDemandRoot != root {
		t.Error("it gave the root up after being stopped")
	}
	if !r.stopFinish("b") || !r.stopFinish("a") {
		t.Error("nothing to stop, but it says it couldn't")
	}
}

// Two accounts whose folders overlap hold each other back. Each says which
// folder has to go first, and it is the same one.
func TestOverlappingAccountsSayWhoGoesFirst(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	inside := filepath.Join(root, "amy")
	r.leaving(t, "b", "live", root)
	_ = r.d.WithAccount("a").SavePairs([]config.SyncPair{{LocalDir: inside, RemoteRoot: "x"}})
	r.finish("b")
	mine := r.holdFolder("b", root)
	if !strings.Contains(mine, "amy on one.example.com") || !strings.Contains(mine, inside) || !strings.Contains(mine, "first") {
		t.Errorf("b: %q", mine)
	}
	theirs := r.holdFolder("a", inside)
	if !strings.Contains(theirs, "bob on two.example.com") || !strings.Contains(theirs, "Remove this folder here first") {
		t.Errorf("a: %q", theirs)
	}
}

func TestLeftMessageNamesTheFirstTwo(t *testing.T) {
	for want, left := range map[string][]string{
		"changed: a.txt. ":                     {"a.txt"},
		"changed: a.txt and b/c.txt. ":         {"a.txt", "b/c.txt"},
		"changed: a.txt, b/c.txt and 2 more. ": {"a.txt", "b/c.txt", "d", "e"},
	} {
		if got := leftMessage(left); !strings.Contains(got, want) {
			t.Errorf("%q, want %q in it", got, want)
		}
	}
}

// While a root is being given up, nothing moves the account elsewhere: the
// record of it is what holds the folders.
func TestNoFolderChangeWhileARootIsGivenUp(t *testing.T) {
	r := newModeRig(t)
	root, other := filepath.Join(r.home, "bob"), filepath.Join(r.home, "other")
	r.use(t, "b", "live", root)
	r.leaving(t, "b", "live", root)
	asked := false
	r.convert = func(context.Context) error {
		asked = true
		before, pairs := r.folderState(t, "b")
		r.SetBaseDir("b", other)
		if msg := r.MoveSyncFolder("b", root, other); !strings.Contains(msg, "can't be moved yet") {
			t.Errorf("move: %q", msg)
		}
		if s, p := r.folderState(t, "b"); !reflect.DeepEqual(s, before) || !reflect.DeepEqual(p, pairs) {
			t.Errorf("changed to %+v %v", s, p)
		}
		if r.holdFolder("b", root) == "" {
			t.Error("the folder may sync during the conversion")
		}
		return errors.New("Stopped here.")
	}
	r.finish("b")
	if !asked || r.holdFolder("b", root) == "" {
		t.Error("the folder isn't held")
	}
	// The same when a policy made it live and nobody has agreed to convert.
	_ = r.d.WithAccount("b").SetAccountSyncMode("ondemand")
	withPolicyMode(r.App, "live")
	before, _ := r.folderState(t, "b")
	if r.SetBaseDir("b", other); r.holdFolder("b", root) == "" {
		t.Error("policy: the folder isn't held any more")
	}
	if s, _ := r.folderState(t, "b"); !reflect.DeepEqual(s, before) {
		t.Errorf("policy: changed to %+v", s)
	}
}

// Nor can virtual files start in another folder with that one left behind.
func TestVirtualFilesElsewhereWaitForTheOldRoot(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	r.use(t, "b", "live", filepath.Join(r.home, "other"))
	r.leaving(t, "b", "live", root)
	if msg := r.SetSyncMode("acct:b\nondemand"); msg == "" || len(r.calls) != 0 {
		t.Fatalf("%q, did %v", msg, r.calls)
	}
	if s, _ := r.folderState(t, "b"); s.OnDemandRoot != root || s.SyncMode != "live" {
		t.Fatalf("changed to %+v", s)
	}
}

// Whatever goes wrong, the folders stay held, the root stays recorded, and the
// page says why. The button tries again.
func TestRootNotGivenUpStaysHeld(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(r *modeRig, root string)
		mend func(r *modeRig, root string)
		want string
	}{
		{"files in use",
			func(r *modeRig, _ string) { r.convert = func(context.Context) error { return errors.New("In use.") } },
			func(r *modeRig, _ string) { r.convert = func(context.Context) error { return nil } }, "In use."},
		{"Windows won't let go",
			func(r *modeRig, _ string) { r.steps.unregister = func(string) {} },
			func(r *modeRig, root string) { r.steps.unregister = func(string) { delete(r.rooted, root) } }, "didn't let go"},
		{"another account syncs a folder in it",
			func(r *modeRig, root string) {
				_ = r.d.WithAccount("a").SavePairs([]config.SyncPair{{LocalDir: filepath.Join(root, "x"), RemoteRoot: "x"}})
			},
			func(r *modeRig, _ string) { _ = r.d.WithAccount("a").SavePairs(nil) }, "first (keep"},
		{"the other account's setup is unreadable",
			func(r *modeRig, _ string) { _ = os.WriteFile(r.d.WithAccount("a").PairsFile(), []byte("{"), 0o600) },
			func(r *modeRig, _ string) { _ = r.d.WithAccount("a").SavePairs(nil) }, "couldn't be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newModeRig(t)
			root := filepath.Join(r.home, "bob")
			r.leaving(t, "b", "live", root)
			c.prep(r, root)
			r.finish("b")
			if s, _ := r.folderState(t, "b"); s.OnDemandRoot != root || !r.rooted[root] {
				t.Error("the root was given up")
			}
			if why := r.holdFolder("b", root); !strings.Contains(why, c.want) {
				t.Errorf("held because %q, want %q in it", why, c.want)
			}
			if in := r.gatherNow(r.eng, AttentionInfo{}, time.Now()); in.Frozen != 1 || in.FrozenID != "b" || r.heldStatus("b") != msgHeld {
				t.Errorf("the flyout counts %d folders to look at (account %q), status %q", in.Frozen, in.FrozenID, r.heldStatus("b"))
			}
			c.mend(r, root)
			if msg := r.SetSyncMode("acct:b\nlive-finish"); msg != "" {
				t.Fatal(msg)
			}
			if j := r.jobOf("b"); j != nil {
				<-j.ended
			}
			if why := r.holdFolder("b", root); why != "" {
				t.Errorf("trying again left it held: %s", why)
			}
			if in := r.gatherNow(r.eng, AttentionInfo{}, time.Now()); in.Frozen != 0 || r.heldStatus("b") != "" {
				t.Errorf("still counted once finished: %d, %q", in.Frozen, r.heldStatus("b"))
			}
		})
	}
}

// An account that isn't syncing because another one uses its folder says so
// rather than "Up to date", on its page and in the flyout, until it is sorted.
func TestAccountHeldByAnothersFolderSaysSo(t *testing.T) {
	for _, c := range []struct{ name, mode, want string }{
		{"virtual files, not connected", "ondemand", msgNotSyncing},
		{"live files, one folder held", "live", msgFolderHeld},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newModeRig(t)
			root := filepath.Join(r.home, "bob")
			b := r.d.WithAccount("b")
			if err := b.UpdateAccountState(func(s *config.AccountState) { s.SyncMode, s.BaseDir = c.mode, root }); err != nil {
				t.Fatal(err)
			}
			if c.mode == "live" {
				_ = b.SavePairs([]config.SyncPair{{LocalDir: root}})
			} else {
				r.refuseMount("b", "Used by amy.")
			}
			_ = r.d.WithAccount("a").SavePairs([]config.SyncPair{{LocalDir: filepath.Join(root, "x"), RemoteRoot: "x"}})
			_ = r.d.WithAccount("a").SetAccountSyncMode("live")
			entry := func() AccountEntryDTO {
				e := AccountEntryDTO{ID: "b", Status: "Up to date"}
				r.sayHeld(&e)
				return e
			}
			e := entry()
			if e.Status != c.want || (e.NotMounted != "") != (c.mode == "ondemand") {
				t.Errorf("status %q, not mounted because %q", e.Status, e.NotMounted)
			}
			// Both accounts' folders overlap, so on live files both are held.
			if in := r.gatherNow(r.eng, AttentionInfo{}, time.Now()); in.Frozen == 0 {
				t.Error("the flyout says nothing about it")
			}

			_ = r.d.WithAccount("a").SavePairs(nil)
			if c.mode == "ondemand" {
				r.addMount(root, &odMount{accountID: "b"})
			}
			if e := entry(); e.Status != "Up to date" || e.NotMounted != "" {
				t.Errorf("once sorted: status %q, not mounted because %q", e.Status, e.NotMounted)
			}
			if in := r.gatherNow(r.eng, AttentionInfo{}, time.Now()); in.Frozen != 0 {
				t.Errorf("once sorted the flyout still counts %d", in.Frozen)
			}
		})
	}
}

// An account on virtual files that waited for another account's folder is
// connected when that folder goes, shown or in the background, and not before.
func TestFreedFolderIsMounted(t *testing.T) {
	for _, id := range []string{"a", "b"} {
		t.Run(id, func(t *testing.T) {
			r := newModeRig(t)
			other := map[string]string{"a": "b", "b": "a"}[id]
			root := filepath.Join(r.home, "mine")
			if err := r.d.WithAccount(id).UpdateAccountState(func(s *config.AccountState) {
				s.SyncMode, s.BaseDir, s.OnDemandRoot = "ondemand", root, root
			}); err != nil {
				t.Fatal(err)
			}
			_ = r.d.WithAccount(other).SetAccountSyncMode("live")
			_ = r.d.WithAccount(other).SavePairs([]config.SyncPair{{LocalDir: filepath.Join(root, "x"), RemoteRoot: "x"}})

			r.refuseShared(id, "Used by the other.")
			r.mountFreed()
			if r.accountMounted(id) {
				t.Fatal("mounted while the other account still syncs in it")
			}
			_ = r.d.WithAccount(other).SavePairs(nil)
			release := r.holdAccount(id)
			r.mountFreed()
			if r.accountMounted(id) {
				t.Fatal("mounted in the middle of a switch")
			}
			release()

			r.refuseMount(id, "Its drive is away.")
			r.mountFreed()
			if r.accountMounted(id) {
				t.Fatal("mounted although it was refused for another reason")
			}

			r.refuseShared(id, "Used by the other.")
			r.regateAll()
			for i := 0; i < 200 && !r.accountMounted(id); i++ {
				time.Sleep(10 * time.Millisecond)
			}
			if !r.accountMounted(id) || r.notMounted(id) != "" {
				t.Fatalf("still not connected: %q", r.notMounted(id))
			}
		})
	}
}

// A policy forcing live doesn't make it the user's choice: nothing is converted
// until they say so, and until then nothing syncs.
func TestPolicyLiveWaitsForTheUser(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	r.leaving(t, "b", "ondemand", root)
	converted := false
	r.convert = func(context.Context) error { converted = true; return nil }
	if msg := r.SetSyncMode("acct:b\nlive-finish"); msg == "" {
		t.Error("an account on virtual files was converted")
	}
	withPolicyMode(r.App, "live")
	r.finish("b")
	if s, _ := r.folderState(t, "b"); converted || s.OnDemandRoot != root || s.SyncMode != "ondemand" {
		t.Fatal("converted without being asked")
	}
	if why := r.holdFolder("b", root); !strings.Contains(why, "organisation") {
		t.Errorf("held because %q", why)
	}
	if _, why := r.stillVirtual("b"); why == "" {
		t.Error("its page says nothing")
	}
	if msg := r.SetSyncMode("acct:b\nlive-finish"); msg != "" {
		t.Fatal(msg)
	}
	if j := r.jobOf("b"); j != nil {
		<-j.ended
	}
	if !converted || r.holdFolder("b", root) != "" {
		t.Error("the button didn't finish it")
	}
}

// Signing out in the middle stops it with nothing given up.
func TestGivingUpARootIsCancelled(t *testing.T) {
	r := newModeRig(t)
	root := filepath.Join(r.home, "bob")
	r.leaving(t, "b", "live", root)
	r.convert = func(ctx context.Context) error { r.cancelJob("b", jobFinish); return nil }
	r.finish("b")
	if s, _ := r.folderState(t, "b"); s.OnDemandRoot != root || !r.rooted[root] {
		t.Error("the root was given up")
	}
}

// Nothing there, or never opened as a virtual folder: nothing to convert, and
// Windows isn't involved.
func TestConvertBackWithNothingToDo(t *testing.T) {
	r := newModeRig(t)
	if err := os.WriteFile(filepath.Join(r.home, "plain.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{r.home, filepath.Join(r.home, "gone")} {
		if err := r.App.convertBack(context.Background(), "b", root, nil); err != nil {
			t.Errorf("%s: %v", root, err)
		}
	}
}

// Showing another account, or signing one out, only moves the app-wide copy
// kept for older versions. No account's own mode follows it.
func TestModesSurviveSwitchingAndSigningOut(t *testing.T) {
	r := newModeRig(t)
	_ = r.d.UpdateSettings(func(s *config.Settings) { s.SyncMode = "ondemand" })
	r.recordShownMode("a") // the first start after an update
	_ = r.d.WithAccount("b").SetAccountSyncMode("live")
	appWide := func() string { s, _ := r.d.LoadSettings(); return s.SyncMode }

	r.recordShownMode("b") // b shown
	if a, _ := r.modeOf("a"); a != "ondemand" || appWide() != "live" {
		t.Fatalf("after showing b: a is %q, app-wide %q", a, appWide())
	}
	r.recordShownMode("a")
	if b, _ := r.modeOf("b"); b != "live" || appWide() != "ondemand" {
		t.Fatalf("after showing a: b is %q, app-wide %q", b, appWide())
	}
	if err := forgetAccountFiles(r.d, "a", "", true, func(string) error { return nil }, r.clearSyncData); err != nil {
		t.Fatal(err)
	}
	r.recordShownMode("b")
	if b, _ := r.modeOf("b"); b != "live" || appWide() != "live" {
		t.Fatalf("after signing a out: b is %q, app-wide %q", b, appWide())
	}
}

func TestOneSwitchAtATime(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "live", filepath.Join(r.home, "amy"))
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	stopped := ""
	job, msg := r.beginJob("a", jobRevert, func() { stopped = "a" }, false)
	if msg != "" {
		t.Fatal(msg)
	}
	if msg := r.SetSyncMode("acct:b\nondemand"); !strings.Contains(msg, "amy on one.example.com") {
		t.Errorf("b's switch during a's: %q", msg)
	}
	if msg := r.SetSyncMode("acct:a\nondemand"); !strings.Contains(msg, "already being changed") {
		t.Errorf("a second switch of a: %q", msg)
	}
	if msg := r.SwitchAccount("b"); !strings.Contains(msg, "is being changed") {
		t.Errorf("showing b during a's revert: %q", msg)
	}
	// Signing b out doesn't disturb a; stopping a, or everything, would.
	if r.switchUnderWay("b") != "" || r.switchUnderWay("a") == "" || r.switchUnderWay("") == "" {
		t.Error("switchUnderWay is wrong")
	}
	// Cancel is for the account it names.
	r.SetSyncMode("acct:b\nrevert-cancel")
	r.SetSyncMode("acct:b\nondemand-cancel")
	if stopped != "" {
		t.Error("cancelling b's stopped a's")
	}
	job.done.Store(3)
	job.total.Store(9)
	if k, d, n := r.jobProgress("a"); k != jobRevert || d != 3 || n != 9 {
		t.Errorf("a's progress: %s %d/%d", k, d, n)
	}
	if k, _, _ := r.jobProgress("b"); k != "" {
		t.Errorf("b shows a's %s", k)
	}
	r.SetSyncMode("acct:a\nrevert-cancel")
	if stopped != "a" {
		t.Error("a's own cancel did nothing")
	}
	r.endJob(job)
	if msg := r.SetSyncMode("acct:b\nondemand"); msg != "" {
		t.Errorf("once a's is over: %q", msg)
	}
}

// A conversion picked up again at start isn't something the user is doing, so
// it holds nobody else up. Its own account can still go back to live, which
// stops it and waits until it has let go of the files.
func TestResumedConversionBlocksOnlyItsAccount(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "ondemand", filepath.Join(r.home, "amy"))
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	ctx, cancel := context.WithCancel(context.Background())
	job := r.takeOverJob("a", jobConvert, cancel, true)
	finished := false
	go func() {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		finished = true
		r.endJob(job)
	}()
	if msg := r.SetSyncMode("acct:b\nondemand"); msg != "" {
		t.Errorf("b: %q", msg)
	}
	if ctx.Err() != nil {
		t.Fatal("b's switch stopped a's conversion")
	}
	if msg := r.SetSyncMode("acct:a\nlive"); msg != "" || !finished {
		t.Errorf("a: %q, conversion over: %v", msg, finished)
	}
}

// The switch hands over to its conversion: the switch ending must not end that.
func TestJobTakenOver(t *testing.T) {
	r := newModeRig(t)
	sw, _ := r.beginJob("a", jobSwitch, nil, false)
	conv := r.takeOverJob("a", jobConvert, nil, false)
	r.endJob(sw)
	r.endJob(sw)
	if !r.converting("a") || r.converting("b") {
		t.Fatal("the conversion isn't the running job")
	}
	r.endJob(conv)
	if r.jobOf("a") != nil {
		t.Fatal("still running")
	}
}

// A switch to live files that something else stopped is news; the user's own
// Cancel and closing the app are not.
func TestStoppedSwitchIsNewsUnlessAskedFor(t *testing.T) {
	r := newModeRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	job, _ := r.beginJob("a", jobRevert, cancel, false)
	r.SetSyncMode("acct:b\nrevert-cancel")
	if ctx.Err() != nil || !r.stopIsNews(job) {
		t.Fatal("b's cancel counted as a's")
	}
	cancel() // the folder was unmounted
	if !r.stopIsNews(job) {
		t.Error("stopped by something else: the user isn't told")
	}
	r.closing.Store(true)
	if r.stopIsNews(job) {
		t.Error("told while the app is closing")
	}
	r.closing.Store(false)
	r.SetSyncMode("acct:a\nrevert-cancel")
	if r.stopIsNews(job) {
		t.Error("told about their own cancel")
	}
}

// A plan is for the account and folder it was made for, once.
func TestAdoptNeedsItsOwnPlan(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "live", filepath.Join(r.home, "amy"))
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	if msg := r.SetSyncMode("acct:b\nondemand-adopt"); msg != msgScanAgain {
		t.Errorf("no plan: %q", msg)
	}
	r.setPendingAdopt(&adoptPending{acct: "a", dir: filepath.Join(r.home, "amy")})
	if msg := r.SetSyncMode("acct:b\nondemand-adopt"); msg != msgScanAgain {
		t.Errorf("a's plan: %q", msg)
	}
	r.SetSyncMode("acct:b\nondemand-cancel")
	if r.pendingAdopt == nil {
		t.Error("b's cancel dropped a's plan")
	}
	r.setPendingAdopt(&adoptPending{acct: "b", dir: filepath.Join(r.home, "elsewhere")})
	if msg := r.SetSyncMode("acct:b\nondemand-adopt"); msg != msgScanAgain {
		t.Errorf("another folder's plan: %q", msg)
	}
	if len(r.calls) != 0 {
		t.Fatalf("something happened: %v", r.calls)
	}
}

// The confirmed plan is there for the mount that follows, on disk as well as
// staged: if the app dies before that mount, the next one finishes the job.
// A refused switch leaves neither.
func TestConfirmedPlanReachesTheMount(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("virtual files are Windows only")
	}
	bob := func(r *modeRig) string { return filepath.Join(r.home, "bob") }
	plan := vfs.ResumePlan([]vfs.Entry{{Rel: "both.txt", Action: vfs.ActionConflict}}, nil)
	confirm := func(r *modeRig) string {
		r.setPendingAdopt(&adoptPending{acct: "b", dir: bob(r), plan: plan})
		return r.SetSyncMode("acct:b\nondemand-adopt")
	}
	owed := func(r *modeRig) int { return len(loadAdoptResume("b", bob(r), "")) }

	t.Run("mounted", func(t *testing.T) {
		r := newModeRig(t)
		r.use(t, "b", "live", bob(r))
		start := r.steps.startEngine
		var staged *adoptPending
		onDisk := 0
		r.steps.startEngine = func(id string, shown bool, prev *agent.Engine) {
			onDisk = owed(r)
			if p := r.takeStagedAdopt("a", bob(r)); p != nil {
				t.Error("another account's mount got the plan")
			}
			staged = r.takeStagedAdopt(id, bob(r))
			start(id, shown, prev)
		}
		if msg := confirm(r); msg != "" || !r.accountMounted("b") {
			t.Fatalf("%q", msg)
		}
		if staged == nil || len(staged.plan.Entries) != 1 {
			t.Fatalf("the mount got %+v", staged)
		}
		if onDisk != 1 {
			t.Errorf("%d entries on disk before the mount, want 1", onDisk)
		}
	})
	t.Run("the account doesn't come back", func(t *testing.T) {
		r := newModeRig(t)
		r.use(t, "b", "live", bob(r))
		r.steps.startEngine = func(string, bool, *agent.Engine) {}
		if msg := confirm(r); msg == "" {
			t.Fatal("reported as done")
		}
		if r.preMountAdopt != nil {
			t.Error("the plan is still staged")
		}
		if owed(r) != 1 {
			t.Error("nothing left for the next start to finish")
		}
		// Going another way, it is for a folder state that is gone.
		r.addSecondary("b", &secondaryEngine{eng: &agent.Engine{Account: account.Account{ID: "b"}}, cancel: func() {}})
		if r.SetSyncMode("acct:b\nlive"); owed(r) != 0 {
			t.Error("going back to live left the plan behind")
		}
	})
	t.Run("refused", func(t *testing.T) {
		r := newModeRig(t)
		r.use(t, "b", "live", bob(r))
		r.stopHangs = true
		if msg := confirm(r); msg == "" {
			t.Fatal("it went ahead")
		}
		if owed(r) != 0 || r.preMountAdopt != nil {
			t.Error("a refused switch left the plan behind")
		}
	})
	t.Run("start fresh", func(t *testing.T) {
		r := newModeRig(t)
		r.use(t, "b", "live", bob(r))
		saveAdoptResume("b", bob(r), "", plan)
		if msg := r.SetSyncMode("acct:b\nondemand-fresh"); msg != "" || owed(r) != 0 {
			t.Errorf("%q, %d entries still owed for files that are gone", msg, owed(r))
		}
	})
}

// Uploads after a conversion end with the mount, and say nothing: after a
// "start fresh" the files they are about are gone.
func TestAdoptUploadsStopWithTheMount(t *testing.T) {
	r := newModeRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	var asked []string
	upload := func(ctx context.Context, local, remote string) error {
		asked = append(asked, remote)
		cancel()
		return ctx.Err()
	}
	r.runAdoptUploads(ctx, "b", upload, r.home, "", []vfs.UploadItem{{Rel: "1", RemoteRel: "1"}, {Rel: "2", RemoteRel: "2"}}, nil)
	if runtime.GOOS == "windows" && !slices.Equal(asked, []string{"1"}) {
		t.Errorf("uploaded %v, want only the first", asked)
	}
}

// With modes side by side, our own sidebar entries are for the live accounts
// only; Windows supplies the others'.
func TestSidebarEntriesSkipCloudAccounts(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "ondemand", filepath.Join(r.home, "amy"))
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	cloud := r.cloudAccounts()
	if !cloud["a"] || cloud["b"] {
		t.Fatalf("cloud accounts: %v", cloud)
	}
	got := r.wantedSidebarEntries(cloud)
	if len(got) != 1 || got[0].ID != "b" || got[0].Target != filepath.Join(r.home, "bob") || wantsNav(got) {
		t.Fatalf("got %+v", got)
	}
}

func withPolicyMode(a *App, mode string) {
	a.licMu.Lock()
	defer a.licMu.Unlock()
	a.pol.SyncMode = mode
}

// The shown account's sign-in is turned down while another account is switching:
// nothing stops or starts until the switch is over. Doing it in the middle
// left the switched account with two engines.
func TestSignInLostDuringASwitch(t *testing.T) {
	r := newModeRig(t)
	r.use(t, "a", "live", filepath.Join(r.home, "amy"))
	r.use(t, "b", "live", filepath.Join(r.home, "bob"))
	r.noMount = true // the restart below would otherwise reach Windows
	inSwitch, carryOn := make(chan struct{}), make(chan struct{})
	r.steps.stopFolders = func(*agent.Engine) bool {
		close(inSwitch)
		<-carryOn
		return true
	}
	turnedDown := r.eng
	switched := make(chan string, 1)
	go func() { switched <- r.SetSyncMode("acct:b\nondemand") }()
	<-inSwitch
	type result struct {
		lost, next string
		ok         bool
	}
	replaced := make(chan result, 1)
	go func() {
		lost, next, ok := r.replaceShown(turnedDown)
		replaced <- result{lost.ID, next.ID, ok}
	}()
	select {
	case <-replaced:
		t.Fatal("it didn't wait for the switch")
	case <-time.After(100 * time.Millisecond):
	}
	if r.eng != turnedDown || r.secondary("b") == nil {
		t.Fatal("engines were stopped in the middle of the switch")
	}
	close(carryOn)
	<-switched
	if got := <-replaced; got != (result{"a", "b", true}) {
		t.Fatalf("got %+v", got)
	}
	r.oneEngineEach(t, "b")
	if !r.isAuthLost("a") {
		t.Error("a isn't asked to sign in")
	}
	if i := slices.Index(r.calls, "start all"); i != len(r.calls)-1 {
		t.Errorf("the restart wasn't last: %v", r.calls)
	}
	// Late news from the engine that is gone changes nothing.
	calls := len(r.calls)
	if _, _, ok := r.replaceShown(turnedDown); ok || len(r.calls) != calls {
		t.Error("an engine that no longer runs restarted everything")
	}
	r.oneEngineEach(t, "b")
}

func TestSignInLostWithNoOtherAccountToShow(t *testing.T) {
	r := newModeRig(t)
	r.steps.hasSecret = func(string) bool { return false }
	if _, next, ok := r.replaceShown(r.eng); !ok || next.ID != "" {
		t.Fatalf("shows %q (%v)", next.ID, ok)
	}
	if r.eng != nil || len(r.secs()) != 0 || !r.authLost.Load() {
		t.Error("something still runs, or no sign-in is asked for")
	}
}

// Signing in again with nothing shown: the background accounts still running
// are stopped first, since one of them may be the account shown next.
func TestRestartShownStopsBackgroundAccounts(t *testing.T) {
	r := newModeRig(t)
	stopped := false
	r.eng = nil
	r.addSecondary("b", &secondaryEngine{eng: &agent.Engine{Account: account.Account{ID: "b"}}, cancel: func() { stopped = true }})
	r.restartShown()
	if !stopped {
		t.Error("b's old engine still runs")
	}
	r.oneEngineEach(t, "a", "b")
}

// A background account turned down is stopped only if it is still that engine.
func TestDropTurnedDownIgnoresANewerEngine(t *testing.T) {
	r := newModeRig(t)
	r.dropTurnedDown("b", &agent.Engine{})
	if r.secondary("b") == nil {
		t.Fatal("the engine running now was stopped")
	}
	r.dropTurnedDown("b", r.secondary("b").eng)
	if r.secondary("b") != nil {
		t.Fatal("still running")
	}
}
