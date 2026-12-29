package main

import (
	"errors"
	"log/slog"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/brand"
	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/config"
)

// sidebarLabel is the name an account's Explorer sidebar entry is shown under:
// the name the user chose for it (acc.Label) when there is one, otherwise the
// automatic one from autoSidebarLabel.
func sidebarLabel(acc account.Account, all []account.Account) string {
	if acc.Label != "" {
		return acc.Label
	}
	return autoSidebarLabel(acc, all)
}

// autoSidebarLabel is the product name and the login, "OtherSync - adam", so
// that with several accounts each entry says whose it is (GitHub #10, #19). Two
// accounts with the same login on different servers would still look alike,
// so then the server is added as well: "OtherSync - adam on cloud.example.com".
//
// The login is shown even with a single account. Adding it only once a second
// account appears would mean renaming the first account's entry at that point,
// and renaming a sync root re-registers it.
//
// An account set up before the rename to OtherSync had "Nimbo - adam"; it
// becomes "OtherSync - adam" in place, under the same sync-root id, the next
// time its folder is mounted (on-demand) or our entry is written (live).
func autoSidebarLabel(acc account.Account, all []account.Account) string {
	product := brand.Current.Name
	if acc.LoginName == "" {
		return product
	}
	for _, o := range all {
		if o.ID != acc.ID && strings.EqualFold(o.LoginName, acc.LoginName) {
			return product + " - " + accountLabel(acc)
		}
	}
	return product + " - " + acc.LoginName
}

// sidebarLabelFor is sidebarLabel against the configured accounts. The
// account is looked up again by ID because a running engine holds the record
// it started with, and the user can rename the entry since then.
func sidebarLabelFor(acc account.Account) string {
	_, st, _ := accountsAndDirs()
	if cur, ok := st.Find(acc.ID); ok {
		acc = cur
	}
	return sidebarLabel(acc, st.Accounts)
}

// maxSidebarName bounds a chosen name: Explorer shows a few dozen characters
// in the navigation pane, and anything longer is a mistake (a pasted path or
// paragraph), not a name.
const maxSidebarName = 80

// cleanSidebarName tidies a name typed in Settings: surrounding spaces go, and
// so do control characters (a pasted tab or newline would show as a box in
// Explorer). "" stays "", meaning the automatic name.
func cleanSidebarName(s string) (string, error) {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if utf8.RuneCountInString(s) > maxSidebarName {
		return "", errors.New("That name is too long, it can be 80 characters at most.")
	}
	return s, nil
}

// SetAccountSidebarName sets the name an account's Explorer sidebar entry is
// shown under ("" goes back to the automatic one) and renames the entry
// straight away. It returns "" or a message to show.
func (a *App) SetAccountSidebarName(id, name string) string {
	name, err := cleanSidebarName(name)
	if err != nil {
		return err.Error()
	}
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	if err := account.Update(d.AccountsFile(), func(st *account.Store) error {
		acc, ok := st.Find(id)
		if !ok {
			return errors.New("That account is no longer set up on this PC.")
		}
		acc.Label = name
		st.Upsert(acc)
		return nil
	}); err != nil {
		return err.Error()
	}
	a.applySidebarLabel(id)
	a.emit("account")
	return ""
}

// applySidebarLabel renames the account's entries now rather than at the next
// start: each of its on-demand roots, or its own live-mode entry.
func (a *App) applySidebarLabel(id string) {
	label := ""
	if _, st, ok := accountsAndDirs(); ok {
		if acc, found := st.Find(id); found {
			label = sidebarLabel(acc, st.Accounts)
		}
	}
	if label == "" {
		return
	}
	exe, _ := os.Executable()
	for dir, m := range a.mounts() {
		if m.accountID != id {
			continue
		}
		if err := cfapi.RenameSyncRoot(dir, label, exe); err != nil {
			slog.Warn("could not rename the folder's sidebar entry", "dir", dir, "err", err)
			continue
		}
		slog.Info("renamed the folder's sidebar entry", "dir", dir, "name", label)
	}
	if !a.cloudAccounts()[id] {
		a.syncSidebar() // rewrites its entry: the recorded name no longer matches
	}
}

// sidebarIconFolder names the folder under %LOCALAPPDATA% that keeps our own
// sidebar entry's icon (shellns.Register). It is a folder existing installs
// already have, so it follows brand.InstalledName and stays "Nimbo".
func sidebarIconFolder() string { return brand.Current.InstalledName() }

// SetAccountSidebarShown shows or hides one account's Explorer sidebar entry
// (the sidebar option itself stays as it is) and applies it straight away. It
// returns "" or a message to show.
func (a *App) SetAccountSidebarShown(id string, shown bool) string {
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	if err := account.Update(d.AccountsFile(), func(st *account.Store) error {
		acc, ok := st.Find(id)
		if !ok {
			return errors.New("That account is no longer set up on this PC.")
		}
		acc.HideSidebar = !shown
		st.Upsert(acc)
		return nil
	}); err != nil {
		return err.Error()
	}
	defer a.emit("account")
	if !a.sidebarWanted() {
		return "" // nothing is shown while the sidebar option is off
	}
	cloud := a.cloudAccounts()
	if cloud[id] {
		if err := a.pinCloudRoots("", true); err != nil {
			return err.Error()
		}
		return ""
	}
	if err := a.applySidebarEntries(cloud); err != nil {
		return err.Error()
	}
	return ""
}
