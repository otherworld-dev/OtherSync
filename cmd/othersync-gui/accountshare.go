package main

import (
	"log/slog"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/overlay"
)

// sharedAccounts answers another app on this PC (OtherLook) asking which
// Nextcloud accounts it could offer. It reads the store on every call, so an
// account added or removed since the pipe opened is right.
func (a *App) sharedAccounts() []overlay.SharedAccount {
	d, err := config.Resolve()
	if err != nil {
		return nil
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		slog.Warn("accounts not shared with another app", "err", err)
		return nil
	}
	return shareAccounts(st)
}

// shareAccounts keeps only the address and login of each account, the main
// account first.
func shareAccounts(st *account.Store) []overlay.SharedAccount {
	def, _ := st.Default()
	out := make([]overlay.SharedAccount, 0, len(st.Accounts))
	for _, ac := range st.Accounts {
		s := overlay.SharedAccount{Server: ac.ServerURL, Login: ac.LoginName}
		if ac.ID == def.ID {
			out = append([]overlay.SharedAccount{s}, out...)
		} else {
			out = append(out, s)
		}
	}
	return out
}
