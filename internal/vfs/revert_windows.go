//go:build windows

package vfs

// Leaving virtual-files mode: the mirror of adopt. Every placeholder under the
// root is put back the way live mode expects it — hydrated placeholders are
// REVERTED in place (data kept, placeholder metadata removed), dehydrated ones
// are DELETED (they hold no bytes; live sync re-downloads them through its
// normal pipeline, unless they sit under a path live sync ignores or outside
// every sync folder, in which case they stay on the server only). Plain files
// are untouched. The pass must run while the
// sync root is STILL REGISTERED (CfRevertPlaceholder needs it) — i.e. before
// Unmount — the mirror of adopt's mutations-before-watcher rule.

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/otherworld-dev/othersync/internal/cfapi"
)

// Seams (see the cfapi seams at the top of watcher_windows.go).
var (
	cfRevertPlaceholder = cfapi.RevertPlaceholder
	// cfIsPlaceholder reports whether fi/full names ANY placeholder (hydrated
	// or not): a reparse point in a sync tree is a placeholder — symlinks are
	// not synced. Attribute-only, so it never blocks.
	cfIsPlaceholder = func(fi os.FileInfo, full string) bool {
		d, ok := fi.Sys().(*syscall.Win32FileAttributeData)
		return ok && d.FileAttributes&windowsFileAttributeReparsePoint != 0
	}
	// cfIsCloudFile is cfIsPlaceholder for the pass that turns files back and
	// deletes: of the reparse points only the cloud ones, so never a junction
	// or a symlink. If the tag can't be read it counts, as something to look at.
	cfIsCloudFile = func(fi os.FileInfo, full string) bool {
		if !cfIsPlaceholder(fi, full) {
			return false
		}
		ph, err := cfapi.IsPlaceholder(filepath.FromSlash(full))
		return ph || err != nil
	}
	// cfIsDehydrated reports whether a placeholder is an online-only stub with
	// no bytes on disk. Attribute-only.
	cfIsDehydrated = func(fi os.FileInfo, _ string) bool { return cfapi.IsDehydrated(fi) }
)

const windowsFileAttributeReparsePoint = 0x00000400

// RevertPlan lists what leaving VFS must do, by rel path.
type RevertPlan struct {
	Hydrated   []string // placeholders with content — reverted in place
	Dehydrated []string // online-only stubs — deleted; sync re-downloads
	// Ignored are online-only stubs under a path live sync ignores (an old
	// node_modules on the server, say). On-demand mode lists them anyway, but
	// live mode never syncs them, so they are deleted like any stub and do
	// NOT come back: the server copy is left alone. Kept apart so the dialog
	// doesn't promise a download that never happens (Deck #512).
	Ignored []string
	// Unsynced are online-only stubs that no sync folder covers: after the
	// switch nothing syncs their path, so they are deleted like any stub and
	// do NOT come back either. A different reason from Ignored (there is no
	// folder at all, rather than a folder that skips them), so the dialog
	// words it differently (Deck #948).
	Unsynced []string
	// DownloadBytes is the Dehydrated stubs' total logical size: what live
	// sync will re-download after the switch. Shown to the user before
	// confirming. Ignored and Unsynced stubs are not in it.
	DownloadBytes int64
	// Unread are folders that couldn't be listed: what is in them is unknown,
	// so the plan may not be complete.
	Unread []string
	// Unopened are folders nobody has opened yet: Windows holds nothing of what
	// is in them, so their files are in none of the lists above. Only for the
	// question before the switch; there is nothing in them to convert.
	Unopened []string
}

// RevertResult is what Run actually did.
type RevertResult struct {
	Reverted int
	Deleted  int
	Skipped  int // changed/vanished since the scan
	Failed   int
}

// ScanRevert classifies everything under localDir. Read-only and local-only
// (attributes, no server, no cfapi calls) — effectively instant even on huge
// trees, so it can run inline before the confirm dialog.
//
// fate (optional) says what live sync will do with an online-only stub after
// the switch (root-relative forward-slash paths); nil means every stub
// downloads. It only sorts stubs between Dehydrated, Ignored and Unsynced.
// Ignored and unsynced trees are still walked, because their stubs must be
// deleted all the same: left behind, they would be stubs with no provider
// once the root is unregistered.
func ScanRevert(localDir string, fate func(rel string) StubFate) (RevertPlan, error) {
	var plan RevertPlan
	err := filepath.WalkDir(localDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == localDir {
				return err
			}
			if d != nil && d.IsDir() {
				rel, rerr := filepath.Rel(localDir, path)
				if rerr != nil {
					rel = path
				}
				plan.Unread = append(plan.Unread, filepath.ToSlash(rel))
				return fs.SkipDir
			}
			return nil
		}
		if path == localDir {
			return nil
		}
		if d.IsDir() {
			// Dirs revert implicitly with the root's unregistration.
			if populated, perr := cfDirPopulated(path); perr == nil && !populated {
				if rel, rerr := filepath.Rel(localDir, path); rerr == nil {
					plan.Unopened = append(plan.Unopened, filepath.ToSlash(rel))
				}
			}
			return nil
		}
		rel, rerr := filepath.Rel(localDir, path)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		fi, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if !cfIsCloudFile(fi, filepath.ToSlash(path)) {
			return nil // plain file (live mode already understands it) or a link
		}
		if cfIsDehydrated(fi, path) {
			f := StubDownloads
			if fate != nil {
				f = fate(rel)
			}
			switch f {
			case StubIgnored:
				plan.Ignored = append(plan.Ignored, rel)
			case StubUnsynced:
				plan.Unsynced = append(plan.Unsynced, rel)
			default:
				plan.Dehydrated = append(plan.Dehydrated, rel)
				plan.DownloadBytes += fi.Size()
			}
		} else {
			plan.Hydrated = append(plan.Hydrated, rel)
		}
		return nil
	})
	if err != nil {
		return RevertPlan{}, err
	}
	return plan, nil
}

// Total is how many entries Run works through.
func (p RevertPlan) Total() int {
	return len(p.Hydrated) + len(p.Dehydrated) + len(p.Ignored) + len(p.Unsynced)
}

// Left is everything in the plan and what it couldn't look into. After a Run, a
// new scan's Left is what is still in the way.
func (p RevertPlan) Left() []string {
	return slices.Concat(p.Hydrated, p.Dehydrated, p.Ignored, p.Unsynced, p.Unread)
}

// Run executes the plan: revert hydrated, delete every stub. progress gets
// (done, total) per entry; ctx cancellation stops at the next entry (reverted
// files are correct plain files, the rest wait for a re-run). Entries are
// independent — one failure never strands the rest.
func (p RevertPlan) Run(ctx context.Context, localDir string, progress func(done, total int)) RevertResult {
	var res RevertResult
	total := p.Total()
	done := 0
	step := func() bool { // returns false when cancelled
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		done++
		if progress != nil {
			progress(done, total)
		}
		return true
	}
	for _, rel := range p.Hydrated {
		if !step() {
			return res
		}
		if err := cfRevertPlaceholder(filepath.Join(localDir, filepath.FromSlash(rel))); err != nil {
			res.Failed++
			continue
		}
		res.Reverted++
	}
	stubs := append(append(append([]string(nil), p.Dehydrated...), p.Ignored...), p.Unsynced...)
	for _, rel := range stubs {
		if !step() {
			return res
		}
		// A stub holds no content; deleting it cannot lose data. Live sync
		// restores it from the server as a real file, or, under an ignored
		// path or outside every sync folder, leaves it on the server only.
		// But the scan can be minutes old, and a file opened and edited since
		// holds content nobody has uploaded: look again right before.
		full := filepath.Join(localDir, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if os.IsNotExist(err) || (err == nil && !(cfIsCloudFile(fi, filepath.ToSlash(full)) && cfIsDehydrated(fi, full))) {
			res.Skipped++
			continue
		}
		if err == nil {
			err = os.Remove(full)
		}
		if err != nil && !os.IsNotExist(err) {
			res.Failed++
			continue
		}
		res.Deleted++
	}
	return res
}
