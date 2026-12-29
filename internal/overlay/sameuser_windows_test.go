//go:build windows

package overlay

import (
	"net"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// A client in this same process runs as this user, so it is allowed; a
// connection the check can't inspect is refused.
func TestSameUserOnRealPipe(t *testing.T) {
	name := `\\.\pipe\othersync-sameuser-test`
	ln, err := winio.ListenPipe(name, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan bool, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- false
			return
		}
		defer c.Close()
		got <- sameUser(c)
	}()
	timeout := 5 * time.Second
	c, err := winio.DialPipe(name, &timeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !<-got {
		t.Error("sameUser = false for a client in this process")
	}

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if sameUser(a) {
		t.Error("sameUser = true for a connection with no pipe handle")
	}
}
