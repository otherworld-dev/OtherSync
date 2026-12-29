package overlay

import (
	"bufio"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

// The line protocol the shell extension (shell/windows/overlays) speaks over
// the pipe. Each request is one line; the connection may carry several.
//
//	RETRIEVE_FILE_STATUS:<absolute-path>\n      (request)
//	STATUS:<STATE>:<absolute-path>\n            (reply; STATE = OK|SYNC|WARN|NONE)
//
//	RETRIEVE_THUMBNAIL:<px>:<absolute-path>\n   (request)
//	THUMBNAIL:<n>\n<n bytes of image data>      (reply; n = 0 means "none")
//
//	IS_INSIDE:<absolute-path>\n                 (request)
//	INSIDE:YES\n | INSIDE:NO\n                  (reply; is it in a sync folder)
//
//	LIST_ACCOUNTS\n                             (request)
//	ACCOUNTS:<n>\n<n bytes of JSON>             (reply; an array of SharedAccount)
//
// LIST_ACCOUNTS is for the other Otherworld apps on this PC (OtherLook), so
// they can offer the same Nextcloud account without the address being typed
// again. It never carries a password: the app does its own browser sign-in and
// gets its own app password. Older versions don't answer it at all, so a
// client needs a timeout.
//
// The thumbnail reply carries the image exactly as the server sent it (PNG or
// JPEG); the extension decodes it with WIC.
const (
	statusPrefix    = "RETRIEVE_FILE_STATUS:"
	thumbnailPrefix = "RETRIEVE_THUMBNAIL:"
	insidePrefix    = "IS_INSIDE:"
	accountsRequest = "LIST_ACCOUNTS"
)

// Thumbnail size limits. Explorer asks for up to 2560 px on very large icon
// views; the server's own previews top out well below that and anything over
// 1024 px only costs the server more work for no visible gain.
const (
	minThumbPx = 16
	maxThumbPx = 1024
	// maxThumbBytes caps one reply. A preview is tens of KB; anything bigger
	// than this is not a preview and is dropped rather than relayed.
	maxThumbBytes = 8 << 20
)

// SharedAccount is what another app on this PC may learn about an account:
// where it is and who it signs in as. Never add a secret to it.
type SharedAccount struct {
	Server string `json:"server"` // base URL, no trailing slash
	Login  string `json:"login"`
}

// Handlers answers the requests the shell extension can make.
type Handlers struct {
	// Status maps an absolute path to "ok"/"sync"/"warn"/"none".
	Status func(path string) string
	// Thumbnail returns image bytes (PNG/JPEG) for an absolute path at most px
	// pixels per side, or nil when there is none. Nil means "not supported".
	Thumbnail func(path string, px int) []byte
	// Inside reports whether an absolute path is in a folder the app syncs, so
	// the Explorer menu can stay off everything else. Nil answers yes: the
	// menu is then shown everywhere, as it is when the app isn't running.
	Inside func(path string) bool
	// Accounts lists the signed-in accounts for another app to offer. Nil
	// answers with an empty list.
	Accounts func() []SharedAccount
}

// Handle serves requests on one connection until it is closed or fails.
func Handle(conn io.ReadWriter, h Handlers) {
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, statusPrefix):
			path := line[len(statusPrefix):]
			state := "NONE"
			if h.Status != nil {
				state = strings.ToUpper(h.Status(path))
			}
			if _, err := w.WriteString("STATUS:" + state + ":" + path + "\n"); err != nil {
				return
			}
		case strings.HasPrefix(line, thumbnailPrefix):
			var img []byte
			if px, path, ok := parseThumbnailRequest(line[len(thumbnailPrefix):]); ok && h.Thumbnail != nil {
				img = h.Thumbnail(path, px)
			}
			if len(img) > maxThumbBytes {
				img = nil
			}
			if _, err := w.WriteString("THUMBNAIL:" + strconv.Itoa(len(img)) + "\n"); err != nil {
				return
			}
			if _, err := w.Write(img); err != nil {
				return
			}
		case strings.HasPrefix(line, insidePrefix):
			reply := "INSIDE:YES\n"
			if h.Inside != nil && !h.Inside(line[len(insidePrefix):]) {
				reply = "INSIDE:NO\n"
			}
			if _, err := w.WriteString(reply); err != nil {
				return
			}
		case line == accountsRequest:
			list := []SharedAccount{}
			if h.Accounts != nil {
				list = append(list, h.Accounts()...)
			}
			body, err := json.Marshal(list)
			if err != nil {
				return
			}
			if _, err := w.WriteString("ACCOUNTS:" + strconv.Itoa(len(body)) + "\n"); err != nil {
				return
			}
			if _, err := w.Write(body); err != nil {
				return
			}
		default:
			continue
		}
		if w.Flush() != nil {
			return
		}
	}
}

// parseThumbnailRequest splits "<px>:<path>", clamping px to the supported
// range. The path itself may contain colons (C:\...), so only the first one
// separates.
func parseThumbnailRequest(s string) (px int, path string, ok bool) {
	i := strings.IndexByte(s, ':')
	if i <= 0 {
		return 0, "", false
	}
	px, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, "", false
	}
	path = s[i+1:]
	if path == "" {
		return 0, "", false
	}
	return clampPx(px), path, true
}

func clampPx(px int) int {
	if px < minThumbPx {
		return minThumbPx
	}
	if px > maxThumbPx {
		return maxThumbPx
	}
	return px
}
