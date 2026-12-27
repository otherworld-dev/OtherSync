package config

import "errors"

// File availability: how an account keeps its files on this PC.
const (
	ModeLive     = "live"     // real files, full two-way sync
	ModeOnDemand = "ondemand" // virtual files: placeholders that download when opened
)

// ValidSyncMode reports whether s names a file availability mode.
func ValidSyncMode(s string) bool { return s == ModeLive || s == ModeOnDemand }

// ResolveSyncMode picks an account's mode: the admin policy, else the
// account's own, else the old app-wide setting, else live. A value that isn't
// a mode counts as not set.
func ResolveSyncMode(policy, own, appWide string) string {
	for _, m := range []string{policy, own, appWide} {
		if ValidSyncMode(m) {
			return m
		}
	}
	return ModeLive
}

// AccountSyncMode is this account's mode, leaving the admin policy aside. It
// returns an error rather than a guess when the mode can't be read: treating a
// virtual-files account as live would start live sync over its placeholders.
func (d Dirs) AccountSyncMode() (string, error) {
	s, err := d.LoadAccountState()
	if err != nil {
		return "", err
	}
	if ValidSyncMode(s.SyncMode) {
		return s.SyncMode, nil
	}
	g, err := d.LoadSettings()
	if err != nil {
		return "", err
	}
	return ResolveSyncMode("", "", g.SyncMode), nil
}

// SetAccountSyncMode records this account's own mode.
func (d Dirs) SetAccountSyncMode(mode string) error {
	return d.UpdateAccountState(func(s *AccountState) { s.SyncMode = mode })
}

// PinSyncModes gives every listed account that has no mode of its own the
// app-wide one. This is the whole migration to per-account modes: nothing
// changes for any account, and from then on the app-wide value can follow the
// shown account without dragging the others along. Safe to repeat, and safe to
// stop half way, because an account not reached yet still reads the unchanged
// app-wide value.
func (d Dirs) PinSyncModes(ids []string) error {
	g, err := d.LoadSettings()
	if err != nil {
		return err
	}
	mode := ResolveSyncMode("", "", g.SyncMode)
	var failed error
	for _, id := range ids {
		ad := d.WithAccount(id)
		s, err := ad.LoadAccountState()
		if err == nil && !ValidSyncMode(s.SyncMode) {
			err = ad.UpdateAccountState(func(s *AccountState) {
				if !ValidSyncMode(s.SyncMode) {
					s.SyncMode = mode
				}
			})
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

// RecordShownSyncMode copies the shown account's own mode to the app-wide
// setting, which only versions from before per-account modes still act on:
// they apply it to every account. ids are all the configured accounts, pinned
// first. If any can't be pinned the app-wide value is left alone, since that
// account still depends on it.
func (d Dirs) RecordShownSyncMode(shown string, ids []string) error {
	if err := d.PinSyncModes(ids); err != nil {
		return err
	}
	mode, err := d.WithAccount(shown).AccountSyncMode()
	if err != nil {
		return err
	}
	g, err := d.LoadSettings()
	if err != nil || g.SyncMode == mode || (g.SyncMode == "" && mode == ModeLive) {
		return err
	}
	return d.UpdateSettings(func(s *Settings) { s.SyncMode = mode })
}
