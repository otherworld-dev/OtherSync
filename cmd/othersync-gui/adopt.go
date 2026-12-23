package main

// Adopting an existing folder when switching to on-demand (virtual files).
//
// Mounting a cloud sync root over a folder that already holds files leaves those
// files outside the placeholder system, so they get no pin state and can go
// stale unnoticed. This drives internal/vfs's staged adopt: a read-only scan
// that produces a summary for the user, then — only on confirmation — the local
// mutations (vfs.Plan.Apply) run INSIDE the mount sequence, after the sync root
// is registered but before its write-back watcher starts, and the uploads
// (vfs.UploadPending) run in the background afterwards. The ordering is a
// correctness constraint, not a preference: a watcher that sees adopt's stub
// deletes or conflict renames pushes them to the server as user actions.
//
// Design: the VFS adopt-existing-folder spec (2026-07-26).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/otherworld-dev/othersync/internal/atomicfile"
	"github.com/otherworld-dev/othersync/internal/brand"
	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/notify"
	"github.com/otherworld-dev/othersync/internal/vfs"
)

// adoptPending is a scan result pinned to the account and the folder it was
// computed for: the folder can change between scan and confirm, and a plan must
// never be applied to a different folder than the one it described.
type adoptPending struct {
	acct string
	plan vfs.Plan
	dir  string
}

// adoptSummary is what the confirmation dialog renders. Counts, not paths: the
// point is to convey scale and cost before the user commits.
type adoptSummary struct {
	Keep        int    `json:"keep"`        // already match the server, stay local
	Conflict    int    `json:"conflict"`    // differ; both versions kept
	Upload      int    `json:"upload"`      // not on the server yet
	Replace     int    `json:"replace"`     // another client's dead stubs
	UploadBytes int64  `json:"uploadBytes"` // total upload cost (incl. conflicted copies)
	Dir         string `json:"dir"`
	Error       string `json:"error,omitempty"`
}

func adoptError(msg string) string {
	b, _ := json.Marshal(adoptSummary{Error: msg})
	return string(b)
}

// scanAdopt classifies an account's folder against the server WITHOUT changing
// anything, and returns the summary as JSON. Safe to call repeatedly; the plan
// is held so a following "ondemand-adopt" acts on exactly what was shown.
func (a *App) scanAdopt(acct string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return adoptError(err.Error())
	}
	if !cfapi.Supported() {
		return adoptError(msgNotSupported)
	}
	dir := a.baseDirOf(eng)
	if dir == "" {
		return adoptError("No folder is configured yet.")
	}
	// Said before the scan rather than after minutes of it.
	if d, st, ok := accountsAndDirs(); ok {
		if msg := a.switchClash(d, st, acct, config.ModeOnDemand, dir, nil, false); msg != "" {
			return adoptError(msg)
		}
	}
	// The crawl can run for minutes on a big account, so it can be cancelled
	// ("ondemand-cancel" from the scanning overlay) and counts the folders it
	// has listed, which is the overlay's proof of life.
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	job, msg := a.beginJob(acct, jobScan, cancel, false)
	if msg != "" {
		return adoptError(msg)
	}
	defer a.endJob(job)
	// A folder that doesn't exist yet has nothing to adopt: say so straight
	// away (no server crawl), and the switch creates it. Scanning it failed with
	// "cannot find the file" and blocked the switch, from both setup and
	// Settings (Deck #985, found on a fresh Windows 10 PC).
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		a.setPendingAdopt(nil)
		b, _ := json.Marshal(adoptSummary{Dir: dir})
		return string(b)
	}
	// The sync ignore rules apply to the adopt too: ignored trees are excluded
	// from the crawl, the plan, and therefore the upload bucket.
	skip := eng.GlobalIgnoreMatcher()
	// Only the server folders holding local files are listed (Deck #1003):
	// the plan never looks at a server-only path, and those are populated
	// lazily by the cloud filter when Windows first opens them. A set-up into
	// an empty folder costs one listing instead of a whole-account crawl.
	listing, err := eng.RemoteTree(ctx, dir, "", skip, func(n int) { job.done.Store(int64(n)) })
	remote := listing.Entries
	if err != nil {
		// Nothing has changed either way — cancelled or unreachable, the user
		// simply stays on their current mode.
		if ctx.Err() != nil {
			slog.Info("adopt scan cancelled")
			return adoptError("Scan cancelled. Nothing has been changed.")
		}
		slog.Warn("adopt scan: remote tree", "err", err)
		return adoptError("Couldn't reach the server to check your files. Nothing has been changed.")
	}
	// Escaped names: the remote map's keys come back RAW (identities live in
	// that namespace), but classification must happen in LOCAL names — decode
	// the keys, and hand Scan the encoder so identities/upload targets carry
	// the server-side names. Where BOTH forms exist server-side (debris from
	// the pre-fix uploads), the escaped one wins: it's the name live sync uses.
	esc := eng.Escaper()
	if esc.Active() {
		decoded := make(map[string]engine.RemoteState, len(remote))
		for k, v := range remote {
			dk, wasEscaped := esc.Decode(k)
			if prev, dup := decoded[dk]; dup && !wasEscaped {
				_ = prev // literal duplicate of an escaped entry — keep the escaped one
				continue
			}
			decoded[dk] = v
		}
		remote = decoded
	}
	// Folders are never escaped, so the listing's Listed/Opaque sets are
	// already in local names.
	listing.Entries = remote
	plan, err := vfs.ScanView(dir, listing, skip, esc.Encode)
	if err != nil {
		slog.Warn("adopt scan", "dir", dir, "err", err)
		return adoptError("Couldn't read that folder: " + err.Error())
	}
	if plan.Deferred > 0 {
		// Files under a server folder the scan did not list: their server
		// state is unknown, so they stay plain files for reconcile to handle
		// once mounted, rather than being guessed at here.
		slog.Info("adopt scan: files left for reconcile (their server folder wasn't listed)", "count", plan.Deferred)
	}
	if ctx.Err() != nil {
		return adoptError("Scan cancelled. Nothing has been changed.") // it lost the race with Cancel
	}
	a.setPendingAdopt(&adoptPending{acct: acct, plan: plan, dir: dir})
	counts := plan.Counts()
	b, _ := json.Marshal(adoptSummary{
		Keep:        counts[vfs.ActionKeep],
		Conflict:    counts[vfs.ActionConflict],
		Upload:      counts[vfs.ActionUpload],
		Replace:     counts[vfs.ActionReplace],
		UploadBytes: plan.UploadBytes(),
		Dir:         dir,
	})
	return string(b)
}

// adoptAndSwitch switches an account to virtual files with the confirmed plan
// staged for the mount: mountOnDemandWith takes it and runs Apply between
// registering the sync root and starting its watcher. The plan must be the one
// the user was shown, for this account and the folder it has now; without it
// nothing happens, rather than a switch that quietly leaves the files out.
func (a *App) adoptAndSwitch(acct string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	job, msg := a.beginJob(acct, jobSwitch, nil, false)
	if msg != "" {
		return msg
	}
	defer a.endJob(job)
	pending := a.takePendingAdopt(acct)
	if pending == nil || !strings.EqualFold(pending.dir, a.baseDirOf(eng)) {
		return msgScanAgain
	}
	// Keeping the files is agreed, so a folder setup recorded for this is now
	// chosen for good.
	a.takeSetupFolder(acct)
	if len(pending.plan.Entries) > 0 {
		// On disk as well as staged, replacing any older record: if the account
		// can't restart, or the app dies before the mount, the next mount of this
		// folder finds it and keeps the promise made to the user.
		saveAdoptResume(acct, pending.dir, "", pending.plan)
		a.stageAdopt(pending)
		defer a.stageAdopt(nil) // taken by the mount; dead if the mount failed
	}
	msg = a.applyMode(acct, config.ModeOnDemand, false)
	if mode, err := a.modeOf(acct); err == nil && mode != config.ModeOnDemand {
		clearAdoptResume(acct) // refused: the files stay as they are
	}
	return msg
}

// cancelAdopt answers "no" to an account's switch to virtual files: a running
// scan stops (server requests included) and a held plan is dropped.
func (a *App) cancelAdopt(acct string) {
	a.takePendingAdopt(acct)
	a.cancelJob(acct, jobScan)
	// Setup asked about a folder it had recorded provisionally; the answer is
	// no, so the account goes back to the folder it had before.
	if eng, err := a.acctEngine(acct); err == nil {
		a.restoreSetupFolder(eng)
	}
}

func (a *App) setPendingAdopt(p *adoptPending) {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	a.pendingAdopt = p
}

// takePendingAdopt hands back the held plan once, if it is this account's.
func (a *App) takePendingAdopt(acct string) *adoptPending {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	p := a.pendingAdopt
	if p == nil || p.acct != acct {
		return nil
	}
	a.pendingAdopt = nil
	return p
}

// stageAdopt leaves a confirmed plan for the mount that follows (nil = none).
func (a *App) stageAdopt(p *adoptPending) {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	a.preMountAdopt = p
}

// takeStagedAdopt hands the staged plan to the mount it was made for, once.
func (a *App) takeStagedAdopt(acct, dir string) *adoptPending {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	p := a.preMountAdopt
	if p == nil || p.acct != acct || !strings.EqualFold(p.dir, dir) {
		return nil
	}
	a.preMountAdopt = nil
	return p
}

// adoptResume is what an interrupted conversion still owes, persisted so the
// next mount of the same folder finishes it (Deck #500): the plan's Unfinished
// entries, pinned to the folder and remote root they were computed for.
type adoptResume struct {
	Dir     string      `json:"dir"`
	Root    string      `json:"root"`
	Entries []vfs.Entry `json:"entries"`
}

func adoptResumeFile(accountID string) string {
	d, err := config.Resolve()
	if err != nil {
		return ""
	}
	return d.WithAccount(accountID).VFSAdoptResumeFile()
}

// saveAdoptResume records the plan's unfinished part before Apply starts, so a
// shutdown mid-conversion leaves it on disk. Best effort: without it the
// conversion still runs, it just cannot be finished after a restart.
func saveAdoptResume(accountID, dir, root string, plan vfs.Plan) {
	path := adoptResumeFile(accountID)
	if path == "" {
		return
	}
	u := plan.Unfinished()
	if len(u.Entries) == 0 {
		clearAdoptResume(accountID)
		return
	}
	b, err := json.Marshal(adoptResume{Dir: dir, Root: root, Entries: u.Entries})
	if err == nil {
		err = atomicfile.Write(path, b, 0o644)
	}
	if err != nil {
		slog.Warn("adopt: couldn't record the conversion for resuming", "err", err)
	}
}

// loadAdoptResume returns the entries owed to this folder, or nil. A record
// for a different folder or root is stale (the account's folder was changed)
// and is dropped: a plan must never be applied to a folder it did not describe.
func loadAdoptResume(accountID, dir, root string) []vfs.Entry {
	path := adoptResumeFile(accountID)
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var r adoptResume
	if err := json.Unmarshal(b, &r); err != nil ||
		!strings.EqualFold(filepath.Clean(r.Dir), filepath.Clean(dir)) || r.Root != root {
		clearAdoptResume(accountID)
		return nil
	}
	return r.Entries
}

func clearAdoptResume(accountID string) {
	if path := adoptResumeFile(accountID); path != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			slog.Warn("adopt: couldn't clear the resume record", "err", err)
		}
	}
}

// runAdoptConvert is the background conversion: Apply (all local mutations,
// with live progress on its job),
// then — preserving the ordering constraint — the write-back watcher, then the
// pending uploads. ctx is cancelled by unmount (mode switch away, shutdown):
// conversion stops at the next file, converted files stay converted (they are
// correct placeholders). Of the rest, reconcile heals the matching files and
// uploads the local-only ones; the conflicts and dead stubs are persisted
// (saveAdoptResume) and finished on the next mount, with resumed set.
func (a *App) runAdoptConvert(ctx context.Context, job *switchJob, m *odMount, plan vfs.Plan, dir, root string,
	upload func(ctx context.Context, localPath, remotePath string) error, startWatcher func() *vfs.Watcher, resumed bool) {
	defer a.endJob(job)
	if !resumed {
		saveAdoptResume(m.accountID, dir, root, plan)
	}
	breadcrumb := adoptBreadcrumb(adoptBreadcrumbEvery, time.Now, func(done, total int, perSec float64) {
		slog.Info(fmt.Sprintf("adopt: converted %d/%d (%.0f/s)", done, total, perSec))
	})
	res := plan.Apply(ctx, dir, root, func(done, total int) {
		job.done.Store(int64(done))
		breadcrumb(done, total)
	})
	slog.Info("adopt applied", "kept", res.Kept, "stubsReplaced", res.Replaced,
		"conflictsRenamed", res.Renamed, "skipped", res.Skipped, "failed", res.Failed,
		"uploadsPending", len(res.Uploads), "cancelled", ctx.Err() != nil, "resumed", resumed)
	if ctx.Err() != nil {
		return // unmounted / switched away mid-convert; the resume record stays
	}
	// Every local mutation is done. A conflicted copy whose upload is cut short
	// below is a plain local-only file, which reconcile's rescue uploads.
	clearAdoptResume(m.accountID)
	w := startWatcher()
	if ctx.Err() != nil {
		// Unmount raced the watcher start — don't leave one running on a dead root.
		if w != nil {
			w.Close()
		}
		return
	}
	a.setWatcher(m, w)
	slog.Info("on-demand mount connected", "dir", dir, "remoteRoot", root)
	// The folder is converted and in use from here on; the uploads that follow
	// are ordinary syncing and keep nobody from switching.
	a.endJob(job)
	a.emit("account")
	if w != nil {
		w.Poke() // placeholder the replaced stubs and anything server-only
	}
	if len(res.Uploads) > 0 {
		a.runAdoptUploads(ctx, m.accountID, upload, dir, root, res.Uploads, w)
	}
	if ctx.Err() != nil {
		return // switched away or stopped during the uploads: nothing here is news now
	}
	// The switch is only DONE here, long after the click — say so explicitly
	// (a silent finish reads as "did it even work?"). A resume is not a switch
	// the user just made, and its Kept count is always zero, so it stays quiet.
	if !resumed && a.NotificationsEnabled() {
		notify.Toast(brand.Current.Name, forAccount(m.accountID, fmt.Sprintf(
			"Virtual files ready — %s files kept in place. Click to restart File Explorer so the sync icons show.",
			thousands(res.Kept))), "action=explorer-restart")
	}
	a.emit("activity")
}

// adoptBreadcrumbEvery is how often (in entries) a conversion logs its
// progress. At the old ~140 files a second that is about a line a minute.
const adoptBreadcrumbEvery = 10000

// adoptBreadcrumb returns a progress callback for Plan.Apply that calls log
// every `every` entries and once at the end, with the rate so far. A big
// conversion runs for many minutes, and with nothing in the log it reads as
// hung. Apply calls progress from one goroutine at a time with done counting
// up by one, so each multiple of every is seen exactly once.
func adoptBreadcrumb(every int, now func() time.Time, log func(done, total int, perSec float64)) func(done, total int) {
	start := now()
	return func(done, total int) {
		if done%every != 0 && done != total {
			return
		}
		perSec := 0.0
		if secs := now().Sub(start).Seconds(); secs > 0 {
			perSec = float64(done) / secs
		}
		log(done, total, perSec)
	}
}

// thousands renders n with thousands separators for user-facing counts.
func thousands(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

// runAdoptUploads is phase B: uploads plus their post-upload marks, in the
// background — a large folder means real network time and the UI must not block
// on it. upload is the WATCHER'S upload op (uploadWithConflictFor), captured by
// the caller: it records the new ETag baseline after each upload, without which
// the next reconcile reads the just-uploaded file as "server changed" and
// re-downloads every one of them (seen live on the first VM test). It also
// never reads a.eng, so a sign-out mid-adopt can't nil-pointer this goroutine.
//
// ctx is the conversion's: it ends when the root is unmounted or turned back,
// and the uploads with it. What isn't uploaded by then is a plain local file,
// for whatever syncs the folder next. Nothing is said about it: after a "start
// fresh" the files are gone, so "still safe on this PC" would be untrue.
func (a *App) runAdoptUploads(ctx context.Context, acct string, upload func(ctx context.Context, localPath, remotePath string) error, dir, root string, uploads []vfs.UploadItem, w *vfs.Watcher) {
	failed := vfs.UploadPending(dir, root, uploads, vfs.AdoptOps{
		Upload: func(rel, remoteRel string) error {
			// remoteRel is the server-side (escaped) name; rel names the local file.
			remote := strings.Trim(root+"/"+remoteRel, "/")
			return upload(ctx, filepath.Join(dir, filepath.FromSlash(rel)), remote)
		},
		Log:  func(f string, args ...any) { slog.Info("vfs", "msg", fmt.Sprintf(f, args...)) },
		Stop: func() bool { return ctx.Err() != nil },
	})
	if ctx.Err() != nil {
		slog.Info("adopt: uploads stopped with the mount", "account", acct)
		return
	}
	if failed > 0 {
		slog.Warn("adopt: uploads incomplete — files stay local as plain files; switching to virtual files again re-offers them", "failed", failed)
		if a.NotificationsEnabled() {
			notify.Toast(brand.Current.Name,
				forAccount(acct, fmt.Sprintf("%d file(s) couldn't be uploaded while taking over your folder. They're still safe on this PC — switch to virtual files again later to retry.", failed)), "")
		}
	}
	if w != nil {
		w.Poke() // pick up anything the uploads changed server-side
	}
	a.emit("activity")
}
