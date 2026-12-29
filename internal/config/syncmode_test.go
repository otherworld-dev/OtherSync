package config

import (
	"os"
	"sync"
	"testing"
)

func modeDirs(t *testing.T) Dirs {
	t.Helper()
	return Dirs{Config: t.TempDir(), Data: t.TempDir()}
}

func wantMode(t *testing.T, d Dirs, id, want string) {
	t.Helper()
	if got, err := d.WithAccount(id).AccountSyncMode(); err != nil || got != want {
		t.Errorf("%s is %q (%v), want %q", id, got, err, want)
	}
}

func TestResolveSyncModeOrder(t *testing.T) {
	for _, c := range []struct{ policy, own, appWide, want string }{
		{"", "", "", ModeLive},
		{"", "", ModeOnDemand, ModeOnDemand},
		{"", ModeLive, ModeOnDemand, ModeLive},
		{"", ModeOnDemand, ModeLive, ModeOnDemand},
		{ModeLive, ModeOnDemand, ModeOnDemand, ModeLive},
		{ModeOnDemand, ModeLive, ModeLive, ModeOnDemand},
		{"nonsense", "nonsense", "nonsense", ModeLive},
	} {
		if got := ResolveSyncMode(c.policy, c.own, c.appWide); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

// Updating changes nothing: every account keeps the mode the whole app had,
// however often the migration runs.
func TestPinSyncModesKeepsTheAppWideMode(t *testing.T) {
	for _, appWide := range []string{"", ModeLive, ModeOnDemand} {
		d := modeDirs(t)
		_ = d.SaveSettings(Settings{SyncMode: appWide, Theme: "dark"})
		_ = d.WithAccount("a").UpdateAccountState(func(s *AccountState) { s.BaseDir = `C:\A` })
		want := ResolveSyncMode("", "", appWide)
		wantMode(t, d, "a", want) // before it has run at all
		for i := 0; i < 2; i++ {
			if err := d.PinSyncModes([]string{"a", "b"}); err != nil {
				t.Fatal(err)
			}
		}
		wantMode(t, d, "a", want)
		wantMode(t, d, "b", want)
		if s, _ := d.WithAccount("a").LoadAccountState(); s.BaseDir != `C:\A` || s.SyncMode != want {
			t.Errorf("app-wide %q: account state = %+v", appWide, s)
		}
		if g, _ := d.LoadSettings(); g.SyncMode != appWide || g.Theme != "dark" {
			t.Errorf("settings changed: %+v", g)
		}
	}
}

// Stopped after the first account, the second still reads the app-wide value,
// and the next start finishes the job without touching the first one's choice.
func TestPinSyncModesInterrupted(t *testing.T) {
	d := modeDirs(t)
	_ = d.SaveSettings(Settings{SyncMode: ModeOnDemand})
	_ = d.PinSyncModes([]string{"a"})
	wantMode(t, d, "b", ModeOnDemand)
	_ = d.WithAccount("a").SetAccountSyncMode(ModeLive)
	_ = d.PinSyncModes([]string{"a", "b"})
	wantMode(t, d, "a", ModeLive)
	wantMode(t, d, "b", ModeOnDemand)
}

// The app-wide value follows the shown account for older versions' sake, and
// that never moves another account.
func TestRecordShownSyncModeLeavesOtherAccountsAlone(t *testing.T) {
	d := modeDirs(t)
	_ = d.SaveSettings(Settings{SyncMode: ModeLive})
	_ = d.WithAccount("a").SetAccountSyncMode(ModeOnDemand)
	// b has nothing of its own yet: it must be pinned to live before the
	// app-wide value changes under it.
	if err := d.RecordShownSyncMode("a", []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if g, _ := d.LoadSettings(); g.SyncMode != ModeOnDemand {
		t.Errorf("app-wide = %q", g.SyncMode)
	}
	wantMode(t, d, "a", ModeOnDemand)
	wantMode(t, d, "b", ModeLive)
	if err := d.RecordShownSyncMode("b", []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if g, _ := d.LoadSettings(); g.SyncMode != ModeLive {
		t.Errorf("app-wide after switching = %q", g.SyncMode)
	}
	wantMode(t, d, "a", ModeOnDemand)
}

// An account whose record can't be read is an error, never "live", and the
// app-wide value it may still depend on stays as it is.
func TestUnreadableAccountStateIsNotLive(t *testing.T) {
	d := modeDirs(t)
	_ = d.SaveSettings(Settings{SyncMode: ModeLive})
	b := d.WithAccount("b")
	if err := os.WriteFile(b.AccountStateFile(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := b.AccountSyncMode(); err == nil {
		t.Errorf("read as %q", m)
	}
	_ = d.WithAccount("a").SetAccountSyncMode(ModeOnDemand)
	if err := d.RecordShownSyncMode("a", []string{"a", "b"}); err == nil {
		t.Error("no error")
	}
	if g, _ := d.LoadSettings(); g.SyncMode != ModeLive {
		t.Errorf("app-wide = %q", g.SyncMode)
	}
	wantMode(t, d, "a", ModeOnDemand)
}

// Several accounts mark and clear their folders at the same time now that each
// has its own mode; a lost mark loses the protection from Deck #571.
func TestPostRevertMarksSurviveOtherAccounts(t *testing.T) {
	d := modeDirs(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		_ = d.MarkPostRevert(string(rune('a' + i)))
	}
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = d.ClearPostRevert(string(rune('a' + i))) }()
		go func() { defer wg.Done(); _ = d.MarkPostRevert(string(rune('A'+i)) + "x") }()
	}
	wg.Wait()
	for i := 0; i < 20; i++ {
		if d.IsPostRevert(string(rune('a' + i))) {
			t.Errorf("%c is still marked", 'a'+i)
		}
		if !d.IsPostRevert(string(rune('A'+i)) + "x") {
			t.Errorf("%cx lost its mark", 'A'+i)
		}
	}
}
