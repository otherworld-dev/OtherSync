// Package watch drives continuous sync: a platform watcher reports changed local
// paths, an external trigger (notify_push) and a poll interval round it out, and
// all sources are debounced and funnelled into a single serialized sync callback
// so runs never overlap. The watcher is recursive ReadDirectoryChangesW on
// Windows (one handle for the whole tree) and fsnotify elsewhere.
package watch

import (
	"context"
	"log/slog"
	"time"
)

// Options configures the watch loop.
type Options struct {
	Root         string        // local directory to watch (recursively)
	PollInterval time.Duration // how often to poll the remote (0 disables)
	Debounce     time.Duration // quiet period after activity before syncing
	// External, if non-nil, is an additional trigger source (e.g. a notify_push
	// "notify_file" event). A receive arms a debounced sync; the push carries no
	// path, so it runs OnPush (a remote-delta reconcile) when set, else a full sync.
	External <-chan struct{}
	// OnPush, if non-nil, handles an External (push) trigger instead of a full
	// SyncFunc pass. A push only means "the server changed", so this reconciles the
	// remote delta without the full local walk. The poll uses it too (see below).
	OnPush func(ctx context.Context) error
	// FullSyncEvery bounds how often the poll does a full local-walking sync. Most
	// polls run the fast OnPush remote-delta (the watcher already covers live local
	// edits); a full pass runs only this often, as a safety net for local changes
	// the watcher missed — so a fast push isn't stuck behind a ~30s walk every poll.
	// Zero defaults to 1 hour. Ignored when OnPush is nil (every poll is then full).
	FullSyncEvery time.Duration
	// FullSync, if non-nil, forces a full local-walking pass on the next fire — for
	// changes that reclassify LOCAL files (name allow-list / escape-list), which a
	// remote-delta trigger wouldn't pick up.
	FullSync <-chan struct{}
	// UserSync, if non-nil, is a sync the user asked for: "Sync now", or
	// "Resume syncing" on a folder the damage guard had paused. It runs like an
	// External trigger, but it also lifts the failure backoff. The backoff
	// spaces out automatic retries to spare a struggling server; it must not
	// swallow a request somebody is waiting on, and a paused folder is itself
	// counted as a failed pass, so a resume sent down External did nothing
	// until the hold ran out, up to an hour later (Deck #589).
	UserSync <-chan struct{}
	// Nudge, if non-nil, carries absolute local paths to sync exactly as if the
	// watcher had reported them: an upload put off while another program had
	// the file open is nudged once that program lets go, since closing a file
	// need not write to it and so need not raise a watcher event.
	Nudge <-chan string
	// RetryChanges is how long after a failed sync of local changes those paths
	// are tried again, doubling with each failure in a row up to an hour. Zero
	// means a minute. Without it the paths were dropped, and the full pass that
	// would find them again is held back by the same failure (Deck #691).
	RetryChanges time.Duration
	// ServerFault, if set, says whether a failed pass's error is the server
	// answering with an error of its own (a 5xx), rather than not being
	// reached. A change that syncs fine lifts the backoff an outage left, but
	// not one a server fault left: the server was reachable all along, so a
	// small upload getting through says nothing about the heavy pass (Deck
	// #1004). Nil treats every failure as an outage.
	ServerFault func(error) bool
	// ServerBack, if non-nil, says the server works again: push reconnected
	// (its login goes through the server itself), maintenance ended, or a
	// server that answered nothing answers again (agent.outageLoop). With
	// nothing held back it runs like an External trigger. Otherwise it lifts
	// the failure backoff after the delay it carries, and everything that
	// failed is tried again then; a catch-up sent down External was dropped
	// by that same backoff, and the next look at the server came up to an
	// hour after it was back (Deck d1581).
	//
	// A server can also be knocked over by the pass itself (Deck #1004), come
	// back, and be asked for the same again. So the first lift after things
	// last worked is free, and each one after it waits longer, from
	// PollInterval up to an hour.
	ServerBack <-chan time.Duration
	// Maintenance, if set, says whether a pass failed because the server is in
	// maintenance. Nothing was asked of the server then, so it is not a
	// failure to space out retries after: ServerBack says when it is over.
	Maintenance func(error) bool
	// PushIsOwn, if set, is asked before a push runs OnPush and says whether
	// everything the server reported since the last push was our own upload,
	// already in the baseline; that round is then skipped (Deck d1103). It is
	// asked once per push, so it may consume what it judged. Never asked for a
	// sync the user asked for.
	PushIsOwn func(ctx context.Context) bool
}

// SyncFunc performs one reconciliation. It is always called serially. changed
// lists the absolute local paths touched since the previous run (for a scoped
// sync); it is nil for a full sync — on startup, on the poll, and after a remote
// push — so callers should treat nil as "reconcile everything".
type SyncFunc func(ctx context.Context, changed []string) error

// overflowSignal is sent on the events channel by a platform watcher when its
// change buffer overflowed and the specific changed paths were lost. runLoop
// responds with a prompt full local scan to recover them, rather than waiting for
// the (now hourly) periodic full pass.
const overflowSignal = "\x00watch-overflow"

// runLoop debounces changed paths from events plus poll/external triggers and
// dispatches syncs serially, until ctx is cancelled. It runs one full sync on
// start. A push (External) forces the next pass to be full. Platform watchers
// feed events with changed absolute paths.
func runLoop(ctx context.Context, opts Options, sync SyncFunc, events <-chan string) error {
	if opts.Debounce <= 0 {
		opts.Debounce = 2 * time.Second
	}
	if opts.FullSyncEvery <= 0 {
		opts.FullSyncEvery = time.Hour
	}
	if opts.RetryChanges <= 0 {
		opts.RetryChanges = time.Minute
	}
	// Consecutive pass failures gate the poll/push retries with exponential
	// backoff. Without it a failing pass is re-attempted at full poll cadence —
	// and when the failure is the server buckling under the scan itself, that
	// relentless retry is a DoS loop that never lets it recover (observed in the
	// field: a cold crawl re-fired every 5 minutes for days). Local edits are
	// still synced during backoff (scoped and cheap); only the remote-walking
	// poll/push triggers wait.
	var failStreak int
	var holdUntil time.Time
	var lastFault bool // the last failed pass was a server fault (see Options.ServerFault)
	base := opts.PollInterval
	if base <= 0 {
		base = 5 * time.Minute
	}
	backoff := func(n int) time.Duration { // after n in a row: base, doubling up to an hour
		if d := base << uint(min(n-1, 12)); d > 0 && d < time.Hour {
			return d
		}
		return time.Hour
	}
	var lifts int          // times ServerBack lifted the backoff since a pass last worked
	var lastLift time.Time // ...and when it last did
	inMaintenance := func(err error) bool { return opts.Maintenance != nil && opts.Maintenance(err) }
	note := func(err error) {
		if err == nil || ctx.Err() != nil {
			failStreak = 0
			holdUntil = time.Time{}
			lastFault = false
			lifts = 0
			return
		}
		if inMaintenance(err) {
			// Held, in case ServerBack never comes, but not counted.
			if until := time.Now().Add(base); until.After(holdUntil) {
				holdUntil = until
			}
			slog.Info("the server is in maintenance; this folder syncs again when it is back")
			return
		}
		failStreak++
		lastFault = opts.ServerFault != nil && opts.ServerFault(err)
		d := backoff(failStreak)
		holdUntil = time.Now().Add(d)
		slog.Warn("sync failing; backing off", "failures", failStreak, "retry_in", d)
	}
	holding := func() bool { return time.Now().Before(holdUntil) }

	// A full pass that failed is still owed: only it finds the local changes
	// nothing reported, made while the app was closed or lost by the watcher.
	fullOwed := false
	runSync := func(reason string, changed []string) error {
		slog.Info("sync triggered", "reason", reason)
		err := sync(ctx, changed)
		if err != nil && ctx.Err() == nil {
			slog.Error("sync failed", "err", err)
		}
		fullOwed = err != nil
		note(err)
		return err
	}
	// A sync of local changes keeps its own failure count. Fed into note(), a
	// change that keeps failing (a path the server refuses) held pushes and
	// polls back for hours with every retry (Deck #691). A success still lifts
	// the backoff: it shows the server is reachable again.
	var changeFails int
	runChange := func(changed []string) error {
		slog.Info("sync triggered", "reason", "change")
		err := sync(ctx, changed)
		switch {
		case err == nil:
			changeFails = 0
			if !lastFault {
				note(nil) // it reached the server: lift any outage backoff, as before
			}
		case inMaintenance(err):
			note(err) // kept and tried again, without counting as a failure
		case ctx.Err() == nil:
			changeFails++
			slog.Error("sync failed", "err", err)
		}
		return err
	}
	runPush := func(reason string) {
		slog.Info("sync triggered", "reason", reason)
		err := opts.OnPush(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("remote-delta sync failed", "reason", reason, "err", err)
		}
		note(err)
	}

	// Initial reconciliation so we start from a consistent state.
	runSync("startup", nil)
	lastFull := time.Now() // last full local-walking sync (startup counts)

	var poll <-chan time.Time
	if opts.PollInterval > 0 {
		t := time.NewTicker(opts.PollInterval)
		defer t.Stop()
		poll = t.C
	}

	var debounce <-chan time.Time        // nil until armed by an event
	changed := make(map[string]struct{}) // local paths touched since the last fire
	pushed := false                      // a push (no path) is pending for this window
	mustRun := false                     // ...and it is not a notice of our own upload, so never skipped as one
	forceFull := false                   // watcher overflowed → recover with a full scan
	var retry <-chan time.Time           // armed when a sync of local changes failed
	retryPaths := make(map[string]struct{})
	var back <-chan time.Time // armed when ServerBack is to lift the backoff
	var backAt time.Time
	for {
		select {
		case <-ctx.Done():
			return nil

		case p := <-events:
			if p == overflowSignal {
				forceFull = true // lost the specific paths — full scan needed
			} else {
				changed[p] = struct{}{}
			}
			debounce = time.After(opts.Debounce)

		case p := <-opts.Nudge:
			changed[p] = struct{}{}
			debounce = time.After(opts.Debounce)

		case <-retry:
			retry = nil
			for p := range retryPaths {
				changed[p] = struct{}{}
			}
			retryPaths = make(map[string]struct{})
			debounce = time.After(opts.Debounce)

		case <-opts.External:
			pushed = true // remote push: reconcile the server delta on the next fire
			debounce = time.After(opts.Debounce)

		case d := <-opts.ServerBack:
			if !holding() && len(retryPaths) == 0 && !fullOwed {
				pushed, mustRun = true, true
				debounce = time.After(opts.Debounce)
				break
			}
			at := time.Now().Add(d)
			if lifts > 0 {
				if t := lastLift.Add(backoff(lifts)); t.After(at) {
					at = t
				}
			}
			if back == nil || at.Before(backAt) {
				backAt = at
				back = time.After(time.Until(at))
				slog.Info("the server is back; catching up", "in", time.Until(at).Round(time.Second))
			}

		case <-back:
			back = nil
			if failStreak > 0 { // maintenance alone leaves nothing to space out
				lifts++
				lastLift = time.Now()
			}
			holdUntil = time.Time{}
			for p := range retryPaths {
				changed[p] = struct{}{}
			}
			retryPaths = make(map[string]struct{})
			retry = nil
			if fullOwed {
				forceFull = true
			} else {
				pushed, mustRun = true, true
			}
			debounce = time.After(opts.Debounce)

		case <-opts.UserSync:
			failStreak = 0 // asked for by the user: not a retry to space out
			holdUntil = time.Time{}
			pushed = true
			mustRun = true
			debounce = time.After(opts.Debounce)

		case <-opts.FullSync:
			forceFull = true // name-rule change: full local rescan, not a remote delta
			debounce = time.After(opts.Debounce)

		case <-debounce:
			debounce = nil
			paths := make([]string, 0, len(changed))
			for p := range changed {
				paths = append(paths, p)
			}
			changed = make(map[string]struct{})
			doPush, must := pushed, mustRun
			pushed, mustRun = false, false

			// A watcher overflow lost the specific paths, so do a full local scan to
			// recover — it covers the changed paths and the remote, so skip the rest.
			if forceFull {
				forceFull = false
				runSync("overflow", nil)
				lastFull = time.Now()
				break
			}

			// Local changes carry their paths (scoped/targeted reconcile). A push
			// reconciles the remote delta separately — both can fire in one window.
			if len(paths) > 0 {
				if err := runChange(paths); err != nil && ctx.Err() == nil {
					for _, p := range paths {
						retryPaths[p] = struct{}{}
					}
					d := opts.RetryChanges << uint(max(0, min(changeFails-1, 12)))
					if d > time.Hour || d <= 0 {
						d = time.Hour
					}
					if inMaintenance(err) {
						d = base // only in case ServerBack never comes
					}
					retry = time.After(d)
				}
			}
			if doPush {
				if holding() {
					slog.Debug("push skipped; backing off after failures", "until", holdUntil)
				} else if !must && opts.PushIsOwn != nil && opts.PushIsOwn(ctx) {
					slog.Info("push skipped; the server only reported our own upload")
				} else if opts.OnPush != nil {
					runPush("push")
				} else {
					runSync("push", nil) // no delta handler → full pass
				}
			}

		case <-poll:
			// Most polls run the fast remote-delta (the watcher already covers live
			// local edits), so a push isn't stuck behind a ~30s walk. A full pass —
			// the safety net for local changes the watcher missed — runs only every
			// FullSyncEvery.
			if holding() {
				slog.Debug("poll skipped; backing off after failures", "until", holdUntil)
			} else if opts.OnPush != nil && time.Since(lastFull) < opts.FullSyncEvery {
				runPush("poll")
			} else {
				runSync("poll", nil)
				lastFull = time.Now()
			}
		}
	}
}
