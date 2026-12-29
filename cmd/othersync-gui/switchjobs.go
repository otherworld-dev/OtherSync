package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// One account's file availability can change at a time. A switchJob is that
// change while it runs: it belongs to one account, carries its progress, and is
// what Cancel acts on.

const (
	jobScan    = "scan"    // checking the folder before anything changes
	jobConvert = "convert" // turning the files there into virtual files
	jobRevert  = "revert"  // turning them back
	jobSwitch  = "switch"  // the switch itself
	jobFinish  = "finish"  // giving up the virtual-files root after it (stillvirtual.go)
)

type switchJob struct {
	acct string
	kind string
	// resumed: work that picks up again by itself if it is cut short, such as a
	// conversion found half done at start. It doesn't stop another account.
	resumed     bool
	cancel      context.CancelFunc // nil when it can't be cancelled
	asked       atomic.Bool        // the user pressed Cancel, rather than something else stopping it
	done, total atomic.Int64
	ended       chan struct{}
	once        sync.Once
}

// beginJob starts a job for an account, or says why it can't: one is already
// running. overConvert lets it take over from the account's own conversion,
// which is cancelled and waited for first.
func (a *App) beginJob(acct, kind string, cancel context.CancelFunc, overConvert bool) (*switchJob, string) {
	if j := a.jobOf(acct); overConvert && j != nil && j.kind == jobConvert && j.cancel != nil {
		j.cancel()
		select {
		case <-j.ended:
		case <-time.After(stopFoldersTimeout):
			return nil, "Files are still being converted. Try again in a minute."
		}
	}
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	for _, j := range a.jobs {
		if j.acct == acct {
			return nil, "This account's file availability is already being changed. Wait for that to finish first."
		}
		if !j.resumed {
			return nil, "The file availability of " + accountName(j.acct) + " is being changed. Only one account can change at a time, so wait for that to finish first."
		}
	}
	return a.putJob(acct, kind, cancel), ""
}

// takeOverJob replaces an account's running job with the next stage of the
// same change (the switch hands over to its background conversion).
func (a *App) takeOverJob(acct, kind string, cancel context.CancelFunc, resumed bool) *switchJob {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	j := a.putJob(acct, kind, cancel)
	j.resumed = resumed
	return j
}

// putJob records a job; switchMu is held.
func (a *App) putJob(acct, kind string, cancel context.CancelFunc) *switchJob {
	if a.jobs == nil {
		a.jobs = map[string]*switchJob{}
	}
	j := &switchJob{acct: acct, kind: kind, cancel: cancel, ended: make(chan struct{})}
	a.jobs[acct] = j
	return j
}

// endJob ends a job. One that has been taken over leaves its successor alone.
func (a *App) endJob(j *switchJob) {
	a.switchMu.Lock()
	if a.jobs[j.acct] == j {
		delete(a.jobs, j.acct)
	}
	a.switchMu.Unlock()
	j.once.Do(func() { close(j.ended) })
}

// jobOf returns the job running for an account, or nil.
func (a *App) jobOf(acct string) *switchJob {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	return a.jobs[acct]
}

// cancelJob is the user's Cancel: it stops the account's running job if it is
// of that kind. Another account's is never touched.
func (a *App) cancelJob(acct, kind string) {
	if j := a.jobOf(acct); j != nil && j.kind == kind && j.cancel != nil {
		j.asked.Store(true)
		j.cancel()
	}
}

// jobProgress is a job as the UI shows it: its kind ("" when none runs) and
// how far it is.
func (a *App) jobProgress(acct string) (kind string, done, total int) {
	j := a.jobOf(acct)
	if j == nil {
		return "", 0, 0
	}
	return j.kind, int(j.done.Load()), int(j.total.Load())
}

// switchUnderWay says why an account can't be stopped now ("" = any account):
// its files are part way through a change the user asked for. A scan changes
// nothing and a resumed conversion picks up again, so neither counts.
func (a *App) switchUnderWay(acct string) string {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	for _, j := range a.jobs {
		if (acct == "" || acct == j.acct) && j.kind != jobScan && !j.resumed {
			return "The file availability of " + accountName(j.acct) + " is being changed. Wait for that to finish first."
		}
	}
	return ""
}

// converting reports whether an account's folder is being converted.
func (a *App) converting(acct string) bool {
	j := a.jobOf(acct)
	return j != nil && j.kind == jobConvert
}
