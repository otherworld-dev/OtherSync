// Package cli implements the othersync command-line interface: argument
// dispatch and the individual subcommands. Keeping it out of package main makes
// the commands testable.
package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// Run dispatches a command line (os.Args[1:]).
func Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "login":
		return cmdLogin(ctx, rest)
	case "accounts":
		return cmdAccounts(ctx, rest)
	case "logout":
		return cmdLogout(ctx, rest)
	case "caps":
		return cmdCaps(ctx, rest)
	case "plan":
		return cmdPlan(ctx, rest)
	case "sync":
		return cmdSync(ctx, rest)
	case "watch":
		return cmdWatch(ctx, rest)
	case "notifications", "notes":
		return cmdNotifications(ctx, rest)
	case "pair":
		return cmdPair(ctx, rest)
	case "ignore":
		return cmdIgnore(ctx, rest)
	case "limit":
		return cmdLimit(ctx, rest)
	case "share":
		return cmdShare(ctx, rest)
	case "ls":
		return cmdLs(ctx, rest)
	case "get":
		return cmdGet(ctx, rest)
	case "put":
		return cmdPut(ctx, rest)
	case "rm":
		return cmdRm(ctx, rest)
	case "repair", "verify":
		return cmdRepair(ctx, rest)
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func usage() {
	fmt.Print(`othersync — Nextcloud client (dev CLI)

Usage:
  othersync login <server-url>     Authenticate via browser (Login Flow v2)
  othersync accounts               List configured accounts
  othersync logout [account-id]    Remove an account and its stored secret
  othersync caps                   Show server capabilities (incl. notify_push)
  othersync plan <local> [remote]  Dry-run: show what a sync would do
  othersync sync <local> [remote]  Sync a local folder with a remote folder
  othersync watch <local> [remote] Continuously sync + live notifications (Ctrl-C to stop)
  othersync notifications          List current Nextcloud notifications
  othersync pair add <local> [remote]   Configure a sync pair (used by the tray app)
  othersync pair list / rm <index>      Manage configured sync pairs
  othersync pair exclude <i> add <glob> Per-folder selective sync (exclude paths)
  othersync ignore add/list/rm <glob>   Global ignore patterns
  othersync limit up/down <kbps>        Bandwidth limits (KiB/s; 'none' to clear)
  othersync share link <remote> [pass]  Create a public link (also: user/list/rm)
  othersync ls [remote-path]       List a remote directory
  othersync get <remote> [local]   Download a file
  othersync put <local> <remote>   Upload a file
  othersync rm <remote-path>       Delete a remote file or directory
  othersync repair <local> [remote] [--apply] [--overwrite]
                               Verify the server against an authoritative LOCAL
                               copy (read-only by default). --apply uploads only
                               what's MISSING + creates missing folders;
                               --overwrite also fixes size mismatches. NEVER
                               deletes anything on the server.

Environment:
  NEXTCLIENT_DEBUG=1                 Verbose logging to stderr
`)
}

// dirs resolves the per-OS config/data directories.
func dirs() (config.Dirs, error) {
	return config.Resolve()
}

// loadStoreAt opens the account metadata store under already-resolved dirs.
func loadStoreAt(d config.Dirs) (*account.Store, error) {
	return account.LoadStore(d.AccountsFile())
}

// loadStore opens the account metadata store.
func loadStore() (*account.Store, config.Dirs, error) {
	d, err := dirs()
	if err != nil {
		return nil, config.Dirs{}, err
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return nil, config.Dirs{}, err
	}
	return st, d, nil
}

// clientForDefault builds an authenticated transport client for the default
// (first) account, loading the app password from the OS keychain.
func clientForDefault() (*transport.Client, account.Account, error) {
	st, _, err := loadStore()
	if err != nil {
		return nil, account.Account{}, err
	}
	acc, ok := st.Default()
	if !ok {
		return nil, account.Account{}, fmt.Errorf("no account configured — run: othersync login <server-url>")
	}
	secret, err := account.LoadSecret(acc.ID)
	if err != nil {
		return nil, account.Account{}, err
	}
	c := transport.New(acc.ServerURL, acc.LoginName, secret)
	// DAV paths name the user ID, which differs from the login for an email
	// sign-in (GitHub #41); on failure the login name is the best guess.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if id, err := c.ResolveUserID(ctx); err == nil {
		acc.UserID = id
	}
	return c, acc, nil
}
