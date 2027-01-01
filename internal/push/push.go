// Package push implements a client for the Nextcloud notify_push WebSocket,
// giving real-time events instead of polling: a "notify_file" when something in
// the user's files changed, "notify_notification" for app notifications, and
// "notify_activity" for activity-stream items.
//
// The connection authenticates in-band: after the socket opens, the client
// sends the login name and app password as two text frames and waits for the
// server's "authenticated" acknowledgement. The socket is encrypted (wss), so
// sending the app password over it is safe, and it avoids a separate pre_auth
// round trip.
package push

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Event is a single message received from the push server.
type Event struct {
	Type string // e.g. "notify_file", "notify_file_id", "notify_notification", "notify_activity"
	Body string // any text after the type (usually empty)
}

// listenFileIDs opts in to "notify_file_id [1,2]" in place of "notify_file"
// whenever the server knows which files changed.
const listenFileIDs = "listen notify_file_id"

// FileIDs parses a notify_file_id body (a JSON array of file ids). ok is false
// for anything else, which callers treat as a plain notify_file: something
// changed, but not saying what.
func (ev Event) FileIDs() (ids []uint64, ok bool) {
	if ev.Type != "notify_file_id" {
		return nil, false
	}
	if err := json.Unmarshal([]byte(ev.Body), &ids); err != nil || len(ids) == 0 {
		return nil, false
	}
	return ids, true
}

// defaultKeepalivePing is how often we ping the server to keep the WebSocket (and
// its NAT/firewall mapping) alive. It must be shorter than the shortest idle
// timeout in the path — home routers/NATs and reverse proxies commonly drop idle
// connections after ~40-60s — so the socket isn't torn down between events. A
// dropped socket forces a reconnect that re-authenticates against the server,
// which (when it happens on a timer) shows up as periodic Apache/DB load.
const defaultKeepalivePing = 25 * time.Second

// Client maintains a resilient connection to a notify_push WebSocket endpoint.
type Client struct {
	wsURL     string
	user      string
	pass      string
	pingEvery time.Duration                   // keepalive ping interval (tests shorten it)
	onStatus  func(connected bool)            // optional: connection state for diagnostics
	ready     func(ctx context.Context) error // optional: waits until connecting makes sense; see SetReadyFunc
	hc        *http.Client                    // handshake client (nil = http.DefaultClient); see SetHTTPClient
}

// SetStatusFunc registers a callback notified when the connection comes up
// (authenticated) or drops, for surfacing push health in the UI.
func (c *Client) SetStatusFunc(f func(connected bool)) { c.onStatus = f }

// SetReadyFunc sets f to be called before each connection attempt. It may block
// until connecting makes sense: every attempt costs the server a login, which a
// server in maintenance refuses. An error from it ends Run.
func (c *Client) SetReadyFunc(f func(ctx context.Context) error) { c.ready = f }

// SetHTTPClient makes the websocket handshake go through hc — the sync
// client's routed http.Client — so push follows the local network route and
// shares the session cookies. Go's net/http sends an Upgrade: websocket
// request over HTTP/1.1 regardless of the transport's HTTP/2 setting, so the
// same transport serves both. nil (the default) uses http.DefaultClient.
func (c *Client) SetHTTPClient(hc *http.Client) { c.hc = hc }

func (c *Client) status(up bool) {
	if c.onStatus != nil {
		c.onStatus(up)
	}
}

// New creates a push client for the given wss:// endpoint (from the server
// capabilities) authenticating as user with the app password.
func New(wsURL, user, appPassword string) *Client {
	return &Client{wsURL: wsURL, user: user, pass: appPassword, pingEvery: defaultKeepalivePing}
}

// Run connects and delivers events to onEvent until ctx is cancelled,
// reconnecting with backoff if the connection drops. It returns only when ctx
// ends.
func (c *Client) Run(ctx context.Context, onEvent func(Event)) error {
	backoff := time.Second
	for ctx.Err() == nil {
		if c.ready != nil {
			if err := c.ready(ctx); err != nil {
				return nil // ctx ended
			}
		}
		start := time.Now()
		err := c.session(ctx, onEvent)
		c.status(false) // session ended (dropped or failed to connect)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			slog.Warn("push disconnected, reconnecting", "err", err, "in", backoff)
		}
		// A session that stayed up a while was healthy, so a lone drop should
		// recover quickly; reset the backoff. Only genuine flapping (repeated
		// short sessions) keeps backing off, which spares the server.
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(spread(backoff)):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return nil
}

// spread varies d by up to a quarter either way, so clients that lost the same
// server don't reconnect in step.
func spread(d time.Duration) time.Duration { return d - d/4 + rand.N(d/2+1) }

// session runs a single connection: dial, authenticate, then read until error.
func (c *Client) session(ctx context.Context, onEvent func(Event)) error {
	conn, _, err := websocket.Dial(ctx, c.wsURL, &websocket.DialOptions{HTTPClient: c.hc})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close(websocket.StatusInternalError, "closing")
	conn.SetReadLimit(1 << 20)

	// In-band auth: username then password, then expect "authenticated".
	if err := conn.Write(ctx, websocket.MessageText, []byte(c.user)); err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(c.pass)); err != nil {
		return err
	}

	// Keep the connection alive so an idle NAT/proxy timeout can't drop it (which
	// would force a re-authenticating reconnect on a timer). Pinging needs the
	// read loop below to process the pong, so it runs concurrently; a failed ping
	// cancels rctx so Read unblocks and Run reconnects.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(c.pingEvery)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(rctx, 10*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.Read(rctx)
		if err != nil {
			return err
		}
		msg := strings.TrimSpace(string(data))
		switch {
		case msg == "authenticated":
			slog.Info("push connected")
			c.status(true)
			// Ask for the changed files' ids (notify_push 0.4+), so a notice
			// for an upload of our own can be told apart (Deck d1103). An
			// older server ignores it and keeps sending plain notify_file.
			if err := conn.Write(rctx, websocket.MessageText, []byte(listenFileIDs)); err != nil {
				return err
			}
			continue
		case strings.HasPrefix(msg, "err"):
			return fmt.Errorf("push auth failed: %s", msg)
		}
		typ, body, _ := strings.Cut(msg, " ")
		onEvent(Event{Type: typ, Body: body})
	}
}
