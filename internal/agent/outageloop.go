package agent

import (
	"context"
	"log/slog"
	"time"

	"github.com/otherworld-dev/othersync/internal/transport"
)

// outageWaits are the gaps between looks at a server that is down; the last one
// repeats. A var so tests can shorten it.
var outageWaits = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

const outageLookTimeout = 30 * time.Second

// outageLoop notices the server coming back from an outage (Deck d1582). Failed
// passes space themselves out, up to an hour, and the only thing that cut that
// short was push reconnecting. A server without push, or one whose push stayed
// connected throughout, was left alone for the rest of the hour after it was
// back.
//
// After a failed pass it asks for the root folder alone, one small request. If
// that fails too the server is down, and it is asked again until it answers. If
// it works, the server was up all along and the pass itself is what fails, so
// the wait stays: lifting it would put a server that buckles under the listing
// straight back under it (Deck #1004).
func (e *Engine) outageLoop(ctx context.Context) {
	failed := e.pairHealth().failed
	for {
		select {
		case <-ctx.Done():
			return
		case <-failed:
		}
		if e.waitOutage(ctx) {
			slog.Info("the server answers again after an outage")
			e.serverBack(crawlStagger())
		}
	}
}

// waitOutage reports whether the server was down and has come back with folders
// still waiting for it.
func (e *Engine) waitOutage(ctx context.Context) bool {
	down := false
	for i := 0; ; i++ {
		if len(e.PairHealths()) == 0 {
			return false // a pass got through meanwhile
		}
		if !e.Paused() {
			switch e.lookAtServer(ctx) {
			case serverAnswers:
				return down
			case serverHeld:
				return false // maintenanceLoop says when that is over
			case serverDown:
				down = true
			}
		}
		t := time.NewTimer(transport.Jitter(outageWaits[min(i, len(outageWaits)-1)]))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

type serverLook int

const (
	serverDown    serverLook = iota // no answer, or an error of its own
	serverAnswers                   // any other answer, a refusal included
	serverHeld                      // in maintenance
)

func (e *Engine) lookAtServer(ctx context.Context) serverLook {
	ctx, cancel := context.WithTimeout(ctx, outageLookTimeout)
	defer cancel()
	err := e.client.LookOnce(ctx)
	switch code := transport.StatusCode(err); {
	case err == nil, code > 0 && code < 500:
		return serverAnswers
	case transport.IsMaintenance(err):
		return serverHeld
	}
	return serverDown
}
