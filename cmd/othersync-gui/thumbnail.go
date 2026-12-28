package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/transport"
)

// Thumbnails for online-only files (GitHub #42).
//
// In an on-demand folder Explorer asks the sync root's thumbnail handler
// (NCOverlays.dll, CLSID ...0102) for every file's thumbnail. The handler
// thumbnails a downloaded file itself, with the file type's own Windows
// thumbnailer; for an online-only file it asks us over the overlay pipe, and we
// answer with the server's own preview, so Explorer shows a picture without the
// file being downloaded. Explorer keeps what it gets in its thumbnail cache, so
// each file is asked for once per size, not on every folder visit.

const (
	// thumbFetchers caps the previews fetched at once. Opening a folder of
	// photos asks for every visible one together; the server renders each
	// preview it hasn't got cached, which is real work for PHP, so they queue
	// here rather than landing on the server all at once.
	thumbFetchers = 2
	// thumbTimeout bounds one thumbnail (lookup + preview), queueing included.
	// Explorer shows the generic icon meanwhile and simply retries later.
	thumbTimeout = 20 * time.Second
	// thumbIDCacheMax bounds the remote path -> file id cache.
	thumbIDCacheMax = 4096
)

// previewSource is the part of transport.Client a thumbnail needs.
type previewSource interface {
	PropFind(ctx context.Context, remotePath string, depth int) ([]transport.Entry, error)
	Preview(ctx context.Context, fileID string, px int) ([]byte, error)
}

// thumbFetcher fetches server previews with a concurrency cap and remembers
// file ids (a preview is addressed by id, a placeholder only knows its path).
// The zero value is ready to use.
type thumbFetcher struct {
	once sync.Once
	sem  chan struct{}

	mu  sync.Mutex
	ids map[string]string // account + "\x00" + remote path -> oc:fileid
}

func (f *thumbFetcher) init() {
	f.once.Do(func() {
		f.sem = make(chan struct{}, thumbFetchers)
		f.ids = map[string]string{}
	})
}

// fetch returns the server preview for remotePath at most px per side, or nil.
func (f *thumbFetcher) fetch(ctx context.Context, src previewSource, account, remotePath string, px int) []byte {
	f.init()
	select {
	case f.sem <- struct{}{}:
		defer func() { <-f.sem }()
	case <-ctx.Done():
		return nil
	}
	key := account + "\x00" + remotePath
	f.mu.Lock()
	id := f.ids[key]
	f.mu.Unlock()
	if id == "" {
		entries, err := src.PropFind(ctx, remotePath, 0)
		if err != nil || len(entries) == 0 || entries[0].IsDir || entries[0].FileID == "" {
			slog.Debug("thumbnail: no file id", "path", remotePath, "err", err)
			return nil
		}
		id = entries[0].FileID
		f.mu.Lock()
		if len(f.ids) >= thumbIDCacheMax {
			f.ids = map[string]string{}
		}
		f.ids[key] = id
		f.mu.Unlock()
	}
	img, err := src.Preview(ctx, id, px)
	if err != nil {
		// Most often the type simply has no preview (the server answers 404).
		slog.Debug("thumbnail: no preview", "path", remotePath, "err", err)
		return nil
	}
	return img
}

// thumbnailFor answers the shell extension's thumbnail request for localPath,
// a file inside an on-demand folder. nil = no thumbnail (Explorer then shows
// the file type's icon, as before).
func (a *App) thumbnailFor(localPath string, px int) []byte {
	dir, ok := a.onDemandMountFor(localPath)
	if !ok {
		return nil
	}
	m := a.mount(dir)
	if m == nil {
		return nil
	}
	eng := a.engineFor(m.accountID)
	// engineFor falls back to the shown engine; a mount whose own account has
	// no running engine must not borrow another account's credentials.
	if eng == nil || eng.Account.ID != m.accountID {
		return nil
	}
	// The placeholder's identity is the exact server path hydration fetches
	// from, so names the local side had to change (characters Windows refuses)
	// still resolve. Fall back to mapping the local path.
	remote := ""
	if id, err := cfapi.PlaceholderIdentity(localPath); err == nil && len(id) > 0 {
		remote = string(id)
	} else if _, r, ok := a.remotePathForLocal(localPath); ok {
		remote = r
	}
	if remote == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(a.ctx, thumbTimeout)
	defer cancel()
	return a.thumbs.fetch(ctx, eng.Client(), m.accountID, remote, px)
}
