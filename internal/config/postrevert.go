package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PostRevertFile records folders that have just left virtual-files mode and have
// not yet completed a live sync pass.
//
// It exists to prevent data loss. Leaving on-demand mode can leave the local
// tree incomplete — a directory whose placeholders never populated is simply
// empty on disk — and the reconciler cannot tell "never materialised" from
// "the user deleted it". On 2026-08-16 that difference deleted a shared file
// from the server, and every other machine then removed its local copy.
//
// A revert never intends to delete anything, so the first pass afterwards
// restores what is missing instead of deleting it. See Deck #571.
func (d Dirs) PostRevertFile() string {
	return filepath.Join(d.Config, "post-revert.json")
}

// loadPostRevert reads the folders awaiting their first live pass; the file's
// mutex is held. No file means none. Any other failure is an error, never
// "none": that answer is what lets a pass delete on the server. A damaged file
// is started again instead (restartPostRevert), since it would never get better.
func (d Dirs) loadPostRevert() ([]string, error) {
	data, err := os.ReadFile(d.PostRevertFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(data, &out); err != nil {
		return d.restartPostRevert(data, err)
	}
	return out, nil
}

// restartPostRevert replaces a damaged file, whose marks are lost, with one that
// marks every folder any account has set up. Each then restores what is missing
// until it has had one clean pass, which drops its mark as usual. The damaged
// file is kept beside it as .bad. If some account's folders can't be read, or
// the new file can't be written, nothing changes and it stays an error.
func (d Dirs) restartPostRevert(damaged []byte, cause error) ([]string, error) {
	fail := func(err error) ([]string, error) {
		return nil, fmt.Errorf("%s: %w", d.PostRevertFile(), errors.Join(cause, err))
	}
	ents, err := os.ReadDir(d.Config)
	if err != nil {
		return fail(err)
	}
	accts := map[string]bool{"": true} // "" = the files from before accounts had their own
	for _, e := range ents {
		name, isJSON := strings.CutSuffix(e.Name(), ".json")
		if !isJSON {
			continue
		}
		for _, kind := range []string{"pairs-", "account-"} {
			if id, ok := strings.CutPrefix(name, kind); ok {
				accts[id] = true
			}
		}
	}
	dirs := []string{}
	seen := map[string]bool{"": true}
	add := func(dir string) {
		if k := strings.ToLower(dir); !seen[k] {
			seen[k] = true
			dirs = append(dirs, dir)
		}
	}
	for id := range accts {
		ad := d.WithAccount(id)
		pairs, perr := ad.LoadPairs()
		s, serr := ad.LoadAccountState()
		if err := errors.Join(perr, serr); err != nil {
			return fail(err)
		}
		for _, p := range append(pairs, s.RememberedPairs...) {
			add(p.LocalDir)
		}
		add(s.OnDemandRoot)
		add(s.BaseDir)
	}
	sort.Strings(dirs)
	bad := d.PostRevertFile() + ".bad"
	if err := os.WriteFile(bad, damaged, 0o600); err != nil {
		slog.Warn("could not keep the damaged file", "file", bad, "err", err)
	}
	if err := d.savePostRevert(dirs); err != nil {
		return fail(err)
	}
	slog.Warn("the record of folders that just left virtual files was damaged; every folder restores missing files until its next clean pass",
		"folders", len(dirs), "kept", bad, "err", cause)
	return dirs, nil
}

// MarkPostRevert records that dir has just left virtual-files mode. The file
// is shared by every account, so the read and the write are one locked step:
// one account closing its window must not lose another's mark. A file that
// can't be read is not written over, for the same reason.
func (d Dirs) MarkPostRevert(dir string) error {
	mu := fileMutex(d.PostRevertFile())
	mu.Lock()
	defer mu.Unlock()
	cur, err := d.loadPostRevert()
	if err != nil {
		return err
	}
	for _, p := range cur {
		if strings.EqualFold(p, dir) {
			return nil
		}
	}
	return d.savePostRevert(append(cur, dir))
}

// ClearPostRevert drops dir once it has completed a clean pass.
func (d Dirs) ClearPostRevert(dir string) error {
	mu := fileMutex(d.PostRevertFile())
	mu.Lock()
	defer mu.Unlock()
	cur, err := d.loadPostRevert()
	if err != nil {
		return err
	}
	out := make([]string, 0, len(cur))
	for _, p := range cur {
		if !strings.EqualFold(p, dir) {
			out = append(out, p)
		}
	}
	if len(out) == len(cur) {
		return nil
	}
	return d.savePostRevert(out)
}

// IsPostRevert reports whether dir is still awaiting its first live pass. It
// takes the file's mutex like the writers do: Windows can refuse to open a file
// that is being replaced, and another account may be writing it right now. If
// the marks can't be read, every folder counts as marked: restoring a file the
// user deleted is a nuisance, deleting one from the server is a loss.
func (d Dirs) IsPostRevert(dir string) bool {
	mu := fileMutex(d.PostRevertFile())
	mu.Lock()
	defer mu.Unlock()
	marked, err := d.loadPostRevert()
	if err != nil {
		slog.Warn("could not read which folders just left virtual files; restoring missing files instead of deleting them", "dir", dir, "err", err)
		return true
	}
	for _, p := range marked {
		if strings.EqualFold(p, dir) {
			return true
		}
	}
	return false
}

func (d Dirs) savePostRevert(dirs []string) error {
	if dirs == nil {
		dirs = []string{}
	}
	data, err := json.MarshalIndent(dirs, "", "  ")
	if err != nil {
		return err
	}
	return writeFileLocked(d.PostRevertFile(), data, 0o600)
}
