// Package account manages Nextcloud accounts: the browser-based Login Flow v2,
// secure storage of the resulting app password in the OS keychain, and a small
// JSON store of non-secret account metadata.
package account

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Account holds the non-secret metadata for a single Nextcloud login. The app
// password itself is never stored here — it lives in the OS keychain, keyed by
// the account ID (see keychain.go).
type Account struct {
	ID        string `json:"id"`        // stable identifier, derived from server + user
	ServerURL string `json:"serverURL"` // base URL, no trailing slash
	LoginName string `json:"loginName"` // the Nextcloud login name: what the account signs in with
	// UserID is the Nextcloud user ID, asked of the server each time the
	// account starts and never saved. It names the DAV paths and owns locks;
	// it differs from LoginName for someone who signs in with an email
	// address or an LDAP login (GitHub #41). Use DAVUser, not this.
	UserID string `json:"-"`
	// Local is the optional local network route: an address OtherSync dials
	// instead of ServerURL's host while it is reachable and proves to be the
	// same server. nil = off. Only ever set on https:// accounts. Spec:
	// the local-network-route design (2026-09-13).
	Local *LocalRoute `json:"local,omitempty"`
	// Label is the name the user chose for this account's Explorer sidebar
	// entry. "" = the automatic one ("OtherSync - <login>"); see sidebarLabel in
	// cmd/othersync-gui.
	Label string `json:"label,omitempty"`
	// HideSidebar keeps this account out of the Explorer sidebar while the
	// other accounts are shown there.
	HideSidebar bool `json:"hideSidebar,omitempty"`
}

// LocalRoute is the saved setup of an account's local network address.
type LocalRoute struct {
	Address string `json:"address"`       // host or host:port (IPv6 in brackets); no scheme, no path
	Pin     string `json:"pin,omitempty"` // lowercase hex SHA-256 of the leaf certificate; "" = verify via the OS store
	RootID  string `json:"rootID"`        // oc:id of the DAV root, captured over the public URL at setup
}

// newID derives a stable, filesystem- and keychain-safe identifier from the
// server URL and login name, so the same account always maps to the same
// keychain entry and state database.
func newID(serverURL, loginName string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(serverURL) + "|" + loginName))
	return hex.EncodeToString(sum[:8])
}

// DAVUser is the user ID when the server has told us it, else the login
// name, which is the same thing for most accounts.
func (a Account) DAVUser() string {
	if a.UserID != "" {
		return a.UserID
	}
	return a.LoginName
}

// DAVRoot returns the WebDAV files endpoint for this account.
func (a Account) DAVRoot() string {
	return a.ServerURL + "/remote.php/dav/files/" + a.DAVUser()
}

// Address names the account the way Nextcloud's own clients do, "login@host"
// (host without the scheme, subpath kept), for telling a user which account
// something belongs to.
func (a Account) Address() string {
	host := a.ServerURL
	if _, rest, ok := strings.Cut(host, "://"); ok {
		host = rest
	}
	return a.LoginName + "@" + strings.TrimRight(host, "/")
}
