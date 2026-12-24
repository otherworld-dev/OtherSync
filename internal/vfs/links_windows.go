//go:build windows

package vfs

import (
	"os"
	"strings"

	"github.com/otherworld-dev/othersync/internal/engine"
)

// Links (junctions, symlinks) inside the cloud folder are not synced, as in
// live mode (see engine/links.go). Read as an ordinary new folder, one was
// uploaded as an empty folder, and deleting it here deleted that folder on the
// server: the user's real one, where they had moved it to another drive and
// linked it back.
//
// A link that has gone can't be looked at any more, so the ones seen are
// remembered: taking one away is not a delete for the server.

// isLink reports whether path is a link, remembering it if so and forgetting
// one that has since become something else.
func (w *Watcher) isLink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && w.noteLink(path, fi)
}

// noteLink is isLink with the item already looked at.
func (w *Watcher) noteLink(path string, fi os.FileInfo) bool {
	is := engine.IsLink(fi)
	key := strings.ToLower(path)
	w.mu.Lock()
	first := is && !w.links[key]
	if is {
		if w.links == nil {
			w.links = map[string]bool{}
		}
		w.links[key] = true
	} else {
		delete(w.links, key)
	}
	w.mu.Unlock()
	if first {
		w.ops.Log("vfs %s is a link to somewhere else: not synced", w.remoteFor(path))
	}
	return is
}

// linkGone reports whether path, no longer there, was a link, and forgets it.
// The server may hold an item of that name, which shows here again now, so it
// asks for a pass that looks at every folder: nothing changed on the server, so
// an ordinary one would skip this one.
func (w *Watcher) linkGone(path string) bool {
	key := strings.ToLower(path)
	w.mu.Lock()
	was := w.links[key]
	delete(w.links, key)
	w.mu.Unlock()
	if was {
		w.ops.Log("vfs %s: the link is gone; nothing to delete on the server", w.remoteFor(path))
		w.noteEventLoss()
	}
	return was
}
