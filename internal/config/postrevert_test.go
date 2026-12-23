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
	const damaged = `["x", "y`
	if err := os.WriteFile(d.PostRevertFile(), []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	if !d.IsPostRevert("x") || !d.IsPostRevert("anything") {
		t.Error("unreadable marks read as none")
	}
	if d.MarkPostRevert("z") == nil || d.ClearPostRevert("x") == nil {
		t.Error("the unreadable file was accepted")
	}
	if b, _ := os.ReadFile(d.PostRevertFile()); string(b) != damaged {
		t.Errorf("the unreadable file was written over: %s", b)
	}
}
