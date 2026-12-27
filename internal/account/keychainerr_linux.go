//go:build linux && !android

package account

import (
	"errors"
	"strings"

	"github.com/godbus/dbus/v5"
	ss "github.com/zalando/go-keyring/secret_service"
)

// The desktop's password store (GNOME Keyring, KWallet) is a separate service
// on Linux: it can be missing, locked, or have no keyring in it yet. Each needs
// something different from the user, and the raw error says none of it
// ("failed to unlock correct collection '/org/freedesktop/secrets/…'").
const (
	keychainMissing = "Your desktop's password store isn't running, and that's where your sign-in is kept. Install GNOME Keyring (the package is gnome-keyring) or turn on KWallet, log out of your computer and back in, then try again."
	keychainEmpty   = "Your desktop's password store has no default keyring to keep your sign-in in. Create one with the Passwords and Keys app (the package is seahorse) and set it as the default, then try again."
	keychainLocked  = "Your password keyring is locked, so your sign-in can't be kept in it. Unlock it when asked, or in the Passwords and Keys app, then try again."
	keychainOther   = "Your desktop's password store wouldn't keep your sign-in. Check that GNOME Keyring or KWallet is running and unlocked, then try again."
)

// explainKeychain turns a Secret Service error into a message a user can act on.
func explainKeychain(err error) (string, bool) {
	return explainSecretService(err, hasDefaultCollection), true
}

func explainSecretService(err error, hasDefault func() bool) string {
	var de dbus.Error
	switch {
	case errors.As(err, &de):
		name := de.Name
		switch {
		case name == "org.freedesktop.DBus.Error.ServiceUnknown",
			name == "org.freedesktop.DBus.Error.NameHasNoOwner",
			strings.HasPrefix(name, "org.freedesktop.DBus.Error.Spawn."):
			return keychainMissing
		case name == "org.freedesktop.Secret.Error.IsLocked":
			return keychainLocked
		case name == "org.freedesktop.Secret.Error.NoSuchObject",
			name == "org.freedesktop.DBus.Error.UnknownObject",
			name == "org.freedesktop.DBus.Error.UnknownMethod":
			if !hasDefault() {
				return keychainEmpty
			}
		}
		return keychainOther
	case strings.Contains(err.Error(), "failed to unlock correct collection"):
		// The same words for a dismissed unlock prompt and for no keyring at all.
		if !hasDefault() {
			return keychainEmpty
		}
		return keychainLocked
	case strings.HasPrefix(err.Error(), "dbus:"):
		return keychainMissing // no session bus, so nothing on it either
	}
	return keychainOther
}

// hasDefaultCollection reports whether the Secret Service has a keyring that
// go-keyring would use: one called "login", or whichever is the default. When
// it can't be asked, assume there is one.
func hasDefaultCollection() bool {
	svc, err := ss.NewSecretService()
	if err != nil {
		return true
	}
	if svc.CheckCollectionPath("/org/freedesktop/secrets/collection/login") == nil {
		return true
	}
	var path dbus.ObjectPath
	err = svc.Object("org.freedesktop.secrets", "/org/freedesktop/secrets").
		Call("org.freedesktop.Secret.Service.ReadAlias", 0, "default").Store(&path)
	return err != nil || path != "/"
}
