package overlay

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
)

// roundTrip runs Handle on one end of an in-memory pipe and returns the client end.
func roundTrip(t *testing.T, h Handlers) (*bufio.Reader, io.Writer, func()) {
	t.Helper()
	srv, cli := net.Pipe()
	go func() {
		defer srv.Close()
		Handle(srv, h)
	}()
	return bufio.NewReader(cli), cli, func() { cli.Close() }
}

func TestStatusRequest(t *testing.T) {
	r, w, done := roundTrip(t, Handlers{Status: func(p string) string {
		if p != `C:\Users\x\Nextcloud\a.txt` {
			t.Errorf("status path = %q", p)
		}
		return "sync"
	}})
	defer done()
	io.WriteString(w, "RETRIEVE_FILE_STATUS:C:\\Users\\x\\Nextcloud\\a.txt\n")
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if want := "STATUS:SYNC:C:\\Users\\x\\Nextcloud\\a.txt\n"; line != want {
		t.Errorf("got %q, want %q", line, want)
	}
}

func TestThumbnailRequest(t *testing.T) {
	img := []byte{0x89, 'P', 'N', 'G', 0, '\n', 1, 2, 3}
	var gotPath string
	var gotPx int
	r, w, done := roundTrip(t, Handlers{Thumbnail: func(p string, px int) []byte {
		gotPath, gotPx = p, px
		return img
	}})
	defer done()
	io.WriteString(w, "RETRIEVE_THUMBNAIL:256:C:\\Users\\x\\Nextcloud\\photo.jpg\n")
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != "THUMBNAIL:9\n" {
		t.Fatalf("header = %q", line)
	}
	body := make([]byte, 9)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, img) {
		t.Errorf("body = %v", body)
	}
	if gotPath != `C:\Users\x\Nextcloud\photo.jpg` || gotPx != 256 {
		t.Errorf("handler got (%q, %d)", gotPath, gotPx)
	}
}

func TestThumbnailNoneAndUnsupported(t *testing.T) {
	for name, h := range map[string]Handlers{
		"no handler":  {},
		"handler nil": {Thumbnail: func(string, int) []byte { return nil }},
		"bad request": {Thumbnail: func(string, int) []byte { t.Error("called for a bad request"); return []byte("x") }},
		"too big":     {Thumbnail: func(string, int) []byte { return make([]byte, maxThumbBytes+1) }},
	} {
		t.Run(name, func(t *testing.T) {
			r, w, done := roundTrip(t, h)
			defer done()
			req := "RETRIEVE_THUMBNAIL:256:C:\\a.jpg\n"
			if name == "bad request" {
				req = "RETRIEVE_THUMBNAIL:big:C:\\a.jpg\n"
			}
			io.WriteString(w, req)
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if line != "THUMBNAIL:0\n" {
				t.Errorf("got %q, want THUMBNAIL:0", line)
			}
		})
	}
}

// Several requests share one connection, and the binary body of a thumbnail
// must not confuse the next line read.
func TestMixedRequestsOnOneConnection(t *testing.T) {
	r, w, done := roundTrip(t, Handlers{
		Status:    func(string) string { return "ok" },
		Thumbnail: func(string, int) []byte { return []byte("a\nb\n") },
	})
	defer done()
	go io.WriteString(w, "RETRIEVE_THUMBNAIL:96:C:\\a.png\nRETRIEVE_FILE_STATUS:C:\\a.png\n")
	if line, _ := r.ReadString('\n'); line != "THUMBNAIL:4\n" {
		t.Fatalf("header = %q", line)
	}
	body := make([]byte, 4)
	io.ReadFull(r, body)
	if line, _ := r.ReadString('\n'); !strings.HasPrefix(line, "STATUS:OK:") {
		t.Errorf("status after thumbnail = %q", line)
	}
}

func TestParseThumbnailRequestClamps(t *testing.T) {
	cases := []struct {
		in   string
		px   int
		path string
		ok   bool
	}{
		{`256:C:\a.jpg`, 256, `C:\a.jpg`, true},
		{`2560:C:\a.jpg`, maxThumbPx, `C:\a.jpg`, true},
		{`1:C:\a.jpg`, minThumbPx, `C:\a.jpg`, true},
		{`:C:\a.jpg`, 0, "", false},
		{`256:`, 0, "", false},
		{`x:C:\a.jpg`, 0, "", false},
	}
	for _, c := range cases {
		px, path, ok := parseThumbnailRequest(c.in)
		if px != c.px || path != c.path || ok != c.ok {
			t.Errorf("parse(%q) = (%d, %q, %v), want (%d, %q, %v)", c.in, px, path, ok, c.px, c.path, c.ok)
		}
	}
}

func TestInsideRequest(t *testing.T) {
	r, w, done := roundTrip(t, Handlers{Inside: func(p string) bool { return p == `C:\Sync\é.txt` }})
	defer done()
	go io.WriteString(w, "IS_INSIDE:C:\\Sync\\é.txt\nIS_INSIDE:C:\\other.txt\n")
	for _, want := range []string{"INSIDE:YES\n", "INSIDE:NO\n"} {
		if line, _ := r.ReadString('\n'); line != want {
			t.Errorf("reply = %q, want %q", line, want)
		}
	}
}

// Nobody to ask: the menu stays as it was.
func TestInsideRequestWithoutHandler(t *testing.T) {
	r, w, done := roundTrip(t, Handlers{})
	defer done()
	go io.WriteString(w, "IS_INSIDE:C:\\other.txt\n")
	if line, _ := r.ReadString('\n'); line != "INSIDE:YES\n" {
		t.Errorf("reply = %q", line)
	}
}

func TestListAccounts(t *testing.T) {
	for name, c := range map[string]struct {
		h    Handlers
		want string
	}{
		"accounts": {Handlers{Accounts: func() []SharedAccount {
			return []SharedAccount{{Server: "https://cloud.example.com", Login: "alex"}}
		}}, `[{"server":"https://cloud.example.com","login":"alex"}]`},
		"none":       {Handlers{Accounts: func() []SharedAccount { return nil }}, `[]`},
		"no handler": {Handlers{}, `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			r, w, done := roundTrip(t, c.h)
			defer done()
			io.WriteString(w, "LIST_ACCOUNTS\n")
			head, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if want := "ACCOUNTS:" + strconv.Itoa(len(c.want)) + "\n"; head != want {
				t.Fatalf("header = %q, want %q", head, want)
			}
			body := make([]byte, len(c.want))
			if _, err := io.ReadFull(r, body); err != nil {
				t.Fatal(err)
			}
			if string(body) != c.want {
				t.Errorf("body = %s, want %s", body, c.want)
			}
		})
	}
}
