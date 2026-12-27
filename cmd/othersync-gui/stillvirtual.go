package main

// The last step of leaving virtual files. Once an account is live its
// virtual-files root still has to be given up: every virtual file in it turned
// back or removed, and only then the root unregistered. Live sync over a folder
// with online-only files in it, or over a root Windows still guards, can read
// them as files the user changed or deleted. So:
//
//   - the root stays recorded (AccountState.OnDemandRoot) until that is done,
//     and while it is, holdFolder keeps every folder in or around it from
//     syncing, with a reason the user is shown;
//   - a background job does it after the switch, and again at each start if it
//     was cut short;
//   - when only an admin policy makes the account live, nothing is converted by
//     itself: the user's own choice was virtual files, so they are asked.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/vfs"
)

// stillVirtual is asked about an account on live files: the virtual-files root
// it hasn't given up yet, and why. An unreadable setup gives a reason and no
// root, which holds everything.
func (a *App) stillVirtual(id string) (root, why string) {
	d, err := config.Resolve()
	if err != nil {
		return "", msgUnreadableHeld
	}
	ad := d.WithAccount(id)
	s, serr := ad.LoadAccountState()
	own, oerr := ad.AccountSyncMode()
	if errors.Join(serr, oerr) != nil {
		return "", msgUnreadableHeld
	}
	if s.OnDemandRoot == "" {
		return "", ""
	}
	if j := a.jobOf(id); j != nil && j.kind == jobFinish {
		return s.OnDemandRoot, "The files here are being turned back into normal files. Syncing starts when that's done."
	}
	if own != config.ModeLive {
		return s.OnDemandRoot, "Your organisation has set this account to live files, but its folder still holds virtual files. Turn them into normal files to start syncing."
	}
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if why := a.finishFailed[id]; why != "" {
		return s.OnDemandRoot, why
	}
	return s.OnDemandRoot, "This folder still holds virtual files. Turn them into normal files to start syncing."
}

// liveHold is why an account on live files still has a root to give up, or "".
// While there is a reason, the folder it is about stays where it is.
func (a *App) liveHold(id string) string {
	if mode, err := a.modeOf(id); err != nil || mode != config.ModeLive {
		return ""
	}
	_, why := a.stillVirtual(id)
	return why
}

const (
	msgHeld       = "Not syncing yet"
	msgFinishing  = "Finishing the switch to live files…"
	msgNotSyncing = "Not syncing"
	msgFolderHeld = "A folder isn't syncing"
)

// notMounted is why an account on virtual files has no folder connected, or "".
// Until it has one nothing syncs and its online-only files can't be opened.
func (a *App) notMounted(id string) string {
	why := a.mountRefusal(id)
	if why == "" || a.accountMounted(id) {
		return ""
	}
	if mode, err := a.modeOf(id); err != nil || mode != config.ModeOnDemand {
		return ""
	}
	return why
}

// folderShared reports whether an account on live files has a folder that is
// held back because another account uses it (syncClashFor, asked once for all
// of its folders since the flyout wants to know every time it is drawn).
func (a *App) folderShared(id string) bool {
	if mode, err := a.modeOf(id); err != nil || mode != config.ModeLive {
		return false
	}
	d, st, ok := accountsAndDirs()
	if !ok || len(st.Accounts) < 2 {
		return false
	}
	pairs, _ := d.WithAccount(id).LoadPairs()
	if len(pairs) == 0 {
		return false
	}
	others := activeAccountFolders(d, st, id, a.modeOf)
	for _, p := range pairs {
		if folderClash(p.LocalDir, others) != "" {
			return true
		}
	}
	return false
}

// heldStatus is the status of an account that isn't syncing all it should: its
// folders wait for its old virtual-files root, or another account uses one of
// them. "" for any other. Its engine has nothing to do meanwhile and calls that
// "Up to date".
func (a *App) heldStatus(id string) string {
	if a.liveHold(id) == "" {
		switch {
		case a.notMounted(id) != "":
			return msgNotSyncing
		case a.folderShared(id):
			return msgFolderHeld
		}
		return ""
	}
	if j := a.jobOf(id); j != nil && j.kind == jobFinish {
		return msgFinishing
	}
	return msgHeld
}

const msgUnreadableHeld = "This account's settings couldn't be read, so its folders are held back."

// leftVirtualRoots lists the roots that accounts on live files, other than
// exclude, still have to give up: nobody else may sync those either.
func (a *App) leftVirtualRoots(d config.Dirs, st account.Store, exclude string) []accountFolder {
	var l folderList
	for _, ac := range st.Accounts {
		if ac.ID == exclude {
			continue
		}
		if mode, err := a.modeOf(ac.ID); err != nil || mode != config.ModeLive {
			continue // counted with what it mounts
		}
		if s, err := d.WithAccount(ac.ID).LoadAccountState(); err == nil {
			l.add(accountLabel(ac), s.OnDemandRoot)
		}
	}
	return l.out
}

// finishLive is the button on the account's page: turn what is left into
// normal files. Under a policy this is also where the user agrees to it, so
// live becomes the account's own choice.
func (a *App) finishLive(id string) string {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if _, err := a.acctEngine(id); err != nil {
		return err.Error()
	}
	if mode, err := a.modeOf(id); err != nil || mode != config.ModeLive {
		return "This account isn't set to live files."
	}
	if a.jobOf(id) != nil {
		return "This account's file availability is already being changed. Wait for that to finish first."
	}
	d, err := config.Resolve()
	if err == nil {
		err = d.WithAccount(id).SetAccountSyncMode(config.ModeLive)
	}
	if err != nil {
		return "Couldn't save the setting: " + err.Error()
	}
	a.finishLeavingVirtual(id)
	return ""
}

// finishLeavingVirtual starts giving up the root of an account that is now
// live, if it still has one. The caller holds engineMu.
func (a *App) finishLeavingVirtual(id string) {
	root, why := a.stillVirtual(id)
	if root == "" {
		return
	}
	d, err := config.Resolve()
	if err != nil {
		return
	}
	if own, err := d.WithAccount(id).AccountSyncMode(); err != nil || own != config.ModeLive {
		slog.Warn("live files by policy, but the folder still holds virtual files; waiting for the user", "account", id, "root", root)
		a.toastAccount(forAccount(id, why))
		return
	}
	if j := a.jobOf(id); j != nil && j.kind == jobFinish {
		return // the app's engines restarted meanwhile; it carries on
	}
	ctx, cancel := context.WithCancel(a.ctx)
	job := a.takeOverJob(id, jobFinish, cancel, true)
	slog.Info("giving up the virtual-files root", "account", id, "root", root)
	go func() {
		defer cancel()
		err := a.giveUpRoot(ctx, job, id, root)
		if ctx.Err() != nil {
			err = nil // signed out or closing; the next start picks it up
		}
		a.switchMu.Lock()
		if a.finishFailed == nil {
			a.finishFailed = map[string]string{}
		}
		delete(a.finishFailed, id)
		if err != nil {
			a.finishFailed[id] = "This folder still holds virtual files. " + err.Error()
		}
		a.switchMu.Unlock()
		a.endJob(job)
		if err != nil {
			slog.Warn("could not give up the virtual-files root; its folders stay held", "account", id, "root", root, "err", err)
			a.toastAccount(forAccount(id, root+" isn't syncing yet. "+err.Error()))
		}
		a.emit("account")
	}()
}

// stopFinish stops an account's finishing job and waits until it has let go of
// the folder, which it may be about to register again. False if it didn't in
// time: the root must then be left as it is. The caller holds engineMu.
func (a *App) stopFinish(id string) bool {
	j := a.jobOf(id)
	if j == nil || j.kind != jobFinish {
		return true
	}
	j.cancel()
	select {
	case <-j.ended:
		return true
	case <-time.After(stopFoldersTimeout):
		return false
	}
}

const msgStillFinishing = "This account's files are still being turned back into normal files. Try again in a minute."

// giveUpRoot turns what is left in root into normal files, unregisters it, and
// only then forgets it, which lets its folders sync. Every error is a sentence
// for the user and leaves the folders held.
func (a *App) giveUpRoot(ctx context.Context, job *switchJob, id, root string) error {
	unreadable := errors.New("This account's settings couldn't be read. Try again.")
	d, st, ok := accountsAndDirs()
	if !ok {
		return unreadable
	}
	if _, ok := claimedFoldersStrict(d, st); !ok {
		return unreadable // can't tell whether another account syncs it
	}
	if o, found := overlapping(root, activeAccountFolders(d, st, id, a.modeOf)); found {
		return fmt.Errorf("Your %s account uses %s, which overlaps it. Remove that folder from that account first (keep its files), or choose another one there, then try again.", o.Account, o.Dir)
	}
	if err := a.markLeavingVirtual(id); err != nil {
		return unreadable
	}
	step := a.steps()
	if err := step.convertBack(ctx, id, root, func(done, total int) {
		job.done.Store(int64(done))
		job.total.Store(int64(total))
	}); err != nil {
		return err
	}

	// Whoever stops this job holds the lock and waits for it to end, so it must
	// not wait for the lock in turn.
	for !a.engineMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer a.engineMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Anything may have been switched or restarted since.
	mode, merr := a.modeOf(id)
	ad := d.WithAccount(id)
	s, serr := ad.LoadAccountState()
	if errors.Join(merr, serr) != nil {
		return unreadable
	}
	if mode != config.ModeLive || a.accountMounted(id) || s.OnDemandRoot != root {
		return nil
	}
	was := step.registered(root)
	step.unregister(root)
	if step.registered(root) {
		return errors.New("Windows didn't let go of the folder. Restart your PC and try again.")
	}
	if err := ad.UpdateAccountState(func(s *config.AccountState) { s.OnDemandRoot = "" }); err != nil {
		return unreadable
	}
	slog.Info("virtual-files root given up; its folders may sync", "account", id, "root", root)
	step.settled(id, mode, nil, was)
	return nil
}

// convertBack makes sure no virtual file is left in root. It connects to the
// folder first unless there is clearly nothing to do: Windows only turns files
// back, or lists a folder nobody has opened yet, for a connected provider. Such
// a folder is answered as empty here, and live sync then downloads what it
// holds (markLeavingVirtual).
func (a *App) convertBack(ctx context.Context, id, root string, progress func(done, total int)) error {
	if _, err := os.Stat(root); os.IsNotExist(err) {
		if isDir(filepath.VolumeName(root) + string(filepath.Separator)) {
			return nil // deleted, and any virtual files with it
		}
		return errors.New("The folder isn't there. Connect the drive it is on and try again.")
	}
	plan, err := vfs.ScanRevert(root, nil)
	if err == nil && len(plan.Left()) == 0 && !cfapi.ShellSyncRootRegistered(root) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err() // the scan can take a while; don't register it again now
	}
	exe, _ := os.Executable()
	key, err := cfapi.MountStream(root, sidebarLabelFor(account.Account{ID: id}), exe,
		func(context.Context, []byte, int64, int64) (io.ReadCloser, error) {
			return nil, errors.New("the folder is going back to normal files")
		},
		// Never nil: that means "couldn't list" and leaves the caller waiting.
		func(string) []cfapi.PlaceholderInfo { return []cfapi.PlaceholderInfo{} })
	if err != nil {
		slog.Warn("could not connect to the folder to turn its files back", "root", root, "err", err)
		return errors.New("Windows couldn't open it as a virtual folder. If another sync app uses it, stop that first, then try again.")
	}
	defer cfapi.Disconnect(root, key)
	// Registering it again made Windows ask for its listing afresh. Without
	// this nobody can open the folder if a file below stops the conversion.
	if err := cfapi.MarkDirPopulated(root); err != nil {
		slog.Warn("could not mark the folder as listed", "root", root, "err", err)
	}
	// Twice, since a file opened during the first pass is skipped by it.
	for pass := 0; pass < 2; pass++ {
		if plan, err = vfs.ScanRevert(root, nil); err != nil || plan.Total() == 0 {
			break
		}
		res := plan.Run(ctx, root, progress)
		slog.Info("turned the rest of a virtual folder back", "root", root, "reverted", res.Reverted, "stubsDeleted", res.Deleted, "skipped", res.Skipped, "failed", res.Failed)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err == nil {
		plan, err = vfs.ScanRevert(root, nil)
	}
	if err != nil {
		slog.Warn("could not read the virtual folder", "root", root, "err", err)
		return errors.New("The folder couldn't be read. Try again.")
	}
	if left := plan.Left(); len(left) > 0 {
		return errors.New(leftMessage(left))
	}
	return nil
}

// leftMessage says what couldn't be turned back, naming the first two.
func leftMessage(left []string) string {
	names := left[0]
	switch n := len(left); {
	case n == 2:
		names += " and " + left[1]
	case n > 2:
		names += ", " + left[1] + " and " + thousands(n-2) + " more"
	}
	return "These couldn't be changed: " + names + ". Close any programs using them and try again."
}
