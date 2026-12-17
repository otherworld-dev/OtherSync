package account

import "testing"

// GitHub #41: an email sign-in's DAV root must name the user ID once the
// server has given it, and the login name until then.
func TestDAVUserPrefersUserID(t *testing.T) {
	a := Account{ServerURL: "https://cloud.example", LoginName: "alice@example.com"}
	if got := a.DAVRoot(); got != "https://cloud.example/remote.php/dav/files/alice@example.com" {
		t.Fatalf("before lookup DAVRoot = %q", got)
	}
	a.UserID = "alice"
	if got := a.DAVRoot(); got != "https://cloud.example/remote.php/dav/files/alice" {
		t.Fatalf("after lookup DAVRoot = %q", got)
	}
	if a.Address() != "alice@example.com@cloud.example" {
		t.Fatalf("Address changed: %q (it names the login, which is what the user typed)", a.Address())
	}
}
