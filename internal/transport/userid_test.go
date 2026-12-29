package transport

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// GitHub #41: someone who signs in with their email address has a login name
// ("alice@example.com") that is not their user ID ("alice"). Nextcloud 35.0.4
// stopped reading an email as a user ID, so /remote.php/dav/files/<email>
// 404s there and nothing synced. Paths must carry the user ID from
// cloud/user; Basic auth must keep the login name, which the app password
// belongs to.
func TestResolveUserIDMovesDAVPathsButNotAuth(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _, _ := r.BasicAuth()
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		auths = append(auths, u)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/cloud/user") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"id":"alice","email":"alice@example.com"}}}`)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		io.WriteString(w, `<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/remote.php/dav/files/alice/</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop>
      <d:resourcetype><d:collection/></d:resourcetype>
    </d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/remote.php/dav/files/alice/notes.txt</d:href>
    <d:propstat><d:status>HTTP/1.1 200 OK</d:status><d:prop><d:resourcetype/></d:prop></d:propstat>
  </d:response>
</d:multistatus>`)
	}))
	defer srv.Close()

	c := New(srv.URL, "alice@example.com", "pw")
	id, err := c.ResolveUserID(context.Background())
	if err != nil {
		t.Fatalf("ResolveUserID: %v", err)
	}
	if id != "alice" || c.UserID() != "alice" {
		t.Fatalf("user ID = %q / %q, want alice", id, c.UserID())
	}
	entries, err := c.PropFind(context.Background(), "", 1)
	if err != nil {
		t.Fatalf("PropFind: %v", err)
	}
	if len(entries) != 2 || entries[1].Path != "notes.txt" {
		t.Fatalf("entries = %+v, want the root and notes.txt", entries)
	}
	if got := c.trashBase(); got != "/remote.php/dav/trashbin/alice" {
		t.Errorf("trash base = %q", got)
	}
	if got := c.versionsBase(); got != "/remote.php/dav/versions/alice" {
		t.Errorf("versions base = %q", got)
	}
	if got := c.uploadsURL(""); got != srv.URL+"/remote.php/dav/uploads/alice" {
		t.Errorf("uploads URL = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if last := paths[len(paths)-1]; !strings.HasPrefix(last, "PROPFIND /remote.php/dav/files/alice/") {
		t.Errorf("PROPFIND went to %q, want /remote.php/dav/files/alice/", last)
	}
	for i, u := range auths {
		if u != "alice@example.com" {
			t.Errorf("request %d (%s) authenticated as %q, want the login name", i, paths[i], u)
		}
	}
}

// Before ResolveUserID (or when it fails) the login name is still used, which
// is right for everyone whose login is their user ID.
func TestUserIDDefaultsToLoginName(t *testing.T) {
	c := New("https://cloud.example", "bob", "pw")
	if c.UserID() != "bob" || c.davBase() != "/remote.php/dav/files/bob" {
		t.Fatalf("UserID %q davBase %q, want bob", c.UserID(), c.davBase())
	}
}

// A server that answers cloud/user without an id leaves the login name in
// place rather than building paths with an empty user.
func TestResolveUserIDIgnoresBlankID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"id":""}}}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "bob", "pw")
	if _, err := c.ResolveUserID(context.Background()); err == nil {
		t.Fatal("ResolveUserID: want an error for a blank id")
	}
	if c.UserID() != "bob" {
		t.Fatalf("UserID = %q, want bob kept", c.UserID())
	}
}
