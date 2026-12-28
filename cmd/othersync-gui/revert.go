package main

// Leaving virtual files (VFS -> live): the mirror of adopt.go's flow. Scan is
// instant and local (placeholder attributes only), the confirm dialog forecasts
// the work (files converted in place, online-only stubs re-downloaded by live
// sync, except those under ignored paths or outside every sync folder, which
// live sync never fetches), and
// the revert runs on a goroutine with a progress overlay. Ordering
// constraint, mirroring adopt's: the watcher is closed FIRST (its job is
// pushing local changes to the server — it must not see the stub deletes), the
// revert runs while the sync root is STILL registered (CfRevertPlaceholder
// needs it), and only then does the normal live switch tear the mount down and
// restore the remembered sync pairs.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"time"

	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/brand"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/notify"
	"github.com/otherworld-dev/othersync/internal/vfs"
)

type revertSummary struct {
	Hydrated      int    `json:"hydrated"`      // converted back in place
	Dehydrated    int    `json:"dehydrated"`    // deleted; live sync re-downloads
	Ignored       int    `json:"ignored"`       // deleted; ignored by live sync, so stays on the server only
	Unsynced      int    `json:"unsynced"`      // deleted; no sync folder covers it, so stays on the server only
	DownloadBytes int64  `json:"downloadBytes"` // cost of the re-download
	Unopened      int    `json:"unopened"`      // folders never opened here, so not in the counts above, that live sync downloads
	UnopenedBytes int64  `json:"unopenedBytes"` // at most this much is in them; -1 = not known
	Folders       int    `json:"folders"`       // sync folders the switch restores; 0 = nothing syncs afterwards
	Dir           string `json:"dir"`
	Error         string `json:"error,omitempty"`
}

// revertFate says what live sync will do with each online-only stub under dir
// once the switch restores the remembered sync folders. rel is relative to
// dir, forward slashes.
//
// A stub outside every remembered folder is unsynced: nothing syncs that path,
// whatever the ignore rules say, and with no remembered folder at all that is
// every stub (Deck #948). Inside a folder, the stub is ignored when the global
// rules or that folder's own excludes skip it, matched against the
// folder-relative path the way the engine's ignoreFor does (Deck #512), and
// downloads otherwise.
func revertFate(dir string, global []string, remembered []config.SyncPair) func(rel string) vfs.StubFate {
	type scoped struct {
		local string
		ig    *engine.Ignore
	}
	pairs := make([]scoped, 0, len(remembered))
	for _, p := range remembered {
		pairs = append(pairs, scoped{filepath.Clean(p.LocalDir),
			engine.NewIgnore(append(append([]string{}, global...), p.Excludes...))})
	}
	return func(rel string) vfs.StubFate {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		for _, p := range pairs {
			if !pathWithin(abs, p.local) {
				continue
			}
			if r, err := filepath.Rel(p.local, abs); err == nil && p.ig.Match(filepath.ToSlash(r)) {
				return vfs.StubIgnored
			}
			return vfs.StubDownloads
		}
		return vfs.StubUnsynced
	}
}

// revertStubFate builds revertFate for eng's account.
func revertStubFate(eng *agent.Engine, dir string) func(rel string) vfs.StubFate {
	global, _ := eng.GlobalIgnore()
	return revertFate(dir, global, eng.RememberedPairs())
}

// unopenedDownloads picks the never-opened folders live sync will download after
// the switch, each named by what syncs: the folder, or the sync folders inside
// it when only those do.
func unopenedDownloads(dir string, unopened []string, fate func(string) vfs.StubFate, remembered []config.SyncPair) []string {
	var out []string
	for _, rel := range unopened {
		switch fate(rel) {
		case vfs.StubDownloads:
			out = append(out, rel)
		case vfs.StubUnsynced:
			for _, p := range remembered {
				if !pathWithin(p.LocalDir, filepath.Join(dir, filepath.FromSlash(rel))) {
					continue
				}
				if r, err := filepath.Rel(dir, p.LocalDir); err == nil {
					out = append(out, filepath.ToSlash(r))
				}
			}
		}
	}
	return out
}

// Limits for asking the server how big the never-opened folders are. The
// question waits for it, and the server mustn't be swamped to answer it.
const (
	unopenedListings = 20
	unopenedWait     = 8 * time.Second
)

// unopenedBytes adds up what the server says is in folders, listing each parent
// once. -1 when it can't say for all of them: part of the total would read as
// all of it.
func unopenedBytes(ctx context.Context, folders []string, sizes func(ctx context.Context, parent string) (map[string]int64, error)) int64 {
	byParent := map[string][]string{}
	for _, f := range folders {
		p := path.Dir(f)
		if p == "." {
			p = ""
		}
		byParent[p] = append(byParent[p], f)
	}
	if len(byParent) > unopenedListings {
		return -1
	}
	ctx, cancel := context.WithTimeout(ctx, unopenedWait)
	defer cancel()
	var total int64
	for parent, fs := range byParent {
		got, err := sizes(ctx, parent)
		if err != nil {
			slog.Warn("could not get the size of folders not opened yet", "err", err)
			return -1
		}
		for _, f := range fs {
			size, ok := got[f]
			if !ok {
				return -1
			}
			total += size
		}
	}
	return total
}

// revertDoneToast is the completion toast. It only says the sync folders came
// back when there are some: after a "Start fresh" there are none, and nothing
// syncs until the user adds one (Deck #948).
func revertDoneToast(reverted, folders int) string {
	if folders == 0 {
		return fmt.Sprintf("Back to normal files. %s converted in place. No sync folder is set up yet, so add one in Settings to start syncing.",
			thousands(reverted))
	}
	return fmt.Sprintf("Back to normal files — %s converted in place; sync folders restored.",
		thousands(reverted))
}

func revertError(msg string) string {
	b, _ := json.Marshal(revertSummary{Error: msg})
	return string(b)
}

// scanRevert classifies an account's mounted placeholders. Read-only, and
// instant even on huge trees; only the size of folders nobody has opened yet
// comes from the server.
func (a *App) scanRevert(acct string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return revertError(err.Error())
	}
	dir, m := a.mountOf(acct)
	if m == nil {
		// Nothing mounted: a plain switch is all that's needed.
		return revertError("")
	}
	job, msg := a.beginJob(acct, jobScan, nil, false)
	if msg != "" {
		return revertError(msg)
	}
	defer a.endJob(job)
	fate := revertStubFate(eng, dir)
	plan, err := vfs.ScanRevert(dir, fate)
	if err != nil {
		slog.Warn("revert scan", "dir", dir, "err", err)
		return revertError("Couldn't read the folder: " + err.Error())
	}
	remembered := eng.RememberedPairs()
	folders := len(remembered)
	var unopened []string
	for _, rel := range unopenedDownloads(dir, plan.Unopened, fate, remembered) {
		unopened = append(unopened, joinRemote(m.remoteRoot, rel))
	}
	size := unopenedBytes(a.ctx, unopened, eng.FolderSizes)
	slog.Info("revert scan", "hydrated", len(plan.Hydrated), "dehydrated", len(plan.Dehydrated),
		"ignored", len(plan.Ignored), "unsynced", len(plan.Unsynced),
		"downloadBytes", plan.DownloadBytes, "unopened", len(unopened), "unopenedBytes", size, "folders", folders, "dir", dir)
	b, _ := json.Marshal(revertSummary{
		Hydrated:      len(plan.Hydrated),
		Dehydrated:    len(plan.Dehydrated),
		Ignored:       len(plan.Ignored),
		Unsynced:      len(plan.Unsynced),
		DownloadBytes: plan.DownloadBytes,
		Unopened:      len(unopened),
		UnopenedBytes: size,
		Folders:       folders,
		Dir:           dir,
	})
	return string(b)
}

// revertAndSwitch runs the confirmed revert in the background, then completes
// the account's switch to live. Returns immediately; progress rides its job.
func (a *App) revertAndSwitch(acct string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	ctx, cancel := context.WithCancel(a.ctx)
	job, msg := a.beginJob(acct, jobRevert, cancel, true)
	if msg != "" {
		cancel()
		return msg
	}
	dir, m := a.mountOf(acct)
	if m == nil {
		// Nothing to revert: plain switch.
		defer cancel()
		defer a.endJob(job)
		return a.applyMode(acct, config.ModeLive, false)
	}
	stop := func(msg string) string { a.endJob(job); cancel(); return msg }
	// What would refuse the switch at the end refuses it here, before an hour
	// of converting.
	d, st, ok := accountsAndDirs()
	if !ok {
		return stop(msgUnreadable)
	}
	if msg := a.switchClash(d, st, acct, config.ModeLive, dir, eng.RememberedPairs(), false); msg != "" {
		return stop(msg)
	}
	// Mark BEFORE anything changes: the first live pass must not read an
	// unpopulated folder as a user deletion (Deck #571).
	if err := a.markLeavingVirtual(acct); err != nil {
		return stop(msgUnreadable)
	}
	a.stopConvert(m) // the uploads of a conversion may still be running
	// Unmounting, for whatever reason, stops the revert.
	a.setConvertCancel(m, cancel)
	// The watcher must not see the revert's stub deletes as user deletes — and
	// closing it FIRST also stops reconcile creating new placeholders, which is
	// why the pass re-scans below: the dialog's plan goes stale within minutes
	// on a live mount (reconcile pulled ~1.8k new stubs while one sat open).
	if w := a.watcherOf(m); w != nil {
		w.Close()
		a.setWatcher(m, nil)
	}
	slog.Info("leaving virtual files: reverting placeholders in the background", "account", acct, "dir", dir)
	go func() {
		defer cancel()
		defer a.endJob(job)
		a.runRevert(ctx, job, eng, acct, dir)
	}()
	return ""
}

func (a *App) runRevert(ctx context.Context, job *switchJob, eng *agent.Engine, acct, dir string) {
	// Fresh plan, taken AFTER the watcher stopped: complete by construction.
	// The dialog's numbers were a forecast; this is the real work list.
	plan, err := vfs.ScanRevert(dir, revertStubFate(eng, dir))
	if err != nil {
		slog.Warn("revert rescan failed; remounting", "dir", dir, "err", err)
		a.backToVirtual(acct)
		a.revertStopped(job)
		return
	}
	job.total.Store(int64(plan.Total()))
	res := plan.Run(ctx, dir, func(done, _ int) { job.done.Store(int64(done)) })
	cancelled := ctx.Err() != nil
	slog.Info("revert finished", "account", acct, "reverted", res.Reverted, "stubsDeleted", res.Deleted,
		"failed", res.Failed, "cancelled", cancelled)
	if cancelled {
		// Put virtual files back together: remount so the remaining
		// placeholders keep working. Already-reverted files re-adopt on a
		// future switch — nothing is lost either way.
		a.backToVirtual(acct)
		a.revertStopped(job)
		return
	}
	if msg := a.applyMode(acct, config.ModeLive, false); msg != "" {
		// Surface it: the user asked for live and didn't get it.
		slog.Warn("switch to live after revert", "account", acct, "err", msg)
		a.toastAccount(forAccount(acct, msg))
		if mode, err := a.modeOf(acct); err == nil && mode == config.ModeOnDemand {
			a.backToVirtual(acct) // its watcher is closed: don't leave it half on
		}
	} else if a.NotificationsEnabled() {
		// Explicit completion: the click was minutes ago on a big account. The
		// switch has restored the remembered folders by now, so count what is
		// really there.
		folders := 0
		if eng, err := a.acctEngine(acct); err == nil {
			pairs, _ := eng.Pairs()
			folders = len(pairs)
		}
		notify.Toast(brand.Current.Name, forAccount(acct, revertDoneToast(res.Reverted, folders)), "")
	}
	a.emit("activity")
}

// revertStopped tells the user their switch to live files didn't happen. The
// shown account losing its sign-in restarts every account, which stops another
// one's switch part way.
func (a *App) revertStopped(job *switchJob) {
	if !a.stopIsNews(job) {
		return
	}
	slog.Warn("switch to live files stopped before it finished", "account", job.acct)
	a.toastAccount(forAccount(job.acct, msgRevertStopped))
}

// stopIsNews: the user hasn't cancelled the job themselves or closed the app.
func (a *App) stopIsNews(job *switchJob) bool { return !job.asked.Load() && !a.closing.Load() }

const msgRevertStopped = "The switch to live files stopped before it finished, so this account is still on virtual files. No files were lost. You can switch again in Settings."

// backToVirtual remounts an account whose revert stopped part way. Not while
// the app is closing: its root is being disconnected, and the next start mounts
// it again since its mode never changed.
func (a *App) backToVirtual(acct string) {
	if a.closing.Load() {
		return
	}
	if msg := a.applyMode(acct, config.ModeOnDemand, false); msg != "" {
		slog.Warn("could not mount the virtual files again", "account", acct, "err", msg)
	}
	a.emit("activity")
}
