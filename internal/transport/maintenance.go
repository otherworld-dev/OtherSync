package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Maintenance mode (Deck d1581). Nextcloud answers every request with a 503
// while an admin has it in maintenance mode or an upgrade is waiting to run.
// That used to be retried like any other 5xx, four requests at a time from
// every caller, and the status line said the server couldn't be reached.
//
// Now the first such answer closes a gate for the whole account: every request
// fails at once with ErrMaintenance, without being sent, and the one thing
// that still asks the server is a check of its public status page, at a
// growing and slightly random interval. Once that says the server is back, the
// gate opens after a short random wait, so the clients that were all held by
// the same maintenance don't all come back in the same second.
//
// Nothing drops work because of this error: it is Retryable and carries the
// 503, so a caller that reads "could not ask" from a 5xx still does.

// ErrMaintenance marks a request refused, or not sent at all, because the
// server is in maintenance mode.
var ErrMaintenance = errors.New("the server is in maintenance")

type maintenanceError struct{ status *StatusError }

func (e *maintenanceError) Error() string {
	return ErrMaintenance.Error() + " (" + e.status.Error() + ")"
}

func (e *maintenanceError) Unwrap() []error { return []error{ErrMaintenance, e.status} }

func newMaintenanceError() error {
	return &maintenanceError{status: &StatusError{Code: http.StatusServiceUnavailable, Status: "503 Service Unavailable"}}
}

// IsMaintenance reports whether err came from the server being in maintenance.
func IsMaintenance(err error) bool { return errors.Is(err, ErrMaintenance) }

// Vars so tests can shorten them.
var (
	// maintenanceWaits are the gaps between checks; the last one repeats.
	maintenanceWaits = []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute}
	// maintenanceSettle is the longest random wait, and maintenanceSettleMin
	// the shortest, between hearing that the server is back and using it.
	maintenanceSettleMin = 2 * time.Second
	maintenanceSettle    = 30 * time.Second
	// statusAskGap is the least time between two looks at the status page to
	// explain a 503 that doesn't say what it is.
	statusAskGap  = time.Minute
	statusTimeout = 5 * time.Second
)

// Jitter spreads d by up to a quarter either way, so clients that failed
// together don't all try again together.
func Jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d - d/4 + rand.N(d/2+1)
}

type maintenance struct {
	mu       sync.Mutex
	on       bool
	since    time.Time
	checks   int       // checks that found it still down, which set the next gap
	next     time.Time // when the next check is due
	clearAt  time.Time // the server is back: when the gate opens (zero = not back yet)
	verified bool      // the status page itself said so
	checking bool
	asked    bool // the user asked for a sync: no settling wait
	lastAsk  time.Time
	clears   int
	changed  chan struct{} // closed and replaced whenever any of this changes
}

// signal wakes everything waiting on a change. Callers hold mu.
func (m *maintenance) signal() {
	if m.changed != nil {
		close(m.changed)
		m.changed = nil
	}
}

func (m *maintenance) wait() <-chan struct{} {
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	return m.changed
}

func (m *maintenance) schedule(now time.Time) {
	i := min(m.checks, len(maintenanceWaits)-1)
	m.next = now.Add(Jitter(maintenanceWaits[i]))
}

// enter closes the gate (no-op when it is closed already).
func (c *Client) enterMaintenance(now time.Time) {
	m := &c.maint
	m.mu.Lock()
	if m.on {
		m.mu.Unlock()
		return
	}
	m.on, m.since, m.asked = true, now, false
	m.clearAt = time.Time{}
	m.schedule(now)
	next := m.next
	m.signal()
	m.mu.Unlock()
	slog.Info("the server is in maintenance; holding everything until it is back",
		"server", hostLabel(c.server), "next_check", next.Sub(now).Round(time.Second))
	c.router.reach.changed()
}

// stepMaintenance does whatever is due: opens the gate once the settling wait
// is over, or asks the server whether it is back. One caller at a time asks.
func (c *Client) stepMaintenance(ctx context.Context) {
	m := &c.maint
	m.mu.Lock()
	now := time.Now()
	if !m.on || m.checking {
		m.mu.Unlock()
		return
	}
	if !m.clearAt.IsZero() {
		if now.Before(m.clearAt) {
			m.mu.Unlock()
			return
		}
		m.on, m.clearAt = false, time.Time{}
		if m.verified {
			m.checks = 0
		}
		m.clears++
		took := now.Sub(m.since)
		m.signal()
		m.mu.Unlock()
		slog.Info("the server is back from maintenance; carrying on", "server", hostLabel(c.server), "after", took.Round(time.Second))
		c.router.reach.changed()
		return
	}
	if now.Before(m.next) {
		m.mu.Unlock()
		return
	}
	m.checking = true
	m.mu.Unlock()

	st := c.askStatus(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.checking = false
	defer m.signal()
	if ctx.Err() != nil {
		return // the asker gave up, which says nothing: the next one asks again
	}
	now = time.Now()
	switch st {
	case statusUp, statusUnclear:
		// Unclear is a server that answers but has no readable status page (a
		// proxy that blocks it): let a request find out. If it is refused the
		// gate closes again, and the checks carry on from where they were.
		m.verified = st == statusUp
		d := maintenanceSettleMin
		if maintenanceSettle > maintenanceSettleMin {
			d += rand.N(maintenanceSettle - maintenanceSettleMin)
		}
		if m.asked {
			d = 0
		}
		m.clearAt = now.Add(d)
	default:
		m.checks++
		m.asked = false
		m.schedule(now)
	}
}

// maintenanceGate returns ErrMaintenance while the gate is closed. A check
// that is due is made here too, so a client nothing else looks after (the
// command line) still finds out.
func (c *Client) maintenanceGate(ctx context.Context) error {
	if !c.InMaintenance() {
		return nil
	}
	c.stepMaintenance(ctx)
	if c.InMaintenance() {
		return newMaintenanceError()
	}
	return nil
}

// InMaintenance reports whether the account's requests are being held because
// the server is in maintenance.
func (c *Client) InMaintenance() bool {
	c.maint.mu.Lock()
	defer c.maint.mu.Unlock()
	return c.maint.on
}

// MaintenanceState returns whether the gate is closed, how many times it has
// opened again, and a channel closed at the next change.
func (c *Client) MaintenanceState() (on bool, clears int, changed <-chan struct{}) {
	c.maint.mu.Lock()
	defer c.maint.mu.Unlock()
	return c.maint.on, c.maint.clears, c.maint.wait()
}

// WaitMaintenance blocks until the server is out of maintenance (at once when
// it isn't in it), making the checks as they fall due. However many callers
// wait, the account makes one check at a time. It fails only with ctx.
func (c *Client) WaitMaintenance(ctx context.Context) error {
	m := &c.maint
	for {
		m.mu.Lock()
		if !m.on {
			m.mu.Unlock()
			return ctx.Err()
		}
		due := m.next
		if !m.clearAt.IsZero() {
			due = m.clearAt
		}
		checking, changed := m.checking, m.wait()
		m.mu.Unlock()

		if d := time.Until(due); d > 0 || checking {
			if checking {
				d = statusTimeout // someone else is asking; changed says when they are done
			}
			timer := time.NewTimer(d)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-changed:
				timer.Stop()
				continue
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		c.stepMaintenance(ctx)
	}
}

// CheckMaintenanceNow brings the next check forward to now and skips the
// settling wait: the user asked for a sync. No-op outside maintenance.
func (c *Client) CheckMaintenanceNow() {
	m := &c.maint
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.on {
		return
	}
	now := time.Now()
	m.asked, m.next = true, now
	if !m.clearAt.IsZero() {
		m.clearAt = now
	}
	m.signal()
}

// saysMaintenance reports whether a 503 is the server being in maintenance.
// The web pages and the OCS API say so in a header, WebDAV names the exception
// in its body. While an upgrade waits to run WebDAV gives a bare "Service
// unavailable" instead, so a 503 that explains nothing is looked up on the
// status page, at most once per statusAskGap. The body stays readable.
func (c *Client) saysMaintenance(ctx context.Context, resp *http.Response) bool {
	if resp.Header.Get("X-Nextcloud-Maintenance-Mode") == "1" {
		return true
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	if bytes.Contains(head, []byte("ServerMaintenanceMode")) {
		return true
	}
	m := &c.maint
	m.mu.Lock()
	now := time.Now()
	if !m.lastAsk.IsZero() && now.Sub(m.lastAsk) < statusAskGap {
		m.mu.Unlock()
		return false
	}
	m.lastAsk = now
	m.mu.Unlock()
	return c.askStatus(ctx) == statusMaintenance
}

type serverStatus int

const (
	statusDown        serverStatus = iota // no answer, or a 5xx
	statusMaintenance                     // in maintenance, or an upgrade is waiting
	statusUp
	statusUnclear // an answer that isn't a Nextcloud status page
)

// askStatus reads the public status page: no credentials, and no login for
// the server to record. It goes round the gate, being what opens it.
func (c *Client) askStatus(ctx context.Context) serverStatus {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+"/status.php", nil)
	if err != nil {
		return statusUnclear
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	c.countMu.Lock()
	c.counts[req.Method]++
	c.countMu.Unlock()
	resp, err := c.hc.Do(req)
	if err != nil {
		return statusDown
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return statusDown
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return statusDown
	}
	var st struct {
		Installed      *bool `json:"installed"`
		Maintenance    bool  `json:"maintenance"`
		NeedsDBUpgrade bool  `json:"needsDbUpgrade"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(strings.TrimSpace(string(body))), &st) != nil || st.Installed == nil {
		return statusUnclear
	}
	if st.Maintenance || st.NeedsDBUpgrade {
		return statusMaintenance
	}
	return statusUp
}
