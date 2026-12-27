package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/otherworld-dev/othersync/internal/agent"
)

// "Start from scratch" mode switches: the user chose NOT to keep the files in
// the sync folder. Both directions share one safety contract, carried out by
// applyMode in this order, for the one account:
//
//  1. close the account's pair gate and wait for its sync passes to end;
//  2. wipe the affected pairs' baselines (Engine.ResetPairState) while the
//     engine is still up — an empty folder against a surviving baseline reads
//     as "the user deleted everything" and those deletes would propagate to
//     the server (that has happened: Deck #571);
//  3. stop the account's engine and disconnect or unmount its root;
//  4. delete the tree's contents;
//  5. go on with the ordinary switch, which now finds a clean slate.
//
// A crash between any two steps lands in a safe state: wiped baseline + files
// still present re-adopts by content, wiped baseline + empty folder
// re-downloads. The dangerous combination (baseline present + folder empty)
// can never occur.

// startFresh switches one account to mode WITHOUT keeping its local copies.
// Towards virtual files everything becomes an online-only placeholder, and files
// that existed only locally are gone for good: the UI warns with exact counts
// before calling this. Towards live files the placeholder tree is deleted. Both
// forget the folder setup, so the user picks folders again.
func (a *App) startFresh(acct, mode string) string {
	job, msg := a.beginJob(acct, jobSwitch, nil, false)
	if msg != "" {
		return msg
	}
	defer a.endJob(job)
	a.takePendingAdopt(acct) // the scan's keep-my-files plan no longer applies
	clearAdoptResume(acct)
	return a.applyMode(acct, mode, true)
}

// resetPairStatesUnder wipes the baselines of every pair of eng's account —
// current or remembered — whose local folder lives inside dir (the tree about
// to be deleted). Pairs outside dir keep their files, so they keep their
// baselines.
func resetPairStatesUnder(eng *agent.Engine, dir string) error {
	pairs, err := eng.Pairs()
	if err != nil {
		return err // a pair we can't see would keep the baseline of a deleted folder
	}
	seen := map[string]bool{}
	for _, p := range append(pairs, eng.RememberedPairs()...) {
		key := p.LocalDir + "\x00" + p.RemoteRoot
		if !pathWithin(p.LocalDir, dir) || seen[key] {
			continue
		}
		seen[key] = true
		if err := eng.ResetPairState(p.LocalDir, p.RemoteRoot); err != nil {
			return err
		}
		slog.Info("start fresh: pair state reset", "local", p.LocalDir, "remote", p.RemoteRoot)
	}
	return nil
}

// pathWithin reports whether p is dir or inside it.
func pathWithin(p, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(p))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// clearable refuses obviously-wrong targets for the "start from scratch"
// delete: a misconfigured folder must never be able to point it at a drive root
// or the user's home.
func clearable(dir string) error {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("not an absolute path: %s", dir)
	}
	if vol := filepath.VolumeName(dir); dir == vol+string(filepath.Separator) || dir == vol {
		return fmt.Errorf("refusing to clear a drive root: %s", dir)
	}
	if home, err := os.UserHomeDir(); err == nil && pathWithin(home, dir) {
		return fmt.Errorf("refusing to clear a folder containing the user profile: %s", dir)
	}
	return nil
}

// deleteDirContents permanently removes everything inside dir, keeping dir
// itself (see clearable for what it refuses). A folder that isn't there has
// nothing to remove.
func deleteDirContents(dir string) error {
	dir = filepath.Clean(dir)
	if err := clearable(dir); err != nil {
		return err
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	removed, failed := 0, 0
	for _, ent := range entries {
		p := filepath.Join(dir, ent.Name())
		if err := os.RemoveAll(p); err != nil {
			// Read-only attributes make RemoveAll fail on Windows; clear and retry.
			clearReadonlyUnder(p)
			if err = os.RemoveAll(p); err != nil {
				failed++
				slog.Warn("start fresh: could not remove", "path", p, "err", err)
				continue
			}
		}
		removed++
	}
	slog.Info("start fresh: folder contents removed", "dir", dir, "removed", removed, "failed", failed)
	if failed > 0 {
		return fmt.Errorf("%d item(s) could not be removed — close any programs using them and try again", failed)
	}
	return nil
}

// clearReadonlyUnder strips the read-only attribute from p and everything
// under it, best-effort.
func clearReadonlyUnder(p string) {
	_ = filepath.WalkDir(p, func(path string, d os.DirEntry, err error) error {
		if err == nil {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
}
