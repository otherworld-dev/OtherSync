package config

import (
	"os"
	"strconv"
	"testing"
)

// One account's folder must read as marked however busy another account is
// writing the shared file: a single "not marked" lets a pass delete on the
// server (Deck #571).
func TestPostRevertMarkIsSeenWhileAnotherAccountWrites(t *testing.T) {
	d := Dirs{Config: t.TempDir()}
	if err := d.MarkPostRevert("mine"); err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			dir := "theirs" + strconv.Itoa(i%5)
			if err := d.MarkPostRevert(dir); err != nil {
				t.Errorf("mark: %v", err)
				return
			}
			if err := d.ClearPostRevert(dir); err != nil {
				t.Errorf("clear: %v", err)
				return
			}
		}
	}()
	wrong := 0
	for i := 0; i < 1000; i++ {
		if !d.IsPostRevert("mine") {
			wrong++
		}
	}
	close(stop)
	<-done
	if wrong != 0 {
		t.Errorf("read as not marked %d times", wrong)
	}
}

// Marks that can't be read are not "no marks", and are not written over.
func TestPostRevertUnreadableCountsAsMarked(t *testing.T) {
	d := Dirs{Config: t.TempDir()}
	if d.IsPostRevert("x") {
		t.Fatal("no file, but marked")
	}
	if err := os.Mkdir(d.PostRevertFile(), 0o700); err != nil { // can't be read as a file
		t.Fatal(err)
	}
	if !d.IsPostRevert("x") || !d.IsPostRevert("anything") {
		t.Error("unreadable marks read as none")
	}
	if d.MarkPostRevert("z") == nil || d.ClearPostRevert("x") == nil {
		t.Error("the unreadable file was accepted")
	}
}

// A damaged file must not block for good, nor lose a mark: every folder of
// every account is marked again, and each mark goes with a clean pass.
func TestPostRevertDamagedFileStartsAgain(t *testing.T) {
	d := Dirs{Config: t.TempDir()}
	if err := d.WithAccount("a").SavePairs([]SyncPair{{LocalDir: "a-live"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.WithAccount("b").UpdateAccountState(func(s *AccountState) {
		s.BaseDir, s.OnDemandRoot = "b-base", "b-root"
		s.RememberedPairs = []SyncPair{{LocalDir: "b-parked"}}
	}); err != nil {
		t.Fatal(err)
	}
	for _, damaged := range []string{`["x", "y`, "", `{"x":1}`} {
		if err := os.WriteFile(d.PostRevertFile(), []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{"a-live", "b-base", "b-root", "b-parked"} {
			if !d.IsPostRevert(dir) {
				t.Errorf("%q: %s isn't marked", damaged, dir)
			}
		}
		if d.IsPostRevert("elsewhere") {
			t.Errorf("%q: still blocking everything", damaged)
		}
		if b, _ := os.ReadFile(d.PostRevertFile() + ".bad"); string(b) != damaged {
			t.Errorf("%q: kept %q", damaged, b)
		}
		if err := d.ClearPostRevert("a-live"); err != nil || d.IsPostRevert("a-live") || !d.IsPostRevert("b-root") {
			t.Errorf("%q: the marks don't clear one by one (%v)", damaged, err)
		}
	}
}

// If an account's folders can't be listed, the marks can't be made again.
func TestPostRevertDamagedAndSetupUnreadable(t *testing.T) {
	d := Dirs{Config: t.TempDir()}
	for _, f := range []string{d.PostRevertFile(), d.WithAccount("a").PairsFile()} {
		if err := os.WriteFile(f, []byte("["), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !d.IsPostRevert("anything") || d.MarkPostRevert("x") == nil {
		t.Error("marks were made up without knowing every folder")
	}
	if b, _ := os.ReadFile(d.PostRevertFile()); string(b) != "[" {
		t.Errorf("the file was written over: %s", b)
	}
}
