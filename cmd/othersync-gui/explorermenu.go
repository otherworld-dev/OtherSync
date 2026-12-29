package main

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/shellmenu"
)

// The Explorer menu's entries (Share, Version history, ...) arrive as command
// line flags: from a second launch when the app is running, or on our own
// command line when the menu started it. Either way one request per selected
// item.

var menuVerbs = []string{"--share", "--versions", "--keep", "--free", "--sync-first"}

// menuRequest returns the Explorer menu request in args, or "" for the path.
func menuRequest(args []string) (verb, path string) {
	for _, v := range menuVerbs {
		if p := argValue(args, v); p != "" {
			return v, p
		}
	}
	return "", ""
}

// runMenuVerb carries out an Explorer menu request, or keeps it until the
// accounts are running. Called on the UI thread, except before it exists.
func (a *App) runMenuVerb(verb, path string) {
	if path == "" || a.menu.hold(menuItem{verb, path}) {
		return
	}
	switch verb {
	case "--share":
		a.shareLocalPath(path)
	case "--versions":
		a.versionsLocalPath(path)
	case "--keep":
		a.keepLocalPath(path)
	case "--free":
		a.freeLocalPath(path)
	case "--sync-first":
		a.syncFirstLocalPath(path)
	}
}

type menuItem struct{ verb, path string }

// menuQueueMax bounds the requests kept while the app starts.
const menuQueueMax = 256

// menuQueue keeps the requests made before the accounts are running. It is a
// list, as a selection of several files arrives as several requests.
type menuQueue struct {
	mu     sync.Mutex
	opened bool
	items  []menuItem
}

// hold keeps the request and reports true while the queue is closed.
func (q *menuQueue) hold(it menuItem) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.opened {
		return false
	}
	if len(q.items) < menuQueueMax {
		q.items = append(q.items, it)
	}
	return true
}

// open lets requests through from now on and returns the ones kept.
func (q *menuQueue) open() []menuItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.opened = true
	out := q.items
	q.items = nil
	return out
}

// relTo returns abs relative to dir with forward slashes ("." = dir itself),
// or false when it is outside.
func relTo(dir, abs string) (string, bool) {
	if dir == "" {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(abs))
	if err != nil {
		return "", false
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// remotePathForLocal maps a local path to the account it belongs to and its
// files-root-relative path there: the virtual-files folders first, then every
// account's live folders.
func (a *App) remotePathForLocal(localAbs string) (acct, remote string, ok bool) {
	for dir, m := range a.mounts() {
		rel, in := relTo(dir, localAbs)
		if !in {
			continue
		}
		root := strings.Trim(m.remoteRoot, "/")
		switch {
		case rel == ".":
			return m.accountID, root, true
		case root == "":
			return m.accountID, rel, true
		default:
			return m.accountID, root + "/" + rel, true
		}
	}
	a.eachEngine(func(e *agent.Engine) {
		if ok {
			return
		}
		if r, in := e.RemotePathFor(localAbs); in {
			acct, remote, ok = e.Account.ID, r, true
		}
	})
	return acct, remote, ok
}

// insideSyncFolder answers the Explorer menu: is this path in a folder any
// account syncs? Yes too while the accounts are still starting, when the
// folders aren't all known yet, and when there is no sync folder at all.
func (a *App) insideSyncFolder(localAbs string) bool {
	if !a.menu.isOpen() || len(a.syncFolders()) == 0 {
		return true
	}
	_, _, ok := a.remotePathForLocal(localAbs)
	return ok
}

// syncFolders lists every folder an account syncs, live or virtual, sorted.
func (a *App) syncFolders() []string {
	seen := map[string]bool{}
	for dir := range a.mounts() {
		seen[filepath.Clean(dir)] = true
	}
	a.eachEngine(func(e *agent.Engine) {
		pairs, _ := e.Pairs()
		for _, p := range pairs {
			if p.LocalDir != "" {
				seen[filepath.Clean(p.LocalDir)] = true
			}
		}
	})
	return slices.Sorted(maps.Keys(seen))
}

// menuFoldersEvery is how often the classic menu's folders are looked at.
const menuFoldersEvery = 15 * time.Second

// keepMenuFolders keeps the classic Explorer menu to the sync folders as they
// come and go. Explorer reads them from the registry, so unlike the Windows 11
// menu it can't ask us. Looking every few seconds covers every way a folder
// can change (setup, Settings, a mode or account switch) in one place.
func (a *App) keepMenuFolders(ctx context.Context) {
	var last []string
	for {
		if a.menu.isOpen() {
			if now := a.syncFolders(); !slices.Equal(now, last) {
				if err := shellmenu.SetFolders(now); err != nil {
					slog.Warn("could not limit the Explorer menu to the sync folders", "err", err)
				}
				last = now
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(menuFoldersEvery):
		}
	}
}

func (q *menuQueue) isOpen() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.opened
}
