package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/config"
)

// File availability (live files or virtual files) belongs to each account. Two
// rules hold everywhere in this file:
//
//   - Changing one account's mode touches that account only. Its folders stop,
//     its root is disconnected or unmounted, its engine restarts; every other
//     account carries on. Unmounting other accounts' roots here is what once
//     flattened their folders (GitHub #11).
//   - Live sync and a virtual-files root never run on one account together.
//     The engine's pair gate (holdFolder) is asked every time a folder is about
//     to be watched, and mounting asks for the mode again (mountOnDemandWith),
//     so neither depends on who started what in which order. When the mode
//     can't be read, the account gets neither.

// stopFoldersTimeout is how long a switch waits for a sync pass to end before
// giving up with nothing changed.
const stopFoldersTimeout = 30 * time.Second

const (
	msgModeManaged  = "File availability is managed by your organisation."
	msgNotSupported = "Virtual files aren't supported on this system."
	msgUnreadable   = "Couldn't read this account's settings. Nothing has been changed."
	msgScanAgain    = "The folder check is out of date. Nothing has been changed. Choose virtual files again."
)

// modeOf is an account's mode: the admin policy's if it sets one, else the
// account's own (config.ResolveSyncMode has the whole order). An error means
// it couldn't be read, and the caller must then start neither kind of sync.
func (a *App) modeOf(id string) (string, error) {
	if pm := a.policyNow().SyncMode; config.ValidSyncMode(pm) {
		return pm, nil
	}
	d, err := config.Resolve()
	if err != nil {
		return "", err
	}
	var mode string
	for i := 0; i < 3; i++ {
		// A file being replaced can fail to open for a moment.
		if i > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		if mode, err = d.WithAccount(id).AccountSyncMode(); err == nil {
			return mode, nil
		}
	}
	return "", err
}

// startPlan is how an account's folders are started.
type startPlan int

const (
	startNothing startPlan = iota // neither: see planStart
	startLive
	startVirtual
)

// planStart decides how an account starts. An unreadable mode starts nothing:
// guessing live would sync over placeholders, guessing virtual would turn live
// folders into placeholders. Virtual files on a system without them start
// nothing either, rather than quietly downloading a whole account.
func planStart(mode string, err error, supported bool) startPlan {
	switch {
	case err != nil:
		return startNothing
	case mode == config.ModeLive:
		return startLive
	case mode == config.ModeOnDemand && supported:
		return startVirtual
	}
	return startNothing
}

// readyFolders gets an account's folders ready under its own mode, before its
// engine runs: mounted as virtual files, or the live pairs to run (returned).
// The same for the shown account and the background ones.
func (a *App) readyFolders(eng *agent.Engine) []config.SyncPair {
	id := eng.Account.ID
	eng.SetPairGate(func(dir string) string { return a.holdFolder(id, dir) })
	mode, err := a.modeOf(id)
	switch planStart(mode, err, cfapi.Supported()) {
	case startVirtual:
		if !a.stopFinish(id) {
			a.refuseMount(id, msgStillFinishing)
			slog.Warn("not mounting: the folder is still being turned back", "account", id)
			a.toastAccount(forAccount(id, "Not syncing yet. "+msgStillFinishing))
			return nil
		}
		// Virtual files are exclusive: the Cloud Files provider owns the
		// files, so live pairs over the same tree would fight the watcher.
		// A whole-account pair says where the root is, so that is recorded
		// before the pair is put away.
		if whole := wholeAccountPair(eng); whole != "" {
			if err := eng.SetOnDemandRoot(whole); err != nil {
				slog.Warn("could not record the virtual-files root", "dir", whole, "err", err)
			}
		}
		a.markLeavingVirtual(id)
		a.clearLivePairs(eng)
		if a.isShown(eng) {
			a.mountAccountOnDemand()
		} else {
			a.mountSecondaryOnDemand(eng)
		}
		return nil
	case startLive:
		a.finishLeavingVirtual(id)
		pairs := a.prepareLivePairs(eng, eng.Account)
		a.cleanupStatusRoots(eng) // live pairs carry badges, never a sync root
		return pairs
	}
	slog.Warn("account not syncing: its file availability can't be used", "account", eng.Account.LoginName, "mode", mode, "err", err)
	if err != nil {
		a.toastAccount(accountLabel(eng.Account) + " isn't syncing because its settings couldn't be read. Restart the app to try again.")
	} else {
		a.toastAccount(accountLabel(eng.Account) + " isn't syncing: " + msgNotSupported)
	}
	return nil
}

// markLeavingVirtual records an account's folders as having been virtual, so
// that the first live pass over them restores what is missing instead of
// deleting it on the server (Deck #571). It is done on the way IN as well as on
// the way out: a crash part way through a switch, or an older version that
// starts every account live, then finds the marks already there.
func (a *App) markLeavingVirtual(id string) error {
	d, err := config.Resolve()
	if err != nil {
		return err
	}
	ad := d.WithAccount(id)
	s, err := ad.LoadAccountState()
	if err != nil {
		return err
	}
	pairs, err := ad.LoadPairs()
	if err != nil {
		return err
	}
	dirs := []string{s.OnDemandRoot}
	if s.OnDemandRoot == "" {
		dirs[0] = s.BaseDir
	}
	for _, p := range append(pairs, s.RememberedPairs...) {
		dirs = append(dirs, p.LocalDir)
	}
	for _, dir := range dirs {
		if dir != "" {
			err = errors.Join(err, d.MarkPostRevert(dir))
		}
	}
	return err
}

// holdFolder is every engine's pair gate: why this account's folder must not
// be synced live right now, or "". Asked whenever a watcher is about to start.
func (a *App) holdFolder(id, dir string) string {
	if why := a.heldAccount(id); why != "" {
		return why
	}
	mode, err := a.modeOf(id)
	if err != nil {
		return "This account's settings couldn't be read, so its folders are held back."
	}
	if mode != config.ModeLive || a.accountMounted(id) {
		return "This account uses virtual files."
	}
	if root, why := a.stillVirtual(id); why != "" && (root == "" || pathWithin(dir, root) || pathWithin(root, dir)) {
		return why
	}
	return a.syncClashFor(id, dir)
}

// holdAccount closes an account's pair gate while its folders change; the
// returned func opens it again (more than once is fine).
func (a *App) holdAccount(id string) (release func()) {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if a.held == nil {
		a.held = map[string]bool{}
	}
	a.held[id] = true
	return func() {
		a.switchMu.Lock()
		defer a.switchMu.Unlock()
		delete(a.held, id)
	}
}

func (a *App) heldAccount(id string) string {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if a.held[id] {
		return "This account's file availability is being changed."
	}
	return ""
}

// refuseMount records why an account's folder wasn't mounted ("" clears it),
// so a switch can say so; mountRefusal reads it back.
func (a *App) refuseMount(id, why string) {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if a.mountRefused == nil {
		a.mountRefused = map[string]string{}
	}
	a.mountRefused[id] = why
	delete(a.mountWaits, id)
}

// refuseShared is refuseMount for a folder another account uses, which is
// mounted once it is free (mountFreed).
func (a *App) refuseShared(id, why string) {
	a.refuseMount(id, why)
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if a.mountWaits == nil {
		a.mountWaits = map[string]bool{}
	}
	a.mountWaits[id] = true
}

func (a *App) waitsForFolder(id string) bool {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	return a.mountWaits[id]
}

func (a *App) mountRefusal(id string) string {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	return a.mountRefused[id]
}

// mountOf returns an account's virtual-files root and its mount ("", nil when
// it has none).
func (a *App) mountOf(id string) (string, *odMount) {
	for dir, m := range a.mounts() {
		if m.accountID == id {
			return dir, m
		}
	}
	return "", nil
}

func (a *App) accountMounted(id string) bool {
	_, m := a.mountOf(id)
	return m != nil
}

// parseAcctCommand splits "acct:<id>\n<command>". Without the prefix the
// command is for the shown account (acct "").
func parseAcctCommand(s string) (acct, cmd string) {
	rest, ok := strings.CutPrefix(s, "acct:")
	if !ok {
		return "", s
	}
	acct, cmd, ok = strings.Cut(rest, "\n")
	if !ok || acct == "" {
		return "", "" // malformed: never fall back to the shown account
	}
	return acct, cmd
}

// modeCommand runs a file-availability command on one account ("" = the shown
// one). A command it doesn't know is refused.
func (a *App) modeCommand(acct, cmd string) string {
	if cmd == "live-finish" {
		// Before the policy check: it changes no mode, and a policy that sets
		// live files is one reason it is needed.
		if acct == "" {
			acct = a.shownID()
		}
		return a.finishLive(acct)
	}
	scan := cmd == "ondemand-scan" || cmd == "live-scan" // these answer in JSON
	if a.policyNow().SyncMode != "" {
		if scan {
			return adoptError(msgModeManaged)
		}
		return msgModeManaged
	}
	if acct == "" {
		if acct = a.shownID(); acct == "" {
			if scan {
				return adoptError("Not signed in.")
			}
			return "Not signed in."
		}
	}
	switch cmd {
	case "ondemand-scan":
		return a.scanAdopt(acct)
	case "ondemand-adopt":
		return a.adoptAndSwitch(acct)
	case "ondemand-fresh":
		// Switch to virtual files WITHOUT keeping the local copies. The UI
		// confirms the deletion (with local-only counts) before sending this.
		return a.startFresh(acct, config.ModeOnDemand)
	case "ondemand-cancel":
		a.cancelAdopt(acct)
		return ""
	case "live-scan":
		return a.scanRevert(acct)
	case "live-revert":
		return a.revertAndSwitch(acct)
	case "live-fresh":
		return a.startFresh(acct, config.ModeLive)
	case "revert-cancel":
		a.cancelJob(acct, jobRevert)
		return ""
	case config.ModeLive, config.ModeOnDemand:
		return a.switchMode(acct, cmd)
	}
	slog.Warn("unknown file availability command", "cmd", cmd)
	return "Unknown file availability setting."
}

// switchMode changes one account's mode with nothing to convert or clear.
func (a *App) switchMode(acct, mode string) string {
	// Going back to live is also how a running conversion is cancelled.
	job, msg := a.beginJob(acct, jobSwitch, nil, mode == config.ModeLive)
	if msg != "" {
		return msg
	}
	defer a.endJob(job)
	if prev, err := a.modeOf(acct); err == nil && prev != config.ModeOnDemand {
		clearAdoptResume(acct) // a plan from an earlier spell describes other files
	}
	return a.applyMode(acct, mode, false)
}

// modeSteps are the parts of a switch that reach Windows, an engine or the
// screen, so that a test can record them instead.
type modeSteps struct {
	supported      func() bool
	otherApp       func(dir string) string // another sync app connected to it, or ""
	stopFolders    func(eng *agent.Engine) bool
	resetBaselines func(eng *agent.Engine, dir string) error
	disconnect     func(id string) // the registration stays
	unmount        func(id string) // for good: Windows strips the cloud state
	// Giving up a root after a switch to live files (stillvirtual.go).
	registered  func(root string) bool
	unregister  func(root string)
	convertBack func(ctx context.Context, id, root string, progress func(done, total int)) error
	stopEngine  func(id string, shown bool)
	startEngine func(id string, shown bool, prev *agent.Engine)
	mount       func(eng *agent.Engine) // an account on virtual files whose engine runs
	clearDir    func(dir string) error
	settled     func(id, mode string, before map[string]string, rootChanged bool)
	// For the flows that restart everything around a switch (signinagain.go).
	start     func()
	hasSecret func(id string) bool
}

func (a *App) steps() modeSteps {
	if a.testSteps != nil {
		return *a.testSteps
	}
	return modeSteps{
		supported:      cfapi.Supported,
		otherApp:       cfapi.OtherApp,
		stopFolders:    func(eng *agent.Engine) bool { return eng.StopFolders(stopFoldersTimeout) },
		resetBaselines: resetPairStatesUnder,
		disconnect:     a.unmountAccount,
		unmount: func(id string) {
			a.unmountOnDemandFor(id)
			a.unregisterRecordedRoot(id) // and one it wasn't mounting
		},
		registered: cfapi.ShellSyncRootRegistered,
		unregister: func(root string) {
			cfapi.UnregisterShellSyncRoot(root)
			_ = cfapi.UnregisterSyncRoot(root)
		},
		convertBack: a.convertBack,
		stopEngine: func(id string, shown bool) {
			if shown {
				a.stopShown()
			} else {
				a.stopSecondary(id)
			}
		},
		startEngine: func(id string, shown bool, prev *agent.Engine) {
			if shown {
				a.startFrom(a.ctx, prev)
				return
			}
			if d, st, ok := accountsAndDirs(); ok {
				if ac, found := st.Find(id); found {
					a.startSecondary(a.ctx, d, ac, prev)
				}
			}
		},
		mount: func(eng *agent.Engine) {
			if a.isShown(eng) {
				a.mountAccountOnDemand()
			} else {
				a.mountSecondaryOnDemand(eng)
			}
		},
		clearDir: deleteDirContents,
		settled:  a.modeSettled,
		start:    func() { a.start(a.ctx) },
		hasSecret: func(id string) bool {
			_, err := account.LoadSecret(id)
			return err == nil
		},
	}
}

// applyMode switches one account to mode and restarts that account under it.
// With clear, its folder is emptied and its folder setup forgotten on the way
// ("start fresh"). Returns "" or a message for the user. The caller holds the
// account's job.
//
// Everything that can refuse the switch comes first, with nothing changed. The
// account's gate is then closed and its passes waited for, so no pass can read
// what happens next as the user deleting files. The mode is saved before the
// folders change for a plain switch: cut short at any point after that, the
// next start finishes it (readyFolders).
func (a *App) applyMode(acct, mode string, clear bool) string {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	step := a.steps()
	if a.policyNow().SyncMode != "" {
		return msgModeManaged
	}
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	if mode == config.ModeOnDemand && !step.supported() {
		return msgNotSupported
	}
	d, st, ok := accountsAndDirs()
	if !ok {
		return msgUnreadable
	}
	ad := d.WithAccount(acct)
	prevMode, merr := ad.AccountSyncMode()
	state, serr := ad.LoadAccountState()
	pairs, perr := ad.LoadPairs()
	if err := errors.Join(merr, serr, perr); err != nil {
		slog.Warn("mode switch: account settings unreadable", "account", acct, "err", err)
		return msgUnreadable
	}
	root, _ := a.mountOf(acct)
	dir := a.baseDirOf(eng)
	if mode == config.ModeLive && root != "" {
		dir = root
	}
	// The folder it still has to give up can only be mounted again, not left
	// behind for another one with virtual files in it.
	if mode == config.ModeOnDemand && prevMode == config.ModeLive && state.OnDemandRoot != "" && !strings.EqualFold(filepath.Clean(dir), filepath.Clean(state.OnDemandRoot)) {
		_, why := a.stillVirtual(acct)
		return "This account can't change to virtual files in " + dir + " yet. " + why
	}
	mine := append(append([]config.SyncPair{}, pairs...), state.RememberedPairs...)
	if msg := a.switchClash(d, st, acct, mode, dir, mine, clear); msg != "" {
		return msg
	}

	slog.Info("mode switch: stopping this account's folders", "account", acct, "from", prevMode, "to", mode, "clear", clear)
	release := a.holdAccount(acct)
	defer release()
	resume := func() { // nothing has changed yet: let the folders carry on
		release()
		_ = eng.ReloadPairs()
	}
	if !step.stopFolders(eng) {
		resume()
		return "A sync is still finishing. Nothing has been changed. Try again in a minute."
	}
	if clear {
		// Baselines go first: an empty folder against a surviving baseline
		// reads as "the user deleted everything".
		if err := step.resetBaselines(eng, dir); err != nil {
			resume()
			return "Couldn't reset the sync state: " + err.Error()
		}
	}

	shown := a.isShown(eng)
	before := a.mountedRoots()
	hadRoot := root != "" || state.OnDemandRoot != ""
	warning := ""
	if mode == config.ModeOnDemand {
		slog.Info("mode switch: disconnecting this account (registration kept)", "account", acct)
		step.disconnect(acct)
		step.stopEngine(acct, shown)
		if clear {
			if err := step.clearDir(dir); err != nil {
				// Baselines are gone, so what is left is compared by content
				// and what was removed comes back.
				release()
				step.startEngine(acct, shown, eng)
				return "Couldn't clear the folder: " + err.Error()
			}
			if err := forgetFolderSetup(ad); err != nil {
				release()
				step.startEngine(acct, shown, eng)
				return "Couldn't clear the folder setup: " + err.Error()
			}
		}
		if err := ad.UpdateAccountState(func(s *config.AccountState) {
			s.SyncMode, s.OnDemandRoot = mode, dir
			if s.BaseDir == "" {
				s.BaseDir = dir
			}
		}); err != nil {
			release()
			step.startEngine(acct, shown, eng)
			return "Couldn't save the setting: " + err.Error()
		}
	} else {
		if err := a.markLeavingVirtual(acct); err != nil {
			resume()
			return "Couldn't save the setting: " + err.Error()
		}
		// The root stays recorded, and with it the folders in it stay held,
		// until it holds no virtual files and is unregistered. The restart
		// below sees to that (finishLeavingVirtual).
		if err := ad.UpdateAccountState(func(s *config.AccountState) {
			s.SyncMode = mode
			if root != "" {
				s.OnDemandRoot = root
			}
		}); err != nil {
			resume()
			return "Couldn't save the setting: " + err.Error()
		}
		clearAdoptResume(acct) // nothing is converted now, so nothing is owed
		if hadRoot && clear {
			slog.Info("mode switch: unmounting this account's root", "account", acct)
			step.unmount(acct)
		} else if hadRoot {
			step.disconnect(acct)
		}
		step.stopEngine(acct, shown)
		if clear {
			// After the unmount: the setup is forgotten first, so that whatever
			// happens to the delete, nothing syncs what is left of the folder.
			if err := forgetFolderSetup(ad); err != nil {
				warning = "Couldn't clear the folder setup: " + err.Error()
			} else if err := step.clearDir(dir); err != nil {
				warning = "Switched to live files, but the folder couldn't be cleared: " + err.Error()
			}
		}
	}
	release()

	slog.Info("mode switch: starting this account again", "account", acct, "shown", shown)
	step.startEngine(acct, shown, eng)
	// Going live the root goes later, and Explorer's restart is offered then.
	rootChanged := !hadRoot
	if mode == config.ModeLive {
		rootChanged = hadRoot && clear
	}
	step.settled(acct, mode, before, rootChanged)
	if _, err := a.acctEngine(acct); err != nil {
		return "The setting is saved, but syncing couldn't restart. Check the logs."
	}
	// A failed mount must not read as success. The most common cause is another
	// sync provider still owning the folder (Windows allows one per folder).
	if mode == config.ModeOnDemand && !a.accountMounted(acct) {
		if why := a.mountRefusal(acct); why != "" {
			return why
		}
		return "Couldn't take over the folder for virtual files. If another sync app (like the official Nextcloud client or OneDrive) is still syncing this folder, sign out of it or uninstall it first, then switch again."
	}
	return warning
}

// otherAppMessage says that another sync app has the folder.
func otherAppMessage(name string) string {
	return "Another sync app (" + name + ") is using this folder, and Windows allows only one at a time. Close it or sign out of it, then try again."
}

// switchClash says why an account can't switch to mode because of another
// account's folders, each judged by its own mode, or another sync app, or "".
// Windows allows no sync root inside another, and two accounts must never sync
// one folder.
func (a *App) switchClash(d config.Dirs, st account.Store, acct, mode, dir string, pairs []config.SyncPair, clear bool) string {
	if clear {
		if err := clearable(dir); err != nil {
			return "Couldn't clear the folder: " + err.Error()
		}
		if msg := folderClash(dir, otherAccountFolders(d, st, acct)); msg != "" {
			return "The folder can't be cleared. " + msg
		}
	}
	active := activeAccountFolders(d, st, acct, a.modeOf)
	if mode == config.ModeOnDemand {
		if msg := folderClash(dir, active); msg != "" {
			return msg
		}
		if name := a.steps().otherApp(dir); name != "" {
			return otherAppMessage(name)
		}
		return ""
	}
	if clear {
		return "" // its folder setup is forgotten, so nothing comes back
	}
	for _, p := range pairs {
		if msg := folderClash(p.LocalDir, active); msg != "" {
			return msg
		}
	}
	return ""
}

// modeSettled is what follows a switch: tidy this account's old root, let
// folders of other accounts that were held back by it start, and bring the
// Explorer side up to date.
func (a *App) modeSettled(id, mode string, before map[string]string, rootChanged bool) {
	if mode == config.ModeOnDemand {
		a.unregisterAbandonedRoots(id, before)
	}
	a.regateAll()
	if id != a.shownID() || mode == config.ModeLive {
		a.syncSidebar() // starting the shown account has just done it, bar a root given up since
	}
	a.rebuildTrayMenu()
	if mode == config.ModeLive {
		a.maybeOfferBadges()
	}
	// A registered (or just-unregistered) sync root only reaches Explorer at
	// process start, verified live 2026-08-22: a fresh window in the old
	// Explorer process never gains the Status column. Offered only when this
	// switch changed the account's root, so a first setup as live, where no
	// root ever existed, doesn't toast for nothing.
	if rootChanged {
		a.offerExplorerRestart()
	}
	a.emit("account")
}

// forgetFolderSetup drops an account's folder setup, the pairs put away for a
// later switch back included: "start fresh" means the user picks again.
func forgetFolderSetup(ad config.Dirs) error {
	return errors.Join(
		ad.SavePairs(nil),
		ad.UpdateAccountState(func(s *config.AccountState) { s.RememberedPairs = nil }),
		ad.UpdateGuardState(func(g config.GuardStates) {
			for k := range g {
				delete(g, k)
			}
		}),
	)
}

// recordShownMode keeps the app-wide setting in step with the shown account
// for older versions, which know no other (config.RecordShownSyncMode). It is
// also the migration: every account without a mode of its own gets one first.
func (a *App) recordShownMode(id string) {
	d, st, ok := accountsAndDirs()
	if !ok {
		return
	}
	ids := make([]string, 0, len(st.Accounts))
	for _, ac := range st.Accounts {
		ids = append(ids, ac.ID)
	}
	if err := d.RecordShownSyncMode(id, ids); err != nil {
		slog.Warn("could not store each account's file availability; trying again next start", "err", err)
	}
}

// startLocked is start for a caller outside the switch flows.
func (a *App) startLocked(ctx context.Context) {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	a.start(ctx)
}

// dropStatusRoot removes a leftover status-only registration from a live
// folder (see cleanupStatusRoots). Unregistering strips the cloud state of
// whatever root is there, so it never touches a folder that is, or is about to
// be, someone's virtual-files root: this account's own, a mounted one, or any
// folder another account uses.
func (a *App) dropStatusRoot(eng *agent.Engine, dir string) {
	if root := eng.OnDemandRoot(); root != "" && pathWithin(dir, root) {
		return
	}
	var keep []string
	for m := range a.mounts() {
		keep = append(keep, m)
	}
	d, st, ok := accountsAndDirs()
	if !ok {
		return
	}
	for _, o := range otherAccountFolders(d, st, eng.Account.ID) {
		keep = append(keep, o.Dir)
	}
	if sameFolderAsAny(dir, keep) {
		return
	}
	eng.DisableStatusIcons(dir)
}

// accountName is how a message names an account.
func accountName(id string) string {
	if _, st, ok := accountsAndDirs(); ok {
		if ac, found := st.Find(id); found {
			return accountLabel(ac)
		}
	}
	return id
}

// forAccount prefixes a notification with the account's name when there is
// more than one it could be about.
func forAccount(id, msg string) string {
	if accountCount() > 1 {
		return fmt.Sprintf("%s: %s", accountName(id), msg)
	}
	return msg
}
