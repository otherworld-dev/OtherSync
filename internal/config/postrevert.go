package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
// "none": that answer is what lets a pass delete on the server.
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
		return nil, fmt.Errorf("%s: %w", d.PostRevertFile(), err)
	}
	return out, nil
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
