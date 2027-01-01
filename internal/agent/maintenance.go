package agent

import (
	"context"
	"time"
)

// MaintenanceStatus is the status line while the server is in maintenance.
const MaintenanceStatus = "Server is in maintenance"

// maintenanceLoop makes the account's checks while its server is in
// maintenance (transport.WaitMaintenance), and starts everything that was held
// once it is back. The random wait that keeps clients from all coming back at
// once is part of that, so nothing waits again here (Deck d1581).
func (e *Engine) maintenanceLoop(ctx context.Context) {
	_, seen, _ := e.client.MaintenanceState()
	for {
		on, clears, changed := e.client.MaintenanceState()
		switch {
		case clears != seen:
			seen = clears
			e.serverBack(0)
			if e.onServerBack != nil {
				e.onServerBack()
			}
		case on:
			if e.client.WaitMaintenance(ctx) != nil {
				return
			}
		default:
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
		}
	}
}

// SetServerBackFunc registers a callback for the server coming back from
// maintenance. On-demand mode uses it to retry what it held (its folders have
// no pair watcher). Set it before Run.
func (e *Engine) SetServerBackFunc(f func()) { e.onServerBack = f }

// serverBack tells every watched pair the server works again: whatever a
// failure was holding back runs after delay (see watch.Options.ServerBack).
func (e *Engine) serverBack(delay time.Duration) {
	e.notePushed(nil) // not a notice of our own upload: the round must run
	e.watchMu.Lock()
	chans := make([]chan time.Duration, 0, len(e.triggersBack))
	for _, ch := range e.triggersBack {
		chans = append(chans, ch)
	}
	e.watchMu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- delay:
		default:
		}
	}
}
