//go:build linux && !android

package account

import (
	"errors"
	"fmt"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestExplainSecretService(t *testing.T) {
	unlock := errors.New("failed to unlock correct collection '/org/freedesktop/secrets/aliases/default'")
	bus := func(name string) error { return dbus.Error{Name: name, Body: []any{"x"}} }
	cases := []struct {
		name       string
		err        error
		hasDefault bool
		want       string
	}{
		{"no service", bus("org.freedesktop.DBus.Error.ServiceUnknown"), true, keychainMissing},
		{"service won't start", bus("org.freedesktop.DBus.Error.Spawn.ChildExited"), true, keychainMissing},
		{"no session bus", errors.New("dbus: couldn't determine address of session bus"), true, keychainMissing},
		{"no keyring", unlock, false, keychainEmpty},
		{"prompt dismissed", unlock, true, keychainLocked},
		{"locked", bus("org.freedesktop.Secret.Error.IsLocked"), true, keychainLocked},
		{"no such object, no keyring", bus("org.freedesktop.Secret.Error.NoSuchObject"), false, keychainEmpty},
		{"no such object, keyring there", bus("org.freedesktop.Secret.Error.NoSuchObject"), true, keychainOther},
		{"wrapped", fmt.Errorf("x: %w", unlock), true, keychainLocked},
		{"anything else", errors.New("boom"), true, keychainOther},
	}
	for _, c := range cases {
		if got := explainSecretService(c.err, func() bool { return c.hasDefault }); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
