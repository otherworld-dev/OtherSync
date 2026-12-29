package engine

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LocalScan walks the local sync root and returns a map of files-root-relative
// paths to their current state. The root itself is not included. OS/editor junk
// and in-progress temp files are skipped so they never drive sync decisions.
func LocalScan(root string) (map[string]LocalState, error) {
	return LocalScanProgress(root, "", nil)
}

// LocalScanScoped is LocalScan limited to one subtree: it walks only root/scope
// (scope is a "/"-separated path relative to root; "" means the whole tree) but
// still keys results relative to root, so a scoped scan plugs straight into the
// same baseline/diff as a full one. If the scope directory no longer exists
// locally (its subtree was deleted), it returns an empty map so the diff
// propagates the deletions instead of erroring.
func LocalScanScoped(root, scope string) (map[string]LocalState, error) {
	return LocalScanProgress(root, scope, nil)
}

// LocalScanProgress is LocalScanScoped with an optional heartbeat: progress, when
// non-nil, is called once per entry added to the result with the running total.
// A big tree takes minutes to walk, and the caller needs a number that visibly
// moves to tell a slow scan from a hang. progress is called from the walk
// goroutine, in order, so implementations need no locking of their own — but
// they must be fast, since they run once per file.
func LocalScanProgress(root, scope string, progress func(files int)) (map[string]LocalState, error) {
	out, _, err := LocalScanLinks(root, scope, progress)
	return out, err
}

// LocalScanLinks is LocalScanProgress that also returns the links it left out
// (see links.go), which the caller must keep out of the server's side too. A
// root that is itself a link is walked.
func LocalScanLinks(root, scope string, progress func(files int)) (states map[string]LocalState, links []string, err error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("local root %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("local root %q is not a directory", root)
	}

	walkRoot := root
	if scope = strings.Trim(filepath.ToSlash(scope), "/"); scope != "" {
		if link, ok := NewLinks(root).Find(scope); ok {
			return make(map[string]LocalState), []string{link}, nil
		}
		walkRoot = filepath.Join(root, filepath.FromSlash(scope))
		if fi, serr := os.Stat(walkRoot); serr != nil || !fi.IsDir() {
			return make(map[string]LocalState), nil, nil
		}
	}

	// A walk starting at a link sees the link and nothing in it. Ending the path
	// in a separator starts it in what the link leads to.
	if fi, lerr := os.Lstat(walkRoot); lerr == nil && IsLink(fi) {
		walkRoot += string(filepath.Separator)
	}

	out := make(map[string]LocalState)
	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == walkRoot {
			return nil
		}
		name := d.Name()
		if isIgnoredName(name) || unholdable(name) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if IsLinkEntry(d) {
			links = append(links, rel)
			return nil
		}

		fi, err := d.Info()
		if err != nil {
			return err
		}
		st := LocalState{Path: rel, IsDir: d.IsDir(), MTime: fi.ModTime()}
		if !d.IsDir() {
			st.Size = fi.Size()
		}
		out[rel] = st
		if progress != nil {
			progress(len(out))
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk local root: %w", err)
	}
	return out, links, nil
}

// isIgnoredName reports whether a file/dir name should be excluded from sync.
// It is the default ignore list itself, which the server side is filtered by
// too: when the walk skipped names the server side didn't (".Trash", ".~x"), a
// server item so named was downloaded, then missing from the next walk, and
// read as a local deletion to send to the server (Deck #691).
// Server-forbidden names (.htaccess etc.) are NOT skipped here: they are
// detected against the server's rules and surfaced as "can't sync" with
// rename/blacklist options (see engine.Forbidden / FilterBlocked).
func isIgnoredName(name string) bool {
	for _, p := range defaultIgnore {
		if matchPattern(p, name, name) {
			return true
		}
	}
	return false
}
