package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/otherworld-dev/othersync/internal/account"
	"github.com/otherworld-dev/othersync/internal/activity"
	"github.com/otherworld-dev/othersync/internal/agent"
	"github.com/otherworld-dev/othersync/internal/applog"
	"github.com/otherworld-dev/othersync/internal/autostart"
	"github.com/otherworld-dev/othersync/internal/brand"
	"github.com/otherworld-dev/othersync/internal/cfapi"
	"github.com/otherworld-dev/othersync/internal/config"
	"github.com/otherworld-dev/othersync/internal/engine"
	"github.com/otherworld-dev/othersync/internal/license"
	"github.com/otherworld-dev/othersync/internal/notify"
	"github.com/otherworld-dev/othersync/internal/overlay"
	"github.com/otherworld-dev/othersync/internal/policy"
	"github.com/otherworld-dev/othersync/internal/psquote"
	"github.com/otherworld-dev/othersync/internal/shellmenu"
	"github.com/otherworld-dev/othersync/internal/shellns"
	"github.com/otherworld-dev/othersync/internal/transfer"
	"github.com/otherworld-dev/othersync/internal/transport"
	"github.com/otherworld-dev/othersync/internal/update"
	"github.com/otherworld-dev/othersync/internal/vfs"
	"github.com/otherworld-dev/othersync/internal/winname"
)

// App is the Wails-bound service: its exported methods are callable from the
// frontend, and it forwards engine changes to the UI as events.
type App struct {
	// trayNowAt/trayNowDTO cache the tray's composed status (trayNow); only
	// animateTray's goroutine touches them.
	trayNowAt  time.Time
	trayNowDTO NowStatusDTO
	// attn caches Attention for NowStatus and the tray (cachedAttention);
	// attnAt zero = refresh on the next read.
	attnMu  sync.Mutex
	attn    AttentionInfo
	attnAt  time.Time
	attnGen uint64 // bumped by attentionChanged

	// The "what's happening now" status (now.go): on-demand downloads
	// streamed through the filter, and the throttle for the "now" event.
	hjobs     hydrateJobs
	nowEmOnce sync.Once
	nowEm     *nowEmitter
	revealMu  sync.Mutex // guards revealAt
	revealAt  time.Time  // when the pending nudgeAfter fires (past = none)

	app             *application.App
	ctx             context.Context
	eng             *agent.Engine
	status          statusLine // the shown engine's status text; only via setStatus/Status/status.get
	statusWin       *application.WebviewWindow
	statusTab       string // tab the status window should open on ("" = default)
	settingsWin     *application.WebviewWindow
	loginWin        *application.WebviewWindow
	loginMu         sync.Mutex         // guards loginCancel
	setupMu         sync.Mutex         // guards setupOpen
	setupOpen       map[string]bool    // accounts whose setup is still choosing a folder (GitHub #11)
	loginCancel     context.CancelFunc // cancels the in-flight login-flow poll (nil when none)
	shareWin        *application.WebviewWindow
	sharePath       string
	pendingShare    string // local path to share once the engine is ready
	versionsWin     *application.WebviewWindow
	versionPath     string
	pendingVersions string // local path to show versions for once the engine is ready
	tray            *application.SystemTray
	flyout          *application.WebviewWindow // the tray flyout panel (for live resize)
	engCancel       context.CancelFunc         // stops the running engine (sign-out)
	logsWin         *application.WebviewWindow
	appWinsMu       sync.Mutex                            // guards appWins + appOpening (accessed from binding, event and main goroutines)
	appWins         map[string]*application.WebviewWindow // Nextcloud-app windows by app id
	appOpening      map[string]bool                       // opens in flight (coalesces double-clicks during the slow app-list fetch)
	pendingApp      string                                // app id to open once the engine is ready (--app launch)
	startRetrying   atomic.Bool                           // one engine-start retry loop at a time
	authLost        atomic.Bool                           // the server turned our credentials down; cleared once an engine starts
	started         chan struct{}                         // closed once the Wails main loop runs (see afterStart); nil = assume running
	overlayServe    sync.Once                             // the status pipe is process-global; serve it once
	thumbs          thumbFetcher                          // server previews for online-only files (thumbnail.go)
	appsCacheMu     sync.Mutex
	appsCache       []transport.App // last-fetched navigation apps (flyout refreshes keep it warm)
	appsCacheAt     time.Time
	onDemandMounts  map[string]*odMount // local dir -> active mount; only via mounts()/addMount/… (mapsMu)
	mapsMu          sync.RWMutex        // guards onDemandMounts, secondaries and odMount.watcher
	pendingKeep     string              // on-demand path to pin once mounts are ready
	pendingFree     string              // on-demand path to free up once mounts are ready
	// "Sync this first" from the Explorer menu (syncfirst.go): the paths asked
	// for before the engine was ready, and when each kind of toast was last
	// shown. All three guarded by syncFirstMu.
	syncFirstMu      sync.Mutex
	pendingSyncFirst []string
	syncFirstSaid    map[string]time.Time
	// engineMu is held while accounts are stopped and started (a mode switch,
	// an account switch, a sign-in or sign-out, the start retry), so two of
	// those never work on the engines at once. Never taken on the UI thread:
	// starting an engine talks to the server.
	engineMu sync.Mutex
	// closing is set once the app is on its way out.
	closing atomic.Bool
	// testSteps replaces a mode switch's outside effects in tests.
	testSteps *modeSteps
	// switchMu guards everything below about changing an account's file
	// availability (syncmode.go, switchjobs.go, adopt.go).
	switchMu sync.Mutex
	jobs     map[string]*switchJob // account ID -> the change running for it
	held     map[string]bool       // accounts whose folders are held while they change
	// pendingAdopt holds the plan from the last "ondemand-scan" so the confirmed
	// "ondemand-adopt" acts on exactly what the user was shown. preMountAdopt is
	// the confirmed plan staged for mountOnDemandWith, which runs its Apply
	// between registering the sync root and starting the write-back watcher —
	// the watcher must never see adopt's local mutations as user actions.
	pendingAdopt  *adoptPending
	preMountAdopt *adoptPending
	// mountRefused is why an account's folder wasn't mounted last time (account
	// ID -> message), e.g. because it overlaps another account's folder.
	mountRefused map[string]string
	// mountWaits marks the accounts whose folder was refused because another
	// account uses it: it is mounted once that one lets go (mountFreed).
	mountWaits map[string]bool
	// finishFailed is why an account now on live files couldn't give up its
	// virtual-files root last time (account id -> message; stillvirtual.go).
	finishFailed map[string]string
	// setupPrev holds an account's folder setup while its setup asks whether
	// to keep the files in a folder it recorded provisionally (guarded by setupMu).
	setupPrev map[string]setupFolder
	// setupReturn maps a newly added account to the account that was shown
	// before it signed in. Setup works on the shown account, so the new one is
	// shown while its setup runs and the earlier one comes back once it ends
	// (guarded by setupMu).
	setupReturn map[string]string
	// leftoversSwept: the once-per-launch clean-up of leftover roots has run.
	leftoversSwept atomic.Bool
	vfsToastMu     sync.Mutex
	lastVfsToast   time.Time  // rate-limits on-demand error toasts
	etags          *etagStore // last-synced server ETag per remote path (conflict baseline)
	fileids        *etagStore // remote path -> oc:fileid, for down-sync rename detection
	mountroots     *etagStore // remote paths that are the ROOT of a received share / mount (Deck #557)

	// Side-by-side accounts: a.eng is the PRIMARY (default) account the UI
	// shows; every other configured account runs a secondary engine that syncs
	// its own pairs concurrently in the background (toasts surface its
	// conflicts/errors; the Settings account list shows its status).
	secondaries map[string]*secondaryEngine // account ID -> background engine; only via secs()/addSecondary/… (mapsMu)
	acctMu      sync.Mutex
	acctStatus  map[string]string // account ID -> latest engine status line
	// acctStatusAt is when recordAcctStatus last changed an account's line
	// (for the quiet period on "Scanning…"/"Syncing…"); guarded by acctMu.
	acctStatusAt map[string]time.Time
	// Signing in again (signinagain.go), all under acctMu. authLostIDs holds
	// the accounts whose credentials the server turned down; they are not
	// started again until they sign in. signInFor is the account the sign-in
	// window is asking to sign in again ("" = whichever needs it, else a new
	// account), and showOnSignIn the account to show once it has signed in
	// again: the shown one that lost its sign-in while another carried on, or
	// one picked in the account switcher that had to sign in first.
	authLostIDs  map[string]bool
	signInFor    string
	signInOther  bool // the window's "Sign in to a different account instead" was chosen
	showOnSignIn string

	licMu sync.Mutex
	lic   license.Info  // current business-licence state (gates business-tier features)
	pol   policy.Policy // admin policy — applied ONLY when business-licensed
}

// secondaryEngine is a background sync engine for a non-primary account.
type secondaryEngine struct {
	eng    *agent.Engine
	cancel context.CancelFunc
}

// odMount is an active on-demand (virtual-files) mount.
type odMount struct {
	connKey    int64
	remoteRoot string
	watcher    *vfs.Watcher
	accountID  string // owning account (mounts are torn down with their engine)
	// convertCancel aborts a background conversion of this root, in either
	// direction (nil if there never was one). Unmounting cancels it, so the
	// marking stops cleanly: converted files stay converted, the rest stay
	// plain. Only via setConvertCancel/stopConvert (mapsMu).
	convertCancel context.CancelFunc
	// healCancel stops the periodic state heal (vfsheal.go) when the mount goes.
	healCancel context.CancelFunc
}

// The mount and secondary-engine maps are read from the tray's goroutine
// (NowStatus, twice a second) as well as Wails calls, so every access goes
// through these helpers under mapsMu. Readers range over a copy, and nobody
// holds the lock while calling into an engine or a watcher. setWatcher guards
// an odMount's watcher field for the same reader.

// mounts returns a copy of the on-demand mounts (local dir -> mount).
func (a *App) mounts() map[string]*odMount {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	out := make(map[string]*odMount, len(a.onDemandMounts))
	for k, v := range a.onDemandMounts {
		out[k] = v
	}
	return out
}

// mount returns the mount at dir, or nil.
func (a *App) mount(dir string) *odMount {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	return a.onDemandMounts[dir]
}

// mountsReady reports whether any mount has ever been registered (the
// "mounts not ready yet" test of the Explorer verbs).
func (a *App) mountsReady() bool {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	return a.onDemandMounts != nil
}

func (a *App) addMount(dir string, m *odMount) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	if a.onDemandMounts == nil {
		a.onDemandMounts = map[string]*odMount{}
	}
	a.onDemandMounts[dir] = m
}

func (a *App) dropMount(dir string) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	delete(a.onDemandMounts, dir)
}

// setWatcher sets (or clears, w nil) a mount's write-back watcher.
func (a *App) setWatcher(m *odMount, w *vfs.Watcher) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	m.watcher = w
}

func (a *App) setConvertCancel(m *odMount, cancel context.CancelFunc) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	m.convertCancel = cancel
}

// stopConvert stops a conversion running in a mount.
func (a *App) stopConvert(m *odMount) {
	a.mapsMu.RLock()
	cancel := m.convertCancel
	a.mapsMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

// watcherOf reads a mount's watcher under the lock setWatcher takes.
func (a *App) watcherOf(m *odMount) *vfs.Watcher {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	return m.watcher
}

// secs returns a copy of the background engines (account ID -> engine).
func (a *App) secs() map[string]*secondaryEngine {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	out := make(map[string]*secondaryEngine, len(a.secondaries))
	for k, v := range a.secondaries {
		out[k] = v
	}
	return out
}

// secondary returns the background engine for an account, or nil.
func (a *App) secondary(id string) *secondaryEngine {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	return a.secondaries[id]
}

func (a *App) secondaryCount() int {
	a.mapsMu.RLock()
	defer a.mapsMu.RUnlock()
	return len(a.secondaries)
}

func (a *App) addSecondary(id string, se *secondaryEngine) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	if a.secondaries == nil {
		a.secondaries = map[string]*secondaryEngine{}
	}
	a.secondaries[id] = se
}

func (a *App) dropSecondary(id string) {
	a.mapsMu.Lock()
	defer a.mapsMu.Unlock()
	delete(a.secondaries, id)
}

// start brings up the sync engine (if an account is configured) and wires its
// status updates to frontend events. Login UI for the no-account case lands in a
// later stage. engineMu is held.
func (a *App) start(ctx context.Context) { a.startFrom(ctx, nil) }

// startFrom is start for an account that was running a moment ago as prev (nil
// = it wasn't), whose pause the new engine takes over.
func (a *App) startFrom(ctx context.Context, prev *agent.Engine) {
	eng, err := agent.NewEngine(ctx)
	if err != nil {
		slog.Warn("engine not started", "err", err)
		// A configured account whose engine could not start is almost always a
		// server that is briefly unreachable (boot races, outages) — that must
		// NOT read as "Not signed in" and silently strand the app engine-less
		// until a manual relaunch (bit the VM on 2026-08-21, twice). Say what is
		// actually happening and keep retrying.
		//
		// EXCEPT a missing or rejected app password: the account exists but its
		// secret is gone from the keychain (store wiped, profile trouble), or the
		// server refuses it (revoked in the web UI). No amount of retrying brings
		// a credential back — the missing one spun "trying to connect" forever on
		// the VM, and the rejected one sent the server a failed login every 15 s
		// (GitHub #12 testing). It is the auth-lost case: ask for a sign-in.
		if a.hasConfiguredAccount() {
			if isSignInRejected(err) {
				a.afterStart(func() { a.onAuthLost(nil) })
				return
			}
			a.setStatus("Can't reach your server — retrying")
			a.scheduleStartRetry(ctx)
			return
		}
		a.setStatus("Not signed in")
		if a.pendingApp != "" { // a Start-menu app shortcut launched us — say why nothing opened
			notify.Toast(brand.Current.Name, "Sign in first — then "+a.pendingApp+" can open in its own window.", "")
			a.pendingApp = ""
		}
		return
	}
	// One engine per account, whatever ran before.
	if a.eng != nil {
		a.unmountAccount(a.eng.Account.ID)
		a.stopShown()
	}
	a.stopSecondary(eng.Account.ID)
	a.eng = eng
	a.authLost.Store(false)
	a.clearAuthLost(eng.Account.ID)
	a.recordShownMode(eng.Account.ID)
	a.appsCacheMu.Lock()
	a.appsCache, a.appsCacheAt = nil, time.Time{} // stale across engine/account changes
	a.appsCacheMu.Unlock()
	// Windows whose webviews loaded before the engine existed have given up
	// polling for the theme colour by now (fresh install: the flyout loads while
	// the user is still signing in) — push the server theme to them instead.
	if a.app != nil {
		a.app.Event.Emit("accent", eng.ThemeColor())
	}
	// The startup sweep in main runs before any engine exists, and an icon at
	// a new path (an icon-style rev bump) can only be generated with one, so
	// that sweep leaves every shortcut on the old icon. Sweep again now; it is
	// a no-op when nothing needs fixing (#996: pins kept the Nimbo badge).
	go a.repairAppShortcutIcons()
	runCtx, cancel := context.WithCancel(ctx)
	a.engCancel = cancel
	eng.SetStatusFunc(func(s string) {
		a.recordAcctStatus(eng.Account.ID, s)
		a.setStatus(s)
	})
	eng.SetAuthLostFunc(func() { a.onAuthLost(eng) })

	// Serve per-file sync status to the Explorer overlay shell extension, and let
	// the engine poke Explorer to refresh an icon when a file's state changes.
	//
	// Serve ONCE per process: the pipe name is process-global, so serving per
	// engine start meant every restart (mode switches!) failed with "Access is
	// denied" while the pipe stayed bound to the FIRST engine's closure —
	// stale pairs, stale answers (2026-08-21). The closure reads the CURRENT
	// engine at query time instead.
	a.overlayServe.Do(func() {
		if _, err := overlay.Serve(a.ctx, overlay.Handlers{
			Status:    a.fileStatus,
			Thumbnail: a.thumbnailFor,
		}); err != nil {
			slog.Warn("overlay status server not started", "err", err)
		}
	})
	eng.SetOverlayRefresh(overlay.NotifyChange)

	// Live sync-progress → frontend, and animate the tray icon by state.
	eng.SetProgressFunc(func(p agent.SyncProgress) {
		if a.app != nil {
			a.app.Event.Emit("progress", toProgressDTO(p))
		}
		a.nudgeNow()
	})
	// The large-file queue changed (Status → Large files, the flyout's line).
	eng.SetLaneFunc(func() { a.emit("lane"); a.nudgeNow() })
	// The server stopped or started answering again (the line's "Can't reach").
	eng.Client().SetReachFunc(a.nudgeNow)
	// Desktop toasts for conflicts, can't-sync files and sync errors (subject to
	// the user's notifications preference).
	eng.SetToastFunc(notify.Toast)
	notify.SetEnabled(a.NotificationsEnabled())

	// Restore conflict policy + quiet-hours schedule from settings.
	eng.SetConflictPolicy(conflictPolicy(""))
	if d, derr := config.Resolve(); derr == nil {
		if s, serr := d.LoadSettings(); serr == nil {
			eng.SetConflictPolicy(conflictPolicy(s.ConflictPolicy))
			eng.SetPauseSchedule(agent.PauseSchedule{Enabled: s.PauseScheduleEnabled, FromMin: s.PauseFromMin, ToMin: s.PauseToMin})
		}
	}
	eng.SetPauseChangeFunc(func() { a.emit("activity"); a.rebuildTrayMenu(); a.pauseChangedOnDemand(); a.nudgeNow() })
	if prev != nil {
		eng.CopyPauseFrom(prev)
	}
	// notify_push file changes → reconcile on-demand placeholders immediately.
	eng.SetFilesChangedFunc(a.pokeOnDemand)

	// cfapi callbacks (FETCH_DATA/FETCH_PLACEHOLDERS/…) are very chatty during
	// normal browsing, so log them at debug level — visible only with verbose on.
	cfapi.Debug = func(format string, args ...any) { slog.Debug("cfapi", "ev", fmt.Sprintf(format, args...)) }
	a.cleanupStrayOnDemand() // one-time migration: drop old experimental multi-mounts

	go a.animateTray()
	a.rebuildTrayMenu() // populate the tray right-click menu now the engine is up

	a.healBaseDir() // repair a stored baseDir that drifted from the account root

	// Forward engine change-notifications to the frontend; each goroutine exits
	// when the engine is stopped (sign-out), so they don't leak across sessions.
	forwardEvents(runCtx, eng.Recorder().Subscribe(), func() { a.emit("activity") })
	forwardEvents(runCtx, eng.Notifier().Subscribe(), func() { a.emit("notifications") })
	forwardEvents(runCtx, eng.SubscribeConflicts(), func() { a.emit("conflicts"); a.attentionChanged() })
	forwardEvents(runCtx, eng.SubscribeBlocked(), func() { a.emit("blocked"); a.attentionChanged() })
	forwardEvents(runCtx, eng.SubscribeLocked(), func() { a.emit("locks"); a.attentionChanged() })
	forwardEvents(runCtx, eng.SubscribeDetached(), func() { a.emit("detached"); a.attentionChanged() })

	pairs := a.readyFolders(eng)
	go func() {
		_ = eng.Run(runCtx, toAgentPairs(pairs), func(agent.Pair, transfer.Stats) {})
	}()

	// Handle a share requested before the engine was ready (e.g. the app was
	// launched directly from the Explorer "Share" menu).
	if a.pendingShare != "" {
		p := a.pendingShare
		a.pendingShare = ""
		application.InvokeAsync(func() { a.shareLocalPath(p) })
	}
	if a.pendingVersions != "" {
		p := a.pendingVersions
		a.pendingVersions = ""
		application.InvokeAsync(func() { a.versionsLocalPath(p) })
	}
	if a.pendingKeep != "" {
		p := a.pendingKeep
		a.pendingKeep = ""
		application.InvokeAsync(func() { a.keepLocalPath(p) })
	}
	if a.pendingFree != "" {
		p := a.pendingFree
		a.pendingFree = ""
		application.InvokeAsync(func() { a.freeLocalPath(p) })
	}
	for _, p := range a.takePendingSyncFirst() {
		application.InvokeAsync(func() { a.syncFirstLocalPath(p) })
	}
	if a.pendingApp != "" {
		id := a.pendingApp
		a.pendingApp = ""
		go a.openAppWindow(id) // own goroutine: it fetches the app list (network) before any window work
	}

	// Side-by-side accounts: every other configured account syncs concurrently
	// in the background.
	a.startSecondaries(ctx)

	// AFTER every account's mount and cleanupStatusRoots, both of which affect
	// its folder as a cloud sync root. Run earlier and syncSidebar sees no sync
	// root, adds an entry of its own, and the registration that follows puts a
	// second one beside it — which is exactly the duplicate that survived two
	// attempts to fix it further down the call.
	a.syncSidebar()

	// Once per launch, with every account mounted: clear roots and sidebar
	// entries older versions left behind (GitHub #10).
	if a.leftoversSwept.CompareAndSwap(false, true) {
		mounted := map[string]bool{}
		for dir := range a.mounts() {
			mounted[filepath.Clean(dir)] = true
		}
		go a.sweepLeftovers(mounted)
	}
}

// recordAcctStatus stores an engine's latest status line for the per-account
// status shown in the Settings account list.
func (a *App) recordAcctStatus(accountID, s string) {
	a.acctMu.Lock()
	if a.acctStatus == nil {
		a.acctStatus = map[string]string{}
	}
	if a.acctStatus[accountID] != s || a.acctStatusAt[accountID].IsZero() {
		if a.acctStatusAt == nil {
			a.acctStatusAt = map[string]time.Time{}
		}
		a.acctStatusAt[accountID] = time.Now()
	}
	a.acctStatus[accountID] = s
	a.acctMu.Unlock()
}

// fileStatus answers the Explorer extension for a path in any account's folder:
// the shown account first, then the background ones.
func (a *App) fileStatus(p string) string {
	status := "none"
	a.eachEngine(func(e *agent.Engine) {
		if status == "none" {
			status = e.FileStatus(p)
		}
	})
	return status
}

// startSecondaries launches a background sync engine for every configured
// account other than the primary one that hasn't one yet. Secondaries sync
// their own folders under their own mode (readyFolders), honour the same
// conflict policy and quiet hours, and surface problems via desktop toasts and
// the account list; the windows/flyout stay focused on the primary account.
func (a *App) startSecondaries(ctx context.Context) {
	if a.eng == nil {
		return
	}
	d, err := config.Resolve()
	if err != nil {
		return
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return
	}
	primary := a.eng.Account.ID
	for _, ac := range st.Accounts {
		if ac.ID != primary {
			a.startSecondary(ctx, d, ac, nil)
		}
	}
}

// startSecondary starts one background account, unless it already runs. prev is
// its engine from a moment ago (nil = none), whose pause it takes over.
func (a *App) startSecondary(ctx context.Context, d config.Dirs, ac account.Account, prev *agent.Engine) {
	if a.secondary(ac.ID) != nil || ac.ID == a.shownID() {
		return
	}
	// Turned down already: starting it would only send the server another
	// failed login. It starts again once it signs in (completeSignIn).
	if a.isAuthLost(ac.ID) {
		return
	}
	eng, err := agent.NewEngineFor(ctx, ac.ID)
	if err != nil {
		slog.Warn("secondary account engine not started", "account", ac.LoginName, "err", err)
		if isSignInRejected(err) {
			a.markAuthLost(ac.ID)
			notify.RaiseActionable("Sign in required", ac.Address()+" needs signing in again.",
				signInArgs(ac.ID), []notify.ToastButton{{Label: "Sign in", Args: signInArgs(ac.ID)}})
			return
		}
		a.recordAcctStatus(ac.ID, "Not running: "+err.Error())
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	id := ac.ID
	eng.SetStatusFunc(func(s string) { a.recordAcctStatus(id, s); a.emit("account"); a.nudgeNow() })
	eng.SetLaneFunc(func() { a.emit("lane"); a.nudgeNow() })
	eng.Client().SetReachFunc(a.nudgeNow)
	// Its transfers show in "Right now" and in the line's other-account
	// mention, so their progress refreshes them (the "progress" event
	// stays the shown account's).
	eng.SetProgressFunc(func(agent.SyncProgress) { a.nudgeNow() })
	eng.SetToastFunc(notify.Toast)
	eng.SetAuthLostFunc(func() {
		// Only this account's sync stops — don't sign the whole app out.
		a.markAuthLost(id)
		notify.RaiseActionable("Sign in required", eng.Account.Address()+" needs signing in again.",
			signInArgs(id), []notify.ToastButton{{Label: "Sign in", Args: signInArgs(id)}})
		go a.dropTurnedDown(id, eng)
	})
	eng.SetConflictPolicy(conflictPolicy(""))
	if s, serr := d.LoadSettings(); serr == nil {
		eng.SetConflictPolicy(conflictPolicy(s.ConflictPolicy))
		eng.SetPauseSchedule(agent.PauseSchedule{Enabled: s.PauseScheduleEnabled, FromMin: s.PauseFromMin, ToMin: s.PauseToMin})
	}
	// Started while the app is paused (an account added, or brought back
	// after a sign-in), it starts paused like the rest.
	if prev == nil {
		prev = a.eng
	}
	if prev != nil {
		eng.CopyPauseFrom(prev)
	}
	eng.SetFilesChangedFunc(a.pokeOnDemand) // push events reconcile this account's mounts too
	eng.SetOverlayRefresh(overlay.NotifyChange)
	pairs := a.readyFolders(eng)
	a.addSecondary(id, &secondaryEngine{eng: eng, cancel: cancel})
	// Building the engine asked the server things, and the account may have
	// signed out meanwhile. Sign-out removes it from the store and then stops
	// it here, so looking after registering leaves no gap between the two.
	if !accountConfigured(d, id) {
		slog.Info("account signed out while it was starting", "account", ac.LoginName)
		a.stopFinish(id) // readyFolders may have started one
		a.stopSecondary(id)
		return
	}
	a.refreshOverlayRoots() // its mount came before it was listed
	// Its conflicts, can't-sync files and locks count toward "N items
	// need you": drop the cached counts when they change. Only the
	// counts: the windows' "conflicts"/"blocked"/... events reload the
	// shown account's lists.
	forwardEvents(runCtx, eng.SubscribeConflicts(), a.attentionChanged)
	forwardEvents(runCtx, eng.SubscribeBlocked(), a.attentionChanged)
	forwardEvents(runCtx, eng.SubscribeLocked(), a.attentionChanged)
	forwardEvents(runCtx, eng.SubscribeDetached(), a.attentionChanged)
	slog.Info("secondary account syncing", "account", ac.LoginName, "server", ac.ServerURL, "pairs", len(pairs))
	go func() {
		_ = eng.Run(runCtx, toAgentPairs(pairs), func(agent.Pair, transfer.Stats) {})
	}()
}

// dropTurnedDown stops a background account whose sign-in was turned down, once
// whatever is being restarted or switched is done with it. Not if it has been
// started again since: that engine finds out for itself.
func (a *App) dropTurnedDown(id string, eng *agent.Engine) {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if se := a.secondary(id); se != nil && se.eng == eng {
		a.stopSecondary(id)
	}
}

// mountSecondaryOnDemand mounts a background account's whole-account virtual
// root. The root is the account's own whole-account pair directory when it has
// one, else the account's own folder (the one it used while it was the shown
// account); only a brand-new account gets a fresh "Nimbo - <user>" folder.
// Before the account folder was per account, this fell straight through to a fresh folder, so every account switch moved the
// account to a different folder and left the old sync root behind (#10, #11).
func (a *App) mountSecondaryOnDemand(eng *agent.Engine) {
	a.refuseMount(eng.Account.ID, "")
	// The same order as the shown account (onDemandRootOrder). The account
	// folder only counts once it has been mounted: in "choose" mode it is the
	// PARENT of the account's live folders, and mounting that would lay
	// placeholders over them. (Switching this account to virtual files records
	// the folder the user was shown as its root, so it is found before this.)
	base := eng.StoredBaseDir()
	if base != "" && !cfapi.ShellSyncRootRegistered(base) {
		base = ""
	}
	root := onDemandRootOrder(wholeAccountPair(eng), eng.OnDemandRoot(), base)
	if root == "" {
		// A fresh folder nobody chose: never one that already holds files,
		// which would be taken for this account's own and uploaded.
		home, _ := os.UserHomeDir()
		var claimed []accountFolder
		if d, st, ok := accountsAndDirs(); ok {
			claimed = otherAccountFolders(d, st, eng.Account.ID)
		}
		usable := unchosenUsable(cfapi.ShellSyncRootRegistered, accountCount() <= 1)
		root = suggestAccountFolder(home, eng.Account.LoginName, claimed, usable)
		if root == "" {
			a.refuseMount(eng.Account.ID, "There is no free, empty folder to use for this account. Choose a folder for it in Settings.")
			a.warnNoFolder(eng)
			return
		}
		// Recorded so the location is stable across launches, and as a
		// whole-account folder for live mode to pick up later. Put away, not
		// added: this account must have no live pair while its files are virtual.
		err := errors.Join(eng.SetOnDemandRoot(root), eng.ParkPairs([]config.SyncPair{{LocalDir: root}}))
		if err != nil {
			slog.Warn("secondary on-demand: could not record account root", "account", eng.Account.LoginName, "err", err)
		}
	} else if !a.rootReady(eng, root) {
		return // renamed or moved away: wait for it rather than re-create it
	}
	if msg := a.syncClashFor(eng.Account.ID, root); msg != "" {
		a.refuseShared(eng.Account.ID, msg)
		a.warnFolderClash(eng.Account, root, msg)
		return
	}
	if eng.StoredBaseDir() == "" {
		_ = eng.SetBaseDir(root)
	}
	etags, fileids, mountroots := a.vfsStoresFor(eng.Account.ID)
	if err := a.mountOnDemandWith(eng, etags, fileids, mountroots, root, ""); err != nil {
		slog.Warn("secondary on-demand mount failed", "account", eng.Account.LoginName, "dir", root, "err", err)
	}
}

// unmountAccount disconnects one account's on-demand mounts (used when only
// that account stops, e.g. auth loss, removal or a mode switch).
func (a *App) unmountAccount(accountID string) {
	for dir, m := range a.mounts() {
		if m.accountID != accountID {
			continue
		}
		a.stopConvert(m)
		if w := a.watcherOf(m); w != nil {
			w.Close()
		}
		if m.healCancel != nil {
			m.healCancel()
		}
		// Disconnect, never Unmount: this path runs on transient auth loss, and
		// CfUnregisterSyncRoot's documented sweep strips the cloud state from
		// the whole tree (the #580 flattener). The registration stays; a
		// re-auth remounts over it (UPDATE flag).
		cfapi.Disconnect(dir, m.connKey)
		a.dropMount(dir)
		slog.Info("on-demand mount disconnected", "dir", dir, "account", accountID)
	}
	a.refreshOverlayRoots()
}

// refreshOverlayRoots tells each engine which virtual-files folders of its own
// account the Explorer shell extension should get a real status for. On-demand
// mode has no sync pairs — entering it clears them so the watcher cannot fight
// the Cloud Files provider — and FileStatus keys off pairs, so without this every
// file in a virtual-files folder is reported as "none" and never gets a status
// icon.
func (a *App) refreshOverlayRoots() {
	byAcct := map[string][]string{}
	for dir, m := range a.mounts() {
		byAcct[m.accountID] = append(byAcct[m.accountID], dir)
	}
	a.eachEngine(func(e *agent.Engine) { e.SetOverlayRoots(byAcct[e.Account.ID]) })
}

// accountConfigured reports whether id is still in the accounts file. One that
// can't be read counts as yes: a passing read error must not stop an account.
func accountConfigured(d config.Dirs, id string) bool {
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return true
	}
	_, ok := st.Find(id)
	return ok
}

// stopSecondary stops one background account engine and its on-demand mounts.
func (a *App) stopSecondary(id string) {
	if se := a.secondary(id); se != nil {
		a.unmountAccount(id)
		se.cancel()
		a.dropSecondary(id)
	}
}

// stopSecondaries stops all background account engines.
func (a *App) stopSecondaries() {
	for id := range a.secs() {
		a.stopSecondary(id)
	}
}

// forwardEvents runs fn whenever sub fires, until ctx is cancelled. Works for
// any channel element type (the recorder uses a typed channel).
func forwardEvents[T any](ctx context.Context, sub <-chan T, fn func()) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub:
				fn()
			}
		}
	}()
}

func (a *App) emit(event string) {
	if a.app != nil {
		a.app.Event.Emit(event, nil)
	}
}

func (a *App) setStatus(s string) {
	a.status.set(s, time.Now())
	if a.app != nil {
		a.app.Event.Emit("status", s)
	}
	a.nudgeNow()
}

// --- Methods bound to the frontend ---

// Version returns the application build version.
func (a *App) Version() string { return version }

// BrandDTO carries the white-labellable identity values the frontend shows.
type BrandDTO struct {
	Name      string `json:"name"`
	Company   string `json:"company"`
	Website   string `json:"website"`
	Support   string `json:"support"`
	Help      string `json:"help"` // help home, "" when the brand has none
	AccentHex string `json:"accentHex"`
}

// Brand returns this build's brand identity for the UI.
func (a *App) Brand() BrandDTO {
	return BrandDTO{
		Name: brand.Current.Name, Company: brand.Current.Company,
		Website: brand.Current.Website, Support: brand.Current.SupportEmail,
		Help:      brand.Current.HelpPage(""),
		AccentHex: brand.Current.AccentHex,
	}
}

// refreshLicence re-reads and re-validates the installed business licence into
// a.lic. Called at startup and after activation/removal.
func (a *App) refreshLicence() {
	tok := ""
	if d, err := config.Resolve(); err == nil {
		tok = license.Load(d.LicenceFile())
	}
	info := license.Evaluate(tok, time.Now())
	pol := policy.Policy{AllowSignOut: true}
	if info.Allows(license.TierBusiness) {
		pol = policy.Load() // admin policy is a business-tier capability
	}
	pol = withBrandServer(pol, brand.Current)
	a.licMu.Lock()
	a.lic = info
	a.pol = pol
	a.licMu.Unlock()
}

// withBrandServer adds a partner build's baked-in server preset and lock to
// the policy (Deck d1010). It needs no licence: the partner paid for the build.
// An admin policy's own server address wins over the brand's; a lock from
// either side holds.
func withBrandServer(p policy.Policy, b brand.Brand) policy.Policy {
	if p.ServerURL == "" {
		p.ServerURL = b.ServerURL
	}
	if b.LockServer && p.ServerURL != "" {
		p.LockServer = true
	}
	return p
}

// policyNow returns the effective admin policy (empty/permissive unless a
// business licence is active), plus a partner build's server lock.
func (a *App) policyNow() policy.Policy {
	a.licMu.Lock()
	defer a.licMu.Unlock()
	return a.pol
}

// PolicyDTO tells the UI which settings are admin-managed so it can lock them.
type PolicyDTO struct {
	Managed       bool   `json:"managed"`
	LockServer    bool   `json:"lockServer"`
	ServerURL     string `json:"serverUrl"`
	AllowSignOut  bool   `json:"allowSignOut"`
	LockBandwidth bool   `json:"lockBandwidth"`
	LockSyncMode  bool   `json:"lockSyncMode"`
}

// PolicyInfo reports the active admin policy for the Settings UI.
func (a *App) PolicyInfo() PolicyDTO {
	p := a.policyNow()
	return PolicyDTO{
		Managed: p.Managed, LockServer: p.LockServer, ServerURL: p.ServerURL,
		AllowSignOut: p.AllowSignOut, LockBandwidth: p.LockBandwidth,
		LockSyncMode: p.SyncMode != "",
	}
}

// licence returns the current validated licence state.
func (a *App) licence() license.Info {
	a.licMu.Lock()
	defer a.licMu.Unlock()
	return a.lic
}

// licensed reports whether the given tier's features are unlocked. Business
// features call this; personal (free) features never need to.
func (a *App) licensed(t license.Tier) bool { return a.licence().Allows(t) }

// LicenceInfo reports the current licence state for the Settings UI.
func (a *App) LicenceInfo() license.Info { return a.licence() }

// ActivateLicence validates a pasted licence token and, if valid, installs it.
// Returns "" on success or a human-readable reason it was rejected.
func (a *App) ActivateLicence(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return "paste a licence key first"
	}
	if _, err := license.Verify(token); err != nil {
		return err.Error()
	}
	if license.Evaluate(token, time.Now()).Expired {
		return "that licence has expired"
	}
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	if err := license.Save(d.LicenceFile(), token); err != nil {
		return err.Error()
	}
	a.refreshLicence()
	a.emit("licence")
	return ""
}

// RemoveLicence deletes the installed business licence (back to free personal).
func (a *App) RemoveLicence() string {
	if d, err := config.Resolve(); err == nil {
		if err := license.Remove(d.LicenceFile()); err != nil {
			return err.Error()
		}
	}
	a.refreshLicence()
	a.emit("licence")
	return ""
}

// UpdateDTO reports the result of an update check for the Settings UI.
type UpdateDTO struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	// Ahead means the running build is NEWER than the newest release on this
	// channel — what a beta build looks like after opting back out. Without it
	// the UI would claim "you're up to date (v0.1.0.167)" while running .168.
	Ahead bool   `json:"ahead"`
	URL   string `json:"url"`
	Notes string `json:"notes"` // release notes ("what's in this update")
	Err   string `json:"err"`
}

// betaUpdates reports whether this installation takes pre-release builds.
// Read per check, so toggling it takes effect without a restart.
func betaUpdates() bool {
	d, err := config.Resolve()
	if err != nil {
		return false
	}
	s, err := d.LoadSettings()
	if err != nil {
		return false
	}
	return s.BetaUpdates
}

// BetaUpdates reports whether the pre-release (beta) update channel is on.
func (a *App) BetaUpdates() bool { return betaUpdates() }

// SetBetaUpdates opts this installation in or out of pre-release builds. The
// next update check — manual or the daily one — uses the new channel. Opting
// out never moves an already-installed beta backwards: MSIX won't install an
// older version, so the build stands until a release overtakes it.
func (a *App) SetBetaUpdates(on bool) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.BetaUpdates = on
		})
	}
}

// CheckForUpdate queries the GitHub releases for a newer build.
func (a *App) CheckForUpdate() UpdateDTO {
	rel, avail, err := update.Check(a.ctx, version, betaUpdates())
	dto := UpdateDTO{Current: version, Latest: rel.Tag, Available: avail, URL: rel.URL, Notes: strings.TrimSpace(rel.Body)}
	dto.Ahead = !avail && rel.Tag != "" && update.Newer(version, rel.Tag)
	if err != nil {
		dto.Err = err.Error()
	}
	return dto
}

// updateCheckLoop periodically checks for a newer release and toasts when one is
// found. OtherSync is a long-running tray app, so the App Installer feed's OnLaunch
// check rarely fires for it; this keeps users aware. It only notifies — the user
// applies it from Settings ("Update now") — and only runs on packaged installs.
// It notifies once per version per session to avoid nagging.
func (a *App) updateCheckLoop(ctx context.Context) {
	if !canApplyUpdate() {
		return // loose dev build: nothing to self-update
	}
	timer := time.NewTimer(2 * time.Minute) // first check shortly after startup
	defer timer.Stop()
	var lastNotified string
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if rel, avail, err := update.Check(ctx, version, betaUpdates()); err == nil && avail && rel.Tag != lastNotified {
			lastNotified = rel.Tag
			notify.RaiseActionable(brand.Current.Name+" update available",
				rel.Tag+" is ready to install.", "action=settings",
				[]notify.ToastButton{{Label: "Update now", Args: "action=update"}})
		}
		timer.Reset(24 * time.Hour)
	}
}

// checkForUpdateToast runs an update check and reports the result in a toast,
// with "Update now" when there is one. It is the signed-out tray menu's check,
// where there is no Settings window to show the answer in.
func (a *App) checkForUpdateToast() {
	u := a.CheckForUpdate()
	title := brand.Current.Name + " update"
	switch {
	case u.Err != "":
		notify.Toast(title, "Couldn't check for updates: "+u.Err, "")
	case u.Available:
		notify.RaiseActionable(brand.Current.Name+" update available",
			u.Latest+" is ready to install.", "action=settings",
			[]notify.ToastButton{{Label: "Update now", Args: "action=update"}})
	case u.Ahead:
		notify.Toast(title, "You're on a newer build than the current release ("+u.Latest+").", "")
	default:
		notify.Toast(title, "You're up to date ("+version+").", "")
	}
}

// CanApplyUpdate reports whether OtherSync can update itself in place (a packaged
// install on Windows). The frontend offers "Update now" only when true; loose
// dev builds fall back to opening the release page.
func (a *App) CanApplyUpdate() bool { return canApplyUpdate() }

// ApplyUpdate installs the latest release and relaunches. OtherSync closes partway
// through (the package can't update while running). Returns "" once the update
// helper has started, or an error message.
//
// It installs the release's own versioned .msix asset URL (from the GitHub API)
// rather than going through the latest/download App Installer feed: both
// GitHub's CDN alias and Windows' cached copy of the .appinstaller can lag a
// release, making Add-AppxPackage conclude "already up to date" and "succeed"
// without changing the installed version. A per-version asset URL can't be
// stale.
func (a *App) ApplyUpdate() string {
	if !canApplyUpdate() {
		return "in-app update is only available in the installed app"
	}
	rel, avail, err := update.Check(a.ctx, version, betaUpdates())
	if err != nil {
		return "couldn't fetch the latest release: " + err.Error()
	}
	if !avail {
		return "no newer version is available"
	}
	msix := rel.Asset(".msix")
	if msix.DownloadURL == "" {
		return "latest release (" + rel.Tag + ") has no .msix asset"
	}
	if err := applyUpdate(msix.DownloadURL); err != nil {
		return err.Error()
	}
	// Quit ourselves rather than leaving it to the installer. Nothing outside the
	// process can stop a tray app: WM_CLOSE — all an external helper can send —
	// closes a window, not the app, so the helper's graceful phase always ran out
	// its deadline and force-killed us (10.7s wasted installing 0.1.0.139), which
	// also skipped unmountAllOnDemand. Quitting here unwinds app.Run() normally so
	// the on-demand mounts disconnect cleanly, and the helper then finds nothing
	// left to close. The brief delay lets this return first, so the UI can show
	// "Updating…" before the window goes.
	go func() {
		time.Sleep(1500 * time.Millisecond)
		a.quit("installing update")
	}()
	return ""
}

// ThemeColor returns the user's Nextcloud primary theme colour (hex) to accent
// the UI, or "" to use the default.
func (a *App) ThemeColor() string {
	if a.eng == nil {
		return ""
	}
	return a.eng.ThemeColor()
}

// OnDemandSupported reports whether on-demand files can be configured here.
func (a *App) OnDemandSupported() bool { return cfapi.Supported() }

// GetSyncMode returns the shown account's mode, "live" or "ondemand" (with no
// account running, the default one's). Each account has its own: ListAccounts
// carries every account's, and modeOf is what decides how one is synced.
func (a *App) GetSyncMode() string {
	id := a.shownID()
	if id == "" {
		if def, ok := defaultAccount(); ok {
			id = def.ID
		}
	}
	mode, err := a.modeOf(id)
	if err != nil {
		slog.Warn("could not read the account's file availability", "err", err)
		return config.ModeLive
	}
	return mode
}

// SetSyncMode switches one account between "live" and "ondemand" and carries
// the commands around that (scan, adopt, revert, start fresh, cancel; see
// modeCommand). On-demand puts the account's live sync pairs away (the Cloud
// Files provider owns the files; an overlapping pair would fight the
// placeholder watcher) and mounts its folder; switching back unmounts it. Local
// files are left in place, and no other account is touched.
//
// "acct:<id>\n<command>" names the account; without it the command is for the
// shown one.
func (a *App) SetSyncMode(mode string) string {
	// These carry their argument after a colon, so they can't sit in the switch
	// below, which goes by the whole value.
	//
	// Matched before anything asks the file-availability policy, because
	// resuming a paused folder is not a file-availability mode and that policy
	// has no business gating it: an admin who pins the fleet to "live" must not
	// make a frozen folder impossible to resume.
	switch {
	case strings.HasPrefix(mode, "guard-resume:"):
		return a.resumeFrozen(parseGuardResume(strings.TrimPrefix(mode, "guard-resume:")))
	case strings.HasPrefix(mode, cloneFirstPrefix):
		// The order a running first sync downloads in: not a file-availability
		// mode either, so the policy below has no say over it.
		return a.setCloneFirst(strings.TrimPrefix(mode, cloneFirstPrefix))
	}
	acct, mode := parseAcctCommand(mode)
	// Sub-commands ride on this method's string argument rather than being App
	// methods of their own (no new bindings); none is ever stored as a mode.
	switch mode {
	case "badges-enable":
		// One UAC consent registers the Explorer corner badges — the piece an
		// MSIX cannot self-register (see badges.go). Offered in live mode when
		// the current badge generation is missing; the Store channel has no
		// other way to get badges at all.
		return a.enableBadges()
	case "lockout-enable", "lockout-disable":
		if d, err := config.Resolve(); err == nil {
			if set, e := d.LoadSettings(); e == nil {
				set.FileLockout = mode == "lockout-enable"
				_ = d.SaveSettings(set)
			}
		}
		return ""
	case "lock-enable", "lock-disable":
		if d, err := config.Resolve(); err == nil {
			_ = d.UpdateSettings(func(set *config.Settings) {
				set.FileLocking = mode == "lock-enable"
			})
		}
		// Turning it OFF must drop what we already hold, or those locks would sit
		// on the server with nothing left to release them.
		if mode == "lock-disable" {
			return a.releaseAllLocks()
		}
		return ""
	case "lock-release-all":
		// The escape hatch for locks OtherSync holds. It rides here rather than
		// becoming an App method for the same bindings reason as the adopt
		// sub-modes, and this method returns a string so a failure can reach the
		// user instead of vanishing.
		return a.releaseAllLocks()
	}
	return a.modeCommand(acct, mode)
}

// offerExplorerRestart raises a clickable toast to restart File Explorer so it
// picks up a sync-root registration change (Status column / sync icons).
func (a *App) offerExplorerRestart() {
	if !a.NotificationsEnabled() {
		return
	}
	notify.Toast(brand.Current.Name,
		"Restart File Explorer to update the sync icons in your folders — click here to restart it now.",
		"action=explorer-restart")
}

// hasConfiguredAccount reports whether at least one account is set up — the
// discriminator between "genuinely not signed in" and "signed in but the
// server is unreachable right now".
func (a *App) hasConfiguredAccount() bool {
	d, err := config.Resolve()
	if err != nil {
		return false
	}
	st, err := account.LoadStore(d.AccountsFile())
	return err == nil && len(st.Accounts) > 0
}

// scheduleStartRetry keeps trying to bring the engine up after a start failed
// with an account configured — a server that is down at app launch must not
// strand the app engine-less until a manual relaunch. One loop at a time; it
// ends when an engine exists or the app shuts down.
func (a *App) scheduleStartRetry(ctx context.Context) {
	if !a.startRetrying.CompareAndSwap(false, true) {
		return // a retry loop is already running
	}
	go func() {
		defer a.startRetrying.Store(false)
		delay := 15 * time.Second
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			up := func() bool {
				a.engineMu.Lock()
				defer a.engineMu.Unlock()
				if a.eng != nil {
					return true // something else (a sign-in, a mode switch) brought it up
				}
				slog.Info("retrying engine start", "after", delay)
				a.start(ctx)
				return a.eng != nil
			}()
			if up {
				a.emit("activity")
				return
			}
			if delay < time.Minute {
				delay *= 2
			}
		}
	}()
}

// clearLivePairs removes every configured live sync pair of an account (config +
// its watcher) without deleting local files. Used when entering on-demand mode.
func (a *App) clearLivePairs(eng *agent.Engine) {
	pairs, _ := eng.Pairs()
	// Remember what we're clearing so switching back to live restores the
	// user's folder setup instead of silently forgetting it (bit Adam twice).
	// If it can't be remembered it stays where it is: the pair gate keeps it
	// from syncing for as long as the account uses virtual files.
	if len(pairs) > 0 {
		if err := eng.ParkPairs(pairs); err != nil {
			slog.Warn("could not remember the live folder setup; leaving it in place", "account", eng.Account.LoginName, "err", err)
			return
		}
	}
	for _, p := range pairs {
		if err := eng.RemoveSyncFolder(p.RemoteRoot, false); err != nil {
			slog.Warn("clear live pair", "remote", p.RemoteRoot, "err", err)
			continue
		}
		// The pair's status root must go before the on-demand mount claims the
		// tree — Windows refuses nested sync roots, and the registration
		// survives restarts, so this cannot rely on it having been made by this
		// process.
		a.dropStatusRoot(eng, p.LocalDir)
		slog.Info("cleared live sync pair for on-demand mode", "account", eng.Account.LoginName, "remote", p.RemoteRoot, "local", p.LocalDir)
	}
	a.rebuildTrayMenu()
}

// resumeFrozen clears a folder's damage-guard freeze after the user has
// reviewed it. Returns "" or a message for the user. Rides SetSyncMode's
// string argument (as "guard-resume:<acct>\n<localDir>", or the older
// "guard-resume:<localDir>" for the shown account) so nothing new is bound.
// acct "" means the shown account.
func (a *App) resumeFrozen(acct, localDir string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	if err := eng.ClearFreeze(localDir); err != nil {
		return err.Error()
	}
	// Run the pass the user just approved. The pause itself counted as a failed
	// pass, so a plain trigger would be dropped by the backoff that started.
	eng.TriggerUserSync()
	return ""
}

// parseGuardResume splits the argument of a "guard-resume:" sentinel into the
// account and the folder. Without a newline it is the older form, a folder of
// the shown account (a Windows path can't hold a newline).
func parseGuardResume(arg string) (acct, localDir string) {
	if i := strings.IndexByte(arg, '\n'); i >= 0 {
		return arg[:i], arg[i+1:]
	}
	return "", arg
}

// --- On-demand (virtual files): one account-level mount ---
//
// On-demand is a mode of the whole account (modeOf(id) == "ondemand"): the
// account's local folder (BaseDir) is mounted as one whole-account cloud sync
// root. It's set at account setup and reconnected automatically every launch —
// there is no per-folder mount tool.

// mountAccountOnDemand mounts the account folder (BaseDir) as the whole-account
// virtual-files sync root. Idempotent-ish: call after clearing live pairs.
func (a *App) mountAccountOnDemand() {
	if a.eng == nil || !cfapi.Supported() {
		return
	}
	id := a.eng.Account.ID
	a.refuseMount(id, "")
	dir := onDemandRootOrder(wholeAccountPair(a.eng), a.eng.OnDemandRoot(), a.eng.StoredBaseDir())
	if dir != "" && a.mount(dir) != nil {
		return
	}
	if dir == "" {
		if !mayMountUnchosen(accountCount(), a.setupPending(a.eng.Account.ID)) {
			// A new account, beside others or just signed in: nothing is
			// mounted until its setup has chosen a folder. Beside others, a
			// guess mounted here was left registered when setup chose another
			// folder, and setup offered to "keep" files that were only this
			// mount's placeholders. For the first account, choosing another
			// folder did unregister the guess on the VM, but a reporter was
			// still left with one beside their chosen folder (GitHub #11), so
			// no guess is mounted there either.
			slog.Info("account has no folder yet; waiting for its setup before mounting", "account", a.eng.Account.LoginName)
			return
		}
		// The only account, with no folder recorded (an older install): a
		// fresh folder, or its own existing root, as before.
		home, _ := os.UserHomeDir()
		dir = suggestAccountFolder(home, a.eng.Account.LoginName, nil,
			unchosenUsable(cfapi.ShellSyncRootRegistered, true))
		if dir == "" {
			a.refuseMount(id, "There is no free, empty folder to use for this account. Choose a folder for it in Settings.")
			a.warnNoFolder(a.eng)
			return
		}
	} else if !a.rootReady(a.eng, dir) {
		return // renamed or moved away: wait for it rather than re-create it
	}
	// Never mount a folder another account is syncing: both would then own
	// one folder and see each other's files as their own (GitHub #11).
	if msg := a.syncClashFor(a.eng.Account.ID, dir); msg != "" {
		a.refuseShared(id, msg)
		a.warnFolderClash(a.eng.Account, dir, msg)
		return
	}
	// Record the folder, so the account mounts the same one every time rather
	// than whatever default is free on the next start.
	if a.eng.StoredBaseDir() == "" {
		_ = a.eng.SetBaseDir(dir)
	}
	slog.Info("mounting account folder as virtual files", "dir", dir)
	if err := a.mountOnDemand(dir, ""); err != nil {
		slog.Warn("on-demand account mount failed", "dir", dir, "err", err)
	}
}

// vfsStoresFor opens (or reuses) an account's persistent on-demand stores: the
// remote-path -> ETag conflict baselines, the remote-path -> oc:fileid map for
// down-sync rename detection, and the set of share/mount roots that tells an
// unshare from a deletion. Per ACCOUNT — remote paths from two servers must
// never mix.
func (a *App) vfsStoresFor(accountID string) (etags, fileids, mountroots *etagStore) {
	ep, fp, mp := "vfs-etags.json", "vfs-fileids.json", "vfs-mountroots.json"
	if d, derr := config.Resolve(); derr == nil {
		d = d.WithAccount(accountID)
		d.MigratePairs()
		ep, fp, mp = d.VFSETagsFile(), d.VFSFileIDsFile(), d.VFSMountRootsFile()
	}
	return newEtagStore(ep), newEtagStore(fp), newEtagStore(mp)
}

// mountOnDemand connects localDir as a cloud sync root for the PRIMARY account.
func (a *App) mountOnDemand(localDir, remoteRoot string) error {
	if a.eng == nil {
		return fmt.Errorf("not signed in")
	}
	if a.etags == nil || a.fileids == nil || a.mountroots == nil {
		a.etags, a.fileids, a.mountroots = a.vfsStoresFor(a.eng.Account.ID)
	}
	return a.mountOnDemandWith(a.eng, a.etags, a.fileids, a.mountroots, localDir, remoteRoot)
}

// hydrateReadCloser wraps a hydration reader (the hydrate stream closure in
// mountOnDemandWith, below) so a failure that only shows up partway through
// the transfer still reaches the activity feed and toast. That closure's own
// report call fires at open — once OpenRange has returned response headers —
// so a connection dropped mid-body would otherwise leave a clean "download"
// activity entry for a hydration that never actually finished. Read reports
// the first non-EOF error it sees, once; a context-cancellation error (the
// request withdrawn by CANCEL_FETCH_DATA or a shutdown cancel, not a failure)
// is never reported. Close is forwarded via the embedded io.ReadCloser.
//
// A CLEAN end that arrives early is reported too. The body can legitimately
// finish before length bytes — the file shrank on the server after the
// placeholder was created, or a proxy clamped the range — and cfapi then fails
// the request, so the app gets "The cloud operation was unsuccessful" while
// the feed would otherwise show a successful download. length is 0 for a
// caller that does not know how much to expect, which disables the check.
type hydrateReadCloser struct {
	io.ReadCloser
	remotePath string
	length     int64 // bytes the request asked for; 0 = unknown
	got        int64
	report     func(kind, remotePath string, err error)
	reported   bool
	job        *hjob  // this request's place in "Right now" (nil = not listed)
	changed    func() // told as bytes arrive and when the job ends (nil = nobody)
}

func (r *hydrateReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.got += int64(n)
	r.job.add(int64(n))
	if n > 0 && r.changed != nil {
		r.changed() // bytes moving: the "now" emitter throttles this to 2 Hz
	}
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		// Still going, or withdrawn — neither is a failure.
	case errors.Is(err, io.EOF):
		if r.length > 0 && r.got < r.length && !r.reported {
			r.reported = true
			r.report("download", r.remotePath, fmt.Errorf("short download: got %d of %d bytes", r.got, r.length))
		}
	default:
		if !r.reported {
			r.reported = true
			r.report("download", r.remotePath, err)
		}
	}
	return n, err
}

// Close ends the request's job in "Right now", then closes the stream.
func (r *hydrateReadCloser) Close() error {
	r.job.end()
	if r.changed != nil {
		r.changed()
	}
	return r.ReadCloser.Close()
}

var errNotVirtual = errors.New("the account doesn't use virtual files")

// mountOnDemandWith connects localDir as a cloud sync root mirroring remoteRoot
// on the given account's engine, and starts the write-back watcher. Each
// account's mounts use that account's own etag/fileid stores.
func (a *App) mountOnDemandWith(eng *agent.Engine, etags, fileids, mountroots *etagStore, localDir, remoteRoot string) error {
	if !cfapi.Supported() {
		return fmt.Errorf("on-demand files aren't supported on this system")
	}
	// The one way in for every mount, so the last word on it: an account whose
	// files are live, or whose mode can't be read, never gets one.
	if mode, err := a.modeOf(eng.Account.ID); err != nil || mode != config.ModeOnDemand {
		return fmt.Errorf("not mounting virtual files for an account in %q mode: %w", mode, errors.Join(errNotVirtual, err))
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return err
	}
	root := strings.Trim(remoteRoot, "/")
	// report records a VFS operation in the activity feed (which auto-refreshes
	// the flyout via the recorder subscription) and toasts on error.
	dedupe := newDownloadDedupe(30 * time.Second)
	report := func(kind, remotePath string, err error) {
		// The watcher reports local names; hydration (below) reports the
		// placeholder identity, which is the RAW server name. One decode here
		// keeps the feed, the toasts and the recorder's error keys on the
		// local name for both, so an error recorded by one can be cleared by
		// the other (Deck #554).
		shown := vfsDisplayPath(eng.Escaper(), remotePath)
		// The same file's failed download arrives twice when it was pinned:
		// once from the stream, once from the watcher (Deck #686).
		if !dedupe.admit(kind, localDir, shown, err) {
			return
		}
		ev := activity.Event{Local: localDir, Path: shown, Kind: kind}
		if err != nil {
			ev.Err = err.Error()
		}
		eng.Recorder().Add(ev)
		if err != nil || kind == "delete-kept" {
			a.vfsErrorToast(kind, shown, err)
		}
	}
	// hydrate streams a placeholder's bytes: one reader for the whole of one
	// FETCH_DATA request rather than a separate HTTP GET per piece the filter
	// asks for (Task 1/2). ctx is that request's own context, cancelled by the
	// filter on CANCEL_FETCH_DATA or by cfapi's stall watchdog; app shutdown is
	// covered one layer down, not by this closure — app.Run() returning calls
	// disconnectAllOnDemand (below), which calls cfapi.Disconnect, which calls
	// the provider's cancelFetches and so cancels every in-flight request
	// context the same way a live cancel does.
	hydrate := func(ctx context.Context, identity []byte, offset, length int64) (io.ReadCloser, error) {
		rc, err := eng.OpenRange(ctx, string(identity), offset, length)
		// One activity entry per file-open, as today — but never for a
		// withdrawn request. OpenRange can outlast the filter's 60s cancel (a
		// silently dropping network gives each attempt up to 30s to dial), and
		// the cancel then surfaces here as context.Canceled: an error entry
		// plus a toast, repeated per re-request, for something that is not a
		// failure. The wrapper below has always skipped cancellation; this
		// agrees with it.
		if offset == 0 && !errors.Is(err, context.Canceled) {
			report("download", string(identity), err)
		}
		if err != nil {
			return nil, err
		}
		// The report above only covers the open; wrap so a body failure — or a
		// clean end short of length — reports too (see hydrateReadCloser's doc
		// comment, above mountOnDemandWith).
		// Listed in "Right now" until the filter closes the stream; ranges of
		// one file merge into one job, sized by the furthest range.
		reach := int64(0)
		if length > 0 {
			reach = offset + length
		}
		job := a.hjobs.begin(eng.Account.ID, string(identity), reach)
		a.nudgeNow()
		return &hydrateReadCloser{ReadCloser: rc, remotePath: string(identity), length: length, report: report,
			job: job, changed: a.nudgeNow}, nil
	}
	// listRemote returns a directory's children as placeholders (rel is
	// sync-root-relative, "" = root). Each entry's identity is its remote path so
	// hydrate can fetch it later. Used both for on-demand population and for
	// down-sync reconciliation, which needs the error to distinguish a failed
	// listing from an empty directory.
	listRemote := func(rel string) ([]cfapi.PlaceholderInfo, error) {
		remote := strings.Trim(root+"/"+rel, "/")
		entries, err := eng.Browse(a.ctx, remote)
		if err != nil {
			return nil, err
		}
		// Share/mount ROOTS (Deck #557): an entry on a share or mount whose
		// parent — this directory, per its own row — is not. Recorded so a later
		// listing that no longer has the entry reads as an unshare rather than
		// a deletion; cleared for anything listed that is not one, so a folder
		// re-created under a former share's name never inherits the mark.
		selfOnMount, selfKnown := false, false
		for _, e := range entries {
			if strings.Trim(e.Path, "/") == remote {
				selfOnMount, selfKnown = e.OnMount(), true
				break
			}
		}
		roots := map[string]string{}
		// Non-nil from the start: an empty-but-successful listing must be
		// distinguishable from a failed one, because cfapi only marks a directory
		// permanently populated for the former. Returning nil here would make a
		// genuinely empty folder unretryable if it later gained files.
		items := []cfapi.PlaceholderInfo{}
		for _, e := range entries {
			p := strings.Trim(e.Path, "/")
			if p == remote || p == "" {
				continue // the directory itself
			}
			isRoot := e.OnMount() && selfKnown && !selfOnMount
			if isRoot {
				roots[p] = "1"
			} else {
				mountroots.del(p)
			}
			name := p
			if i := strings.LastIndex(p, "/"); i >= 0 {
				name = p[i+1:]
			}
			if e.IsDir && e.IsEncrypted {
				// End-to-end encrypted folder: its contents are opaque ciphertext
				// without the E2EE keys, so don't surface it as placeholders.
				slog.Info("on-demand: skipping end-to-end encrypted folder", "path", p)
				continue
			}
			items = append(items, cfapi.PlaceholderInfo{
				Name: name, Size: e.Size, IsDir: e.IsDir, ModTime: e.LastModified,
				Identity: []byte(p), ETag: e.ETag, UploadTime: e.UploadTime, FileID: e.FileID, MountRoot: isRoot,
			})
		}
		mountroots.setMany(roots)
		// On-demand mode has no sync pairs, so applyPlan — where the live path
		// notices other people's locks — never runs. This listing is the only
		// place lock state passes through, so feed it in here.
		eng.NoteRemoteLocks(localDir, root, remote, entries)
		return items, nil
	}
	// A failed listing returns NIL, which cfapi reads as "do not mark this
	// directory populated" so the shell asks again. Returning an empty slice
	// instead would strand the folder empty forever.
	// It also records the conflict baseline (server ETag) for each placeholder.
	list := func(rel string) []cfapi.PlaceholderInfo {
		// A folder under a name Windows cannot hold (a leftover from an older
		// version, Deck #984) is never filled in: answer empty without asking
		// the server, so opening or clearing it can't pull anything into it.
		if winname.PathCannotHold(rel) {
			return []cfapi.PlaceholderInfo{}
		}
		items, err := listRemote(rel)
		if err != nil {
			slog.Warn("on-demand list failed", "rel", rel, "err", err)
			return nil
		}
		// A trailing space or dot: every Win32 path through such a name
		// reaches the trimmed one instead, which can be another item (Deck
		// #984), so the shell is never handed one. Reconcile gets the full
		// listing and drops them itself, which is where the user is told.
		//
		// Nor a disguised file that is already here under its own name: Windows
		// asks for the root again after every connect, and answering with
		// ".htaccess.nimboesc" put a second entry next to ".htaccess".
		here := filepath.Join(localDir, filepath.FromSlash(rel))
		decode := func(name string) string { d, _ := eng.Escaper().Decode(name); return d }
		shown := items[:0]
		for _, it := range items {
			if winname.CannotHold(it.Name) || (!it.IsDir && vfs.PlainTwin(here, it.Name, decode) != "") {
				continue
			}
			shown = append(shown, it)
		}
		items = shown
		base := make(map[string]string, len(items))
		fids := make(map[string]string, len(items))
		keys := make(map[string]string, len(items))
		for _, it := range items {
			// Folders' fileids too, so a server rename of one is recognised
			// later rather than read as a delete (Deck #986).
			if it.FileID != "" {
				fids[string(it.Identity)] = it.FileID
			}
			if !it.IsDir {
				base[string(it.Identity)] = it.ETag
				keys[string(it.Identity)] = transport.ContentKey(it.Size, it.ModTime, it.UploadTime)
			}
		}
		etags.setMany(base)
		etags.setContentKeys(keys)
		fileids.setMany(fids)
		return items
	}
	exe, _ := os.Executable()
	// Breadcrumb pair around Mount: it registers the sync root (filter + shell
	// COM) and connects the provider — the exact window a live-install mode
	// switch once hung in, silently. Run verbose for per-step cfapi detail.
	slog.Info("registering cloud sync root", "dir", localDir)
	// The display name is the sidebar entry's label, one per account (#726).
	// The stream goes in WITH the mount, not after it: Mount seeds the root
	// from list (a network round trip) once the provider is connected, and a
	// placeholder opened in that window used to be served by a byte-slice
	// fallback on the app's context instead, with no stall watchdog and no
	// way to cancel it (Deck #701).
	connKey, err := cfapi.MountStream(localDir, sidebarLabelFor(eng.Account), exe, hydrate, list)
	if err != nil {
		var other *cfapi.OtherAppError
		if errors.As(err, &other) {
			a.refuseMount(eng.Account.ID, otherAppMessage(other.Name)) // shown on its page
		}
		return err
	}
	slog.Info("cloud sync root connected", "dir", localDir)
	// Write-back + down-sync: watch the mount for user changes (upload/mkdir/
	// delete/move) and pull changes made elsewhere (List). When notify_push is
	// available the reconcile is driven by push (Poke), so the poll is a long
	// safety net; otherwise it's the primary trigger.
	// Same cadence policy as the engine's pollIntervalFor (#599): with push the
	// poll is only a missed-event safety net.
	poll := 30 * time.Second
	if eng.PushAvailable() {
		poll = 5 * time.Minute
	}
	up := a.uploadWithConflictFor(eng, etags)
	// checkList is the delete guard's listing (vfs.Ops.CheckList): every child,
	// end-to-end encrypted folders included, no side effects (listRemote
	// records share roots and can raise lock toasts), and a time limit so a
	// stalled response cannot hold one of the guard's few slots for ever.
	checkList := func(rel string) ([]cfapi.PlaceholderInfo, error) {
		ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
		defer cancel()
		remote := strings.Trim(root+"/"+rel, "/")
		entries, err := eng.Browse(ctx, remote)
		if err != nil {
			return nil, err
		}
		items := []cfapi.PlaceholderInfo{}
		for _, e := range entries {
			p := strings.Trim(e.Path, "/")
			if p == remote || p == "" {
				continue // the directory itself
			}
			name := p
			if i := strings.LastIndex(p, "/"); i >= 0 {
				name = p[i+1:]
			}
			items = append(items, cfapi.PlaceholderInfo{
				Name: name, IsDir: e.IsDir, Identity: []byte(p), ETag: e.ETag,
				Encrypted: e.IsDir && e.IsEncrypted,
			})
		}
		return items, nil
	}
	forgetUnder := func(remote string) {
		etags.delUnder(remote)
		fileids.delUnder(remote)
		mountroots.delUnder(remote)
	}
	startWatcher := func() *vfs.Watcher {
		w, werr := vfs.New(a.ctx, localDir, root, poll, vfs.Ops{
			Upload:    up,
			Mkdir:     eng.MkdirRemote,
			Delete:    eng.DeleteRemote,
			Move:      eng.MoveRemote,
			List:      listRemote,
			CheckList: checkList,
			// Lost-MOVE detection: after a rename's MOVE "fails", the watcher
			// asks whether the destination exists — the server may have applied
			// the move and only the response was lost.
			Stat: func(remote string) (bool, error) {
				sctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
				defer cancel()
				_, ok, err := eng.StatRemote(sctx, remote)
				return ok, err
			},
			Report: report,
			// Server items Windows cannot hold go to "Can't sync" (Deck #984).
			Unholdable: func(parent string, items []cfapi.PlaceholderInfo) {
				conv := make([]engine.Unholdable, 0, len(items))
				for _, it := range items {
					conv = append(conv, engine.Unholdable{Remote: string(it.Identity), IsDir: it.IsDir})
				}
				eng.SetUnholdable(localDir, root, parent, conv)
			},
			RecordBaseline: func(remote, etag string) { etags.set(remote, etag) },
			Baseline:       func(remote string) (string, bool) { e := etags.get(remote); return e, e != "" },
			ForgetBaseline: func(remote string) { etags.del(remote) },
			RecordContent:  func(m map[string]string) { etags.setContentKeys(m) },
			Content:        func(remote string) string { return etags.contentKey(remote) },
			// Word's "~$" / LibreOffice's ".~lock." appearing and vanishing is
			// how a document being opened and closed shows itself; the engine
			// turns it into a lock on the server (Deck #721).
			EditorLockFiles: func(paths []string) { eng.NoteEditorLockFiles(a.ctx, localDir, root, paths) },
			// The lockout's deny-write handle would make the watcher's own
			// dehydrate of that file fail.
			BeforeReplace: eng.ReleaseLockoutHandle,
			// Batch forms: each store write rewrites the whole JSON file, so a
			// moved directory's carry and a directory's pull each have to be
			// ONE write rather than one per item.
			MoveBaselines:   func(pairs [][2]string) { etags.moveMany(pairs) },
			RecordBaselines: func(m map[string]string) { etags.setMany(m) },
			RecordFileID:    func(remote, fid string) { fileids.set(remote, fid) },
			FileID:          func(remote string) (string, bool) { f := fileids.get(remote); return f, f != "" },
			DropFileID:      func(remote string) { fileids.del(remote) },
			RecordFileIDs:   func(m map[string]string) { fileids.setMany(m) },
			MoveFileIDs:     func(pairs [][2]string) { fileids.moveMany(pairs) },
			MountRoot:       func(remote string) bool { return mountroots.get(remote) != "" },
			// A vanished share's salvaged copy (Deck #557): park it beside the
			// sync folder and tell the user. The watcher then calls Forget; the
			// one case it cannot is a copy that was moved out but could not be
			// recorded (an error to the watcher, yet the copy has left the
			// mount), so the stores are dropped here for that case too.
			Detached: func(localPath, remote string) error {
				rel, rerr := filepath.Rel(localDir, localPath)
				if rerr != nil {
					return rerr
				}
				parked, perr := eng.ParkDetachedCopy(localDir, root, filepath.ToSlash(rel), localPath)
				if perr != nil && parked != "" {
					forgetUnder(remote)
				}
				return perr
			},
			// Everything recorded under a share that has gone from the account —
			// parked or removed as empty. A stale etag would let the state heal
			// read a later folder of the same name as server content and turn it
			// into a placeholder pointing at nothing; a stale root mark would
			// then park that folder as "unshared".
			Forget: forgetUnder,
			// Disguised file types: the server stores ".htaccess" as
			// ".htaccess.nimboesc". The escaper is loaded PER CALL, never captured —
			// it's an atomic pointer the engine swaps whenever the user toggles a
			// type in Settings, and this mount outlives that.
			Encode: func(rel string) string { return eng.Escaper().Encode(rel) },
			Decode: func(rel string) string { d, _ := eng.Escaper().Decode(rel); return d },
			// The app-wide pause (the shown account's engine holds it), so the
			// tray's Pause stops every account's mount, not just this one's
			// (Deck #723). pauseChangedOnDemand tells the watcher when it flips.
			Paused: a.Paused,
			// Uploads, hydrations and passes starting or ending: refresh the
			// status line. nudgeNow never blocks (called on transfer goroutines).
			Changed: a.nudgeNow,
			Log:     func(f string, args ...any) { slog.Info("vfs", "msg", fmt.Sprintf(f, args...)) },
		})
		if werr != nil {
			slog.Warn("vfs write-back watcher not started", "dir", localDir, "err", werr)
		}
		if werr == nil {
			// The filter reports every rename and move inside the root —
			// including moves between directories, which the watcher's own
			// ReadDirectoryChanges events show only as REMOVED + ADDED.
			cfapi.SetRenameHandler(connKey, w.NotifyRenamed)
		}
		return w
	}
	m := &odMount{connKey: connKey, remoteRoot: root, accountID: eng.Account.ID}
	a.addMount(localDir, m)
	if strings.Trim(remoteRoot, "/") == "" {
		// The account's whole-account root: remember it, so the account
		// reconnects to this folder next time, primary or background.
		if err := eng.SetOnDemandRoot(localDir); err != nil {
			slog.Warn("could not record the virtual-files root", "dir", localDir, "err", err)
		}
		if d, err := config.Resolve(); err == nil {
			vol := volumeID(localDir)
			_ = d.WithAccount(eng.Account.ID).UpdateAccountState(func(s *config.AccountState) { s.RootVolume = vol })
		}
	}
	a.refreshOverlayRoots()

	// Background state heal: converts plain directories inside the mount back
	// into in-sync cloud placeholders so Explorer shows real state instead of
	// the perpetual "sync pending" arrows. See vfsheal.go for the full story.
	healCtx, healCancel := context.WithCancel(a.ctx)
	m.healCancel = healCancel
	go a.healMountState(healCtx, localDir, root, etags)

	// A confirmed adopt plan runs its local mutations after the sync root is
	// registered (MarkInSync needs it) and strictly before the write-back
	// watcher exists — the watcher pushes local changes to the server as user
	// actions, so a stub delete it observed would become a server-side DELETE.
	// The conversion itself runs on a goroutine: marking hundreds of thousands
	// of files takes minutes, and doing it inside this call froze the whole
	// settings UI for the duration (the watcher is simply created afterwards by
	// the same goroutine, preserving the ordering). The mount is already
	// registered above, so unmounting works throughout; unmount cancels the
	// conversion via m.convertCancel.
	if pending := a.takeStagedAdopt(eng.Account.ID, localDir); pending != nil {
		cctx, cancel := context.WithCancel(a.ctx)
		a.setConvertCancel(m, cancel)
		job := a.takeOverJob(eng.Account.ID, jobConvert, cancel, false)
		job.total.Store(int64(len(pending.plan.Entries)))
		slog.Info("adopt: converting existing files in the background",
			"files", len(pending.plan.Entries), "dir", localDir)
		go a.runAdoptConvert(cctx, job, m, pending.plan, localDir, root, up, startWatcher, false)
		return nil
	}
	// An adopt interrupted by a shutdown owes its conflicts and dead stubs
	// (Deck #500): finish them now, under the same ordering constraint — a
	// conflict rename or stub delete seen by the watcher would reach the server.
	if entries := loadAdoptResume(eng.Account.ID, localDir, root); len(entries) > 0 {
		cctx, cancel := context.WithCancel(a.ctx)
		a.setConvertCancel(m, cancel)
		job := a.takeOverJob(eng.Account.ID, jobConvert, cancel, true)
		job.total.Store(int64(len(entries)))
		slog.Info("adopt: resuming an interrupted conversion", "entries", len(entries), "dir", localDir)
		// The escaper is read per call, as the watcher's Encode is: the user can
		// change disguised types between the scan and this resume.
		plan := vfs.ResumePlan(entries, func(rel string) string { return eng.Escaper().Encode(rel) })
		go a.runAdoptConvert(cctx, job, m, plan, localDir, root, up, startWatcher, true)
		return nil
	}
	a.setWatcher(m, startWatcher())
	slog.Info("on-demand mount connected", "dir", localDir, "remoteRoot", root)
	return nil
}

// vfsErrorToast shows a desktop toast for a failed on-demand operation,
// rate-limited so a burst of failures (e.g. quota exceeded) doesn't spam.
func (a *App) vfsErrorToast(kind, remotePath string, err error) {
	if !a.NotificationsEnabled() {
		return
	}
	a.vfsToastMu.Lock()
	if time.Since(a.lastVfsToast) < 8*time.Second {
		a.vfsToastMu.Unlock()
		return
	}
	a.lastVfsToast = time.Now()
	a.vfsToastMu.Unlock()

	if kind == "corrupt" {
		// A Windows Cloud Files fault, not a sync failure: the entry cannot be
		// opened, repaired or deleted normally. The recipe that clears it is
		// several elevated commands long, so the toast points at the activity
		// feed, which carries the whole thing (vfs.corruptRecovery) — never at
		// a document, since the only one that has it is origin-only.
		notify.Toast(brand.Current.Name+" — on-demand sync",
			filepath.Base(remotePath)+" has corrupt cloud-file metadata (a Windows fault). Your server copy is safe; the activity feed shows how to clear it.", "")
		return
	}
	if kind == "delete-kept" {
		// Not a failure: a folder vanished here while the server still holds
		// things in it this computer never had (or could not check), so the
		// watcher kept it on the server and put it back (vfs.judgeDelete).
		// The log has the exact reason.
		notify.Toast(brand.Current.Name+" — on-demand sync",
			filepath.Base(remotePath)+" wasn't deleted on the server, because it holds files this PC never had. It's back here as an online-only folder. To delete it everywhere, use the web page.", "")
		return
	}
	verb := map[string]string{
		"upload": "upload", "download": "download", "delete-remote": "delete",
		"move": "move", "mkdir-remote": "create folder",
	}[kind]
	if verb == "" {
		verb = kind
	}
	msg := fmt.Sprintf("Couldn't %s %s", verb, filepath.Base(remotePath))
	if strings.Contains(err.Error(), "507") || strings.Contains(strings.ToLower(err.Error()), "quota") {
		msg += " — server storage is full"
	}
	notify.Toast(brand.Current.Name+" — on-demand sync", msg, "")
}

// uploadWithConflictFor builds the on-demand upload op for one account's
// engine: if the server copy changed since we last synced it (its ETag differs
// from the recorded baseline), both sides were edited — the server's version is
// moved aside to a "conflicted copy" so it isn't lost, then ours is uploaded
// and the new baseline recorded.
func (a *App) uploadWithConflictFor(eng *agent.Engine, etags *etagStore) func(ctx context.Context, localPath, remotePath string) error {
	return func(ctx context.Context, localPath, remotePath string) error {
		remotePath = strings.Trim(remotePath, "/")

		// Decline while somebody else holds the lock. Uploading now would hand
		// THEM the conflict when they saved, and in on-demand mode it would also
		// be resolved the wrong way round — the local copy takes the original
		// name here, so the lock holder would lose it. The watcher re-arms on
		// this error rather than treating it as a failure.
		if eng.LockingAvailable() {
			if ent, ok, err := eng.StatRemote(ctx, remotePath); err == nil && ok &&
				ent.Lock.HeldByOther(eng.Account.DAVUser()) {
				return fmt.Errorf("%s: %w", remotePath, vfs.ErrHeldByLock)
			}
		}

		// A file still being written by the program caught changing it (Outlook
		// with a .pst) won't upload yet. Ask before setting the server's copy
		// aside, or that path would stay empty until the program closes.
		if err := transfer.UploadDeferred(localPath); err != nil {
			return err
		}
		// Likewise while it is already being uploaded: the upload would be
		// refused after the server's copy had been moved (Deck #714).
		if transfer.Uploading(localPath) {
			return fmt.Errorf("%s: %w", remotePath, transfer.ErrUploadInProgress)
		}

		base := etags.get(remotePath)
		cur, curExists, statErr := eng.StatRemote(ctx, remotePath)
		switch {
		case base != "" && statErr == nil && curExists && serverEditedSince(base, etags.contentKey(remotePath), cur) && !sameBytesAsServer(localPath, cur):
			// Server changed too — keep both: park the server's version. A
			// failed park must ABORT the upload: proceeding would overwrite
			// the very edit the check just detected. The watcher retries.
			if mErr := parkServerCopy(eng, ctx, remotePath); mErr != nil {
				return fmt.Errorf("could not set the server's edited copy aside: %w", mErr)
			}
		case base == "" && statErr == nil && curExists && !sameBytesAsServer(localPath, cur):
			// No baseline (state loss, a rescue upload) but the server HAS a
			// different copy — overwriting it blind loses somebody's data.
			// Keep both; the data-safe default when history is unknown.
			if mErr := parkServerCopy(eng, ctx, remotePath); mErr != nil {
				return fmt.Errorf("could not set the server's existing copy aside: %w", mErr)
			}
		case base != "" && statErr != nil:
			// The conflict check itself failed — don't fail open into an
			// overwrite; the upload will be retried.
			return fmt.Errorf("could not check the server copy before uploading: %w", statErr)
		}
		etag, err := eng.Upload(ctx, localPath, remotePath)
		if err != nil {
			return err
		}
		// Baseline from the upload's OWN revision when the server names it — a
		// fresh Stat could adopt a concurrent writer's newer revision as ours.
		// The Stat is still needed for the content key, which the PUT does not
		// return; it is recorded only when the Stat IS our revision, and
		// cleared otherwise so an older version's key can't vouch for this one.
		after, ok, serr := eng.StatRemote(ctx, remotePath)
		if etag == "" && serr == nil && ok {
			etag = after.ETag
		}
		if etag != "" {
			etags.set(remotePath, etag)
		}
		key := ""
		if serr == nil && ok && etag != "" && after.ETag == etag {
			key = after.ContentKey()
		}
		etags.setContentKeys(map[string]string{remotePath: key})
		return nil
	}
}

// parkServerCopy moves the server's version of remotePath aside as a
// "conflicted copy" sibling, surfacing the conflict to the user.
func parkServerCopy(eng *agent.Engine, ctx context.Context, remotePath string) error {
	conflict, err := parkName(remotePath, time.Now(), func(dst string) error {
		return eng.MoveRemoteNoReplace(ctx, remotePath, dst)
	})
	if err != nil {
		slog.Warn("vfs conflict: could not park server copy", "remote", remotePath, "err", err)
		return err
	}
	slog.Info("vfs conflict: kept both", "remote", remotePath, "serverCopy", conflict)
	eng.Recorder().Add(activity.Event{Path: conflict, Kind: "conflict"})
	notify.Toast("Sync conflict", filepath.Base(remotePath)+" was edited in both places — kept both copies", "")
	return nil
}

// parkMu serialises parkName.
var parkMu sync.Mutex

// parkName moves a file aside under a conflicted-copy name that is free on the
// server and returns the name it got. move must refuse a destination that
// exists (transport.ErrDestinationExists); the next name, a second on, is then
// tried. The name alone is not unique: a file and an older conflicted copy of
// it, both parked within one second, map to the same one, and a MOVE that
// replaces its destination destroyed the copy parked first (Deck #924).
//
// Parks run one at a time (parkMu). Uploads run in parallel, so two files that
// map to the same name sent their MOVEs in the same instant, before either
// could find the name taken: Nextcloud's file locking then refused BOTH with a
// 500 (LockedException on the destination) and both retried together, for
// ever. Measured on the test VM against a real server, 2026-10-12.
func parkName(remotePath string, now time.Time, move func(dst string) error) (string, error) {
	parkMu.Lock()
	defer parkMu.Unlock()
	src := strings.Trim(remotePath, "/")
	for i := 0; i < transfer.ConflictNameTries; i++ {
		dst := conflictNameAt(remotePath, now.Add(time.Duration(i)*time.Second))
		if dst == src {
			continue // a copy parked this very second: its new name is its own
		}
		err := move(dst)
		if errors.Is(err, transport.ErrDestinationExists) {
			continue
		}
		if err != nil {
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("no free conflicted-copy name for %s", remotePath)
}

// conflictName builds a "<name> (conflicted copy <date>)<ext>" sibling path.
// A marker already in the name is replaced, never stacked (transfer.conflictName
// has the same rule): stacking grew one field filename past MAX_PATH.
func conflictName(remote string) string { return conflictNameAt(remote, time.Now()) }

// conflictNameAt is conflictName with the marker's timestamp given.
func conflictNameAt(remote string, t time.Time) string {
	dir, file := "", strings.Trim(remote, "/")
	if i := strings.LastIndex(file, "/"); i >= 0 {
		dir, file = file[:i+1], file[i+1:]
	}
	file = transfer.StripConflictMarkers(file)
	stem, ext := file, ""
	if j := strings.LastIndex(file, "."); j > 0 {
		stem, ext = file[:j], file[j:]
	}
	return dir + stem + " (conflicted copy " + t.Format("2006-01-02 150405") + ")" + ext
}

// OfflineEntry is one folder in the "available offline" browser.
type OfflineEntry struct {
	Name   string `json:"name"`
	Rel    string `json:"rel"`
	Pinned bool   `json:"pinned"`
}

// BrowseOffline lists an account's virtual-root folders at rel ("" = root)
// with their pin state, for the available-offline panel. acct "" means the
// shown account. Only folders that already exist locally as placeholders
// appear (the tree populates as it's browsed).
func (a *App) BrowseOffline(acct, rel string) []OfflineEntry {
	eng, err := a.acctEngine(acct)
	if err != nil || !cfapi.Supported() {
		return nil
	}
	dir := a.baseDirOf(eng)
	if rel != "" {
		dir = filepath.Join(dir, filepath.FromSlash(rel))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := []OfflineEntry{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		r := e.Name()
		if rel != "" {
			r = rel + "/" + e.Name()
		}
		out = append(out, OfflineEntry{
			Name:   e.Name(),
			Rel:    r,
			Pinned: cfapi.PinStateOf(filepath.Join(dir, e.Name())) == "pinned",
		})
	}
	return out
}

// SetOfflinePin pins (always keep on this device — the watcher downloads any
// online-only content once it hears the attribute change or meets it during
// reconcile, and keeps it current) or unpins (back to online-only preference)
// a folder subtree in an account's virtual root. acct "" means the shown
// account.
func (a *App) SetOfflinePin(acct, rel string, pinned bool) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	p := filepath.Join(a.baseDirOf(eng), filepath.FromSlash(rel))
	if err := cfapi.SetPinState(p, pinned, true); err != nil {
		return err.Error()
	}
	return ""
}

// pokeOnDemand asks every active on-demand mount to reconcile (push-driven).
func (a *App) pokeOnDemand() {
	for _, m := range a.mounts() {
		if w := a.watcherOf(m); w != nil {
			w.Poke()
		}
	}
}

// pauseChangedOnDemand tells every on-demand mount's watcher the pause may
// have flipped: a pause stops their uploads and pinned downloads, a resume
// starts them again (Deck #723).
func (a *App) pauseChangedOnDemand() {
	for _, m := range a.mounts() {
		if w := a.watcherOf(m); w != nil {
			w.PauseChanged()
		}
	}
}

// disconnectAllOnDemand pauses every mount WITHOUT touching its registration:
// placeholders keep their cloud state and the next launch reconnects in place.
// This is the shutdown/auth-loss/account-switch path. unmountOnDemandFor
// unregisters, and Windows then strips the cloud state from the whole tree -
// correct only for an account leaving virtual-files mode or signing out.
func (a *App) disconnectAllOnDemand() {
	for dir, m := range a.mounts() {
		a.stopConvert(m)
		if w := a.watcherOf(m); w != nil {
			w.Close()
		}
		if m.healCancel != nil {
			m.healCancel()
		}
		cfapi.Disconnect(dir, m.connKey)
		a.dropMount(dir)
		slog.Info("on-demand mount disconnected (registration kept)", "dir", dir)
	}
	a.refreshOverlayRoots()
}

// cleanupStrayOnDemand removes the sync roots left by the old experimental
// multi-mount model (a one-time migration). It purges each stray folder, not
// just its registration: an unregistered-but-on-disk placeholder tree is
// stranded (the cldflt filter reports "the cloud file metadata is corrupt and
// unreadable" on every access, blocking even deletion), so the files must be
// removed while a provider is connected. Their content lives on the server, so
// this is non-destructive. The account folder is re-mounted fresh afterwards by
// mountAccountOnDemand.
func (a *App) cleanupStrayOnDemand() {
	if !cfapi.Supported() {
		return
	}
	d, err := config.Resolve()
	if err != nil {
		return
	}
	s, err := d.LoadSettings()
	if err != nil || len(s.OnDemandMounts) == 0 {
		return
	}
	cfapi.UnregisterLegacyShellSyncRoot() // drop the old fixed-id shell entry
	for _, m := range s.OnDemandMounts {
		if err := cfapi.Purge(m.Local); err != nil {
			slog.Warn("purge stray on-demand folder", "dir", m.Local, "err", err)
		} else {
			slog.Info("purged stray on-demand folder", "dir", m.Local)
		}
	}
	_ = d.UpdateSettings(func(s *config.Settings) { s.OnDemandMounts = nil })
}

// NextcloudAppearance reports the user's Nextcloud appearance: "dark", "light",
// or "default" (they follow the system). Returns "" if it can't be determined
// (engine not ready / network error). Used by the "Match Nextcloud theme" mode.
func (a *App) NextcloudAppearance() string {
	if a.eng == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(a.ctx, 8*time.Second)
	defer cancel()
	s, err := a.eng.ThemeAppearance(ctx)
	if err != nil {
		slog.Debug("nextcloud appearance fetch failed", "err", err)
		return ""
	}
	return s
}

// GetTheme returns the UI theme mode: "system" (default), "light", or "dark".
func (a *App) GetTheme() string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil && s.Theme != "" {
			return s.Theme
		}
	}
	return "system"
}

// SetTheme persists the UI theme mode and broadcasts it so every window updates.
func (a *App) SetTheme(mode string) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.Theme = mode
		})
	}
	if a.app != nil {
		a.app.Event.Emit("theme", mode)
	}
}

// GetAccentSource returns where the windows take their accent colour from:
// "brand" (default, the product's own accent), "server" (the Nextcloud
// server's theme colour, as every version before the valley-green rebrand
// did) or "custom" (the user's own colour, GetCustomAccent).
func (a *App) GetAccentSource() string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return normalizeAccentSource(s.AccentSource, s.AccentCustom)
		}
	}
	return "brand"
}

// normalizeAccentSource maps a stored source to one the windows understand:
// anything unknown is "brand", and "custom" needs a colour to be custom.
func normalizeAccentSource(src, custom string) string {
	switch {
	case src == "server":
		return "server"
	case src == "custom" && validAccentHex(custom):
		return "custom"
	}
	return "brand"
}

// validAccentHex reports whether s is a "#RRGGBB" colour.
func validAccentHex(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, c := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// SetAccentSource persists the accent source and tells every window to
// re-apply its accent. "custom" only sticks once a custom colour is saved.
func (a *App) SetAccentSource(src string) {
	if src != "server" && src != "custom" {
		src = "brand"
	}
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.AccentSource = src
			src = normalizeAccentSource(s.AccentSource, s.AccentCustom)
		})
	}
	if a.app != nil {
		a.app.Event.Emit("accentSource", src)
	}
}

// GetCustomAccent returns the user's own accent ("#RRGGBB"), or "" if none.
func (a *App) GetCustomAccent() string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil && validAccentHex(s.AccentCustom) {
			return strings.ToUpper(s.AccentCustom)
		}
	}
	return ""
}

// SetCustomAccent saves the user's own accent and switches to it. Returns
// false (and changes nothing) unless hex is a "#RRGGBB" colour.
func (a *App) SetCustomAccent(hex string) bool {
	hex = strings.ToUpper(strings.TrimSpace(hex))
	if !validAccentHex(hex) {
		return false
	}
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.AccentCustom = hex
			s.AccentSource = "custom"
		})
	}
	if a.app != nil {
		a.app.Event.Emit("customAccent", hex)
		a.app.Event.Emit("accentSource", "custom")
	}
	return true
}

// FlyoutAppearanceDTO carries the flyout's appearance settings to the UI.
type FlyoutAppearanceDTO struct {
	DockIconSize string   `json:"dockIconSize"` // small | medium | large
	PanelWidth   string   `json:"panelWidth"`   // compact | standard | wide
	Density      string   `json:"density"`      // comfortable | compact
	Sections     []string `json:"sections"`     // ordered visible middle sections
}

func defaultFlyoutSections() []string { return []string{"search", "activity", "storage"} }

func sliceHas(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// flyoutWidthFor maps a panel-width setting to a pixel width.
func flyoutWidthFor(pw string) int {
	switch pw {
	case "compact":
		return 320
	case "wide":
		return 440
	default:
		return 360
	}
}

// FlyoutAppearance returns the current flyout appearance, with defaults filled in.
func (a *App) FlyoutAppearance() FlyoutAppearanceDTO {
	dto := FlyoutAppearanceDTO{DockIconSize: "medium", PanelWidth: "standard", Density: "comfortable", Sections: defaultFlyoutSections()}
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			if s.DockIconSize != "" {
				dto.DockIconSize = s.DockIconSize
			}
			if s.PanelWidth != "" {
				dto.PanelWidth = s.PanelWidth
			}
			if s.Density != "" {
				dto.Density = s.Density
			}
			if len(s.FlyoutSections) > 0 {
				dto.Sections = s.FlyoutSections
			} else if s.HideSearch {
				dto.Sections = []string{"activity", "storage"} // migrate the legacy hide-search flag
			}
		}
	}
	return dto
}

// SetFlyoutAppearance persists the flyout appearance, resizes the panel, and
// broadcasts so an open flyout updates live.
func (a *App) SetFlyoutAppearance(dto FlyoutAppearanceDTO) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.DockIconSize, s.PanelWidth, s.Density = dto.DockIconSize, dto.PanelWidth, dto.Density
			s.FlyoutSections = dto.Sections
			s.HideSearch = !sliceHas(dto.Sections, "search") // keep the legacy flag in step
		})
	}
	a.applyFlyoutWidth(dto.PanelWidth)
	a.emit("appearance")
}

// applyFlyoutWidth resizes the tray flyout window to match the panel-width setting.
func (a *App) applyFlyoutWidth(pw string) {
	if a.flyout != nil {
		a.flyout.SetSize(flyoutWidthFor(pw), flyoutHeight)
	}
}

// ShowAppDock reports whether the flyout's right-side app dock is shown
// (default true).
func (a *App) ShowAppDock() bool {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return !s.HideAppDock
		}
	}
	return true
}

// SetShowAppDock persists whether the app dock is shown and broadcasts it so the
// flyout updates live.
func (a *App) SetShowAppDock(on bool) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.HideAppDock = !on
		})
	}
	if a.app != nil {
		a.app.Event.Emit("appdock", on)
	}
}

// AppDockSide reports which edge the app dock sits on: "right" (default),
// "left", or "bottom".
func (a *App) AppDockSide() string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil && (s.AppDockSide == "left" || s.AppDockSide == "bottom") {
			return s.AppDockSide
		}
	}
	return "right"
}

// SetAppDockSide persists the dock edge ("left", "right", or "bottom") and
// broadcasts it so the flyout moves the rail live.
func (a *App) SetAppDockSide(side string) {
	if side != "left" && side != "bottom" {
		side = "right"
	}
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.AppDockSide = side
		})
	}
	if a.app != nil {
		a.app.Event.Emit("appdock-side", side)
	}
}

// ShowSearch reports whether the flyout's file-search bar is shown (default
// true).
func (a *App) ShowSearch() bool {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return !s.HideSearch
		}
	}
	return true
}

// SetShowSearch persists whether the search bar is shown and broadcasts it so
// the flyout updates live.
func (a *App) SetShowSearch(on bool) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.HideSearch = !on
		})
	}
	if a.app != nil {
		a.app.Event.Emit("searchbar", on)
	}
}

// LowMemoryMode reports whether the baseline is read from disk per sync (small
// footprint) rather than held resident in RAM (faster warm syncs). Default true.
func (a *App) LowMemoryMode() bool {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return !s.KeepBaselineInMemory
		}
	}
	return true
}

// SetLowMemoryMode toggles the resident-baseline cache and reopens the store so it
// takes effect immediately (freeing the cache when turning low-memory on).
func (a *App) SetLowMemoryMode(on bool) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.KeepBaselineInMemory = !on
		})
	}
	if a.eng != nil {
		a.eng.ReloadStore()
	}
}

// NotificationsEnabled reports whether desktop toasts are turned on.
func (a *App) NotificationsEnabled() bool {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return !s.MuteNotifications
		}
	}
	return true
}

// SetNotifications turns desktop toasts on or off and persists the choice.
func (a *App) SetNotifications(on bool) {
	notify.SetEnabled(on)
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.MuteNotifications = !on
		})
	}
}

// Status returns the current sync status text.
func (a *App) Status() string {
	s, _ := a.status.get()
	if s == "" {
		return "Starting…"
	}
	return s
}

// ProgressDTO is a live sync-progress snapshot for the flyout.
type ProgressDTO struct {
	Active      bool   `json:"active"`
	Current     string `json:"current"`
	Done        int    `json:"done"`
	Total       int    `json:"total"`
	Speed       int64  `json:"speed"`
	AvgSpeed    int64  `json:"avgSpeed"`
	DoneBytes   int64  `json:"doneBytes"`
	TotalBytes  int64  `json:"totalBytes"`
	Enumerating bool   `json:"enumerating"`
	// Clones are the first syncs running (Status → First sync).
	Clones []CloneRunDTO `json:"clones"`
}

func toProgressDTO(p agent.SyncProgress) ProgressDTO {
	return ProgressDTO{
		Active:      p.Active,
		Current:     p.Current,
		Done:        p.Done,
		Total:       p.Total,
		Speed:       p.Speed,
		AvgSpeed:    p.AvgSpeed,
		DoneBytes:   p.DoneBytes,
		TotalBytes:  p.TotalBytes,
		Enumerating: p.Enumerating,
		Clones:      toCloneRunDTOs(p.Clones),
	}
}

// Progress returns the current sync-progress snapshot.
func (a *App) Progress() ProgressDTO {
	if a.eng == nil {
		return ProgressDTO{}
	}
	return toProgressDTO(a.eng.Progress())
}

// animateTray updates the tray icon to reflect sync state, spinning it while
// syncing. It runs until the app context is cancelled.
func (a *App) animateTray() {
	if a.tray == nil {
		return
	}
	t := time.NewTicker(120 * time.Millisecond)
	defer t.Stop()
	frame, last, lastTip := 0, "", ""
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
			// The tray follows the flyout's status line (Deck #988).
			now := a.trayNow()
			state := trayStateFor(now.State)
			badge := a.trayBadge()
			tip := trayTooltip(brand.Current.Name, now.Main)
			key := state
			if badge {
				key += "+badge"
			}
			switch {
			case state == "sync":
				frame++
				a.setTrayIcon(trayIcon("sync", frame, badge), tip)
				last = key
			case key != last:
				a.setTrayIcon(trayIcon(state, 0, badge), tip)
				last = key
			case tip != lastTip:
				a.tray.SetTooltip(tip)
			}
			lastTip = tip
		}
	}
}

// trayTooltip is the tray icon's hover text: the app's name, and on a second
// line what it is doing (the status line's main text), as OneDrive's does.
// The name alone said nothing about whether it was syncing (GitHub #9
// follow-up).
func trayTooltip(name, line string) string {
	if s := strings.TrimSpace(line); s != "" {
		return name + "\n" + s
	}
	return name
}

// setTrayIcon changes the tray icon and puts its tooltip back. Wails changes
// the icon with a NIM_MODIFY carrying only NIF_ICON, and under
// NOTIFYICON_VERSION_4 an update without NIF_SHOWTIP hides the standard
// tooltip again, so the name set at startup was gone the first time the icon
// changed, a moment after launch (GitHub #9).
func (a *App) setTrayIcon(icon []byte, tip string) {
	a.tray.SetIcon(icon)
	a.tray.SetTooltip(tip)
}

// busyStatusWords are the status-text fragments that mean "the engine is
// working", used to spin the tray icon and colour the flyout's status dot.
//
// KEEP IN STEP with the same list in Flyout.svelte (the `busy` regex) — the two
// are unavoidably duplicated across the Go/Svelte boundary. The scan reports
// itself in stages (see agent.computePlan), and none of those messages contain
// "sync" or "scan", so a new stage word must be added in BOTH places or the tray
// silently stops spinning mid-scan.
var busyStatusWords = []string{"sync", "scan", "reading", "checking", "comparing", "matching", "moving"}

// isBusyStatus reports whether a status string describes work in progress.
func isBusyStatus(status string) bool {
	s := strings.ToLower(status)
	for _, w := range busyStatusWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// trayStateFor maps the composed status (NowStatusDTO.State) to the tray
// icon: anything that needs the user shows the amber warning so it can't go
// unnoticed with the flyout closed (Deck #984).
func trayStateFor(state string) string {
	switch state {
	case "busy":
		return "sync"
	case "attention":
		return "warning"
	case "offline":
		return "error"
	case "paused":
		return "paused"
	default:
		return "idle"
	}
}

// trayBadge reports whether there are pending Nextcloud notifications.
func (a *App) trayBadge() bool {
	return a.eng != nil && a.eng.Notifier().Count() > 0
}

// NotificationCount returns the number of pending Nextcloud notifications, for
// the flyout's notification-bell badge.
func (a *App) NotificationCount() int {
	if a.eng == nil {
		return 0
	}
	return a.eng.Notifier().Count()
}

// HeaderInfo describes the signed-in user and their Nextcloud presence.
type HeaderInfo struct {
	User       string `json:"user"`
	Server     string `json:"server"`
	StatusType string `json:"statusType"` // online | away | dnd | invisible | offline
	StatusMsg  string `json:"statusMsg"`
	StatusIcon string `json:"statusIcon"`

	QuotaUsed  int64   `json:"quotaUsed"`  // bytes used
	QuotaTotal int64   `json:"quotaTotal"` // effective total bytes (0 if unknown)
	QuotaPct   float64 `json:"quotaPct"`   // percent used (0–100)
	Unlimited  bool    `json:"unlimited"`  // no configured quota
}

// Header returns the account name, Nextcloud presence and storage quota for the
// flyout header.
func (a *App) Header() HeaderInfo {
	if a.eng == nil {
		return HeaderInfo{}
	}
	h := HeaderInfo{User: a.eng.Account.LoginName, Server: a.eng.Account.ServerURL}
	if us, err := a.eng.UserStatus(a.ctx); err == nil {
		h.StatusType, h.StatusMsg, h.StatusIcon = us.Status, us.Message, us.Icon
	}
	if q, err := a.eng.Quota(a.ctx); err == nil {
		h.QuotaUsed, h.QuotaTotal, h.QuotaPct = q.Used, q.Total, q.Relative
		h.Unlimited = q.Limit < 0
	}
	return h
}

// AttentionInfo counts items needing the user's attention.
type AttentionInfo struct {
	Conflicts int `json:"conflicts"`
	Blocked   int `json:"blocked"`
	// Locked: files someone else has open. Informational, not a fault — the UI
	// wording should reflect that.
	Locked int `json:"locked"`
	// Detached: folders that stopped being shared with the user (or whose
	// storage was unmounted) and whose kept local copy awaits a decision.
	Detached int `json:"detached"`
}

// Attention reports how many conflicts and can't-sync files are outstanding.
func (a *App) Attention() AttentionInfo {
	if a.eng == nil {
		return AttentionInfo{}
	}
	info := AttentionInfo{
		Conflicts: len(a.eng.PendingConflicts()),
		Blocked:   len(a.eng.BlockedFiles()),
		Locked:    len(a.eng.LockedFiles()),
		Detached:  len(a.eng.DetachedFolders()),
	}
	// Background accounts' conflicts/blocked count toward the badge so they
	// can't go unnoticed; their lists live behind a "Show" switch (the resolve
	// actions operate on the shown account).
	for _, se := range a.secs() {
		info.Conflicts += len(se.eng.PendingConflicts())
		info.Blocked += len(se.eng.BlockedFiles())
		info.Locked += len(se.eng.LockedFiles())
	}
	return info
}

// OtherAttention reports a background account with pending conflicts or
// blocked files, so the Status window can point at it.
type OtherAttention struct {
	ID        string `json:"id"`
	User      string `json:"user"`
	Conflicts int    `json:"conflicts"`
	Blocked   int    `json:"blocked"`
}

// OtherAccountAttention lists background accounts that need attention.
func (a *App) OtherAccountAttention() []OtherAttention {
	out := []OtherAttention{}
	for id, se := range a.secs() {
		c, b := len(se.eng.PendingConflicts()), len(se.eng.BlockedFiles())
		if c+b > 0 {
			out = append(out, OtherAttention{ID: id, User: se.eng.Account.LoginName, Conflicts: c, Blocked: b})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User < out[j].User })
	return out
}

// SetStatusType sets the user's Nextcloud presence (online/away/dnd/invisible).
func (a *App) SetStatusType(t string) {
	if a.eng != nil {
		_ = a.eng.SetUserStatusType(a.ctx, t)
	}
}

// SetStatusMessage sets a custom status message.
func (a *App) SetStatusMessage(msg string) {
	if a.eng != nil {
		_ = a.eng.SetUserStatusMessage(a.ctx, msg, "")
	}
}

// ClearStatusMessage clears the custom status message.
func (a *App) ClearStatusMessage() {
	if a.eng != nil {
		_ = a.eng.ClearUserStatusMessage(a.ctx)
	}
}

// SyncNow triggers an immediate sync of all folders.
func (a *App) SyncNow() {
	if a.eng != nil {
		a.eng.TriggerUserSync() // asked for by name: not held back by a failure backoff
	}
}

// Paused reports whether syncing is paused.
func (a *App) Paused() bool {
	if eng := a.eng; eng != nil {
		return eng.Paused()
	}
	// The shown account is restarting or couldn't start; the pause is one
	// switch for every account, so any background one knows it.
	for _, se := range a.secs() {
		if se.eng != nil {
			return se.eng.Paused()
		}
	}
	return false
}

// eachEngine runs f on every running account engine, the shown account's and
// the background ones. Pause and quiet hours are one switch for the whole app
// in the tray and in Settings, so they have to reach every account; they used
// to reach only the shown one, and background accounts kept syncing.
func (a *App) eachEngine(f func(*agent.Engine)) {
	if a.eng != nil {
		f(a.eng)
	}
	for _, se := range a.secs() {
		if se.eng != nil {
			f(se.eng)
		}
	}
}

// TogglePause flips the paused state and returns the new value.
func (a *App) TogglePause() bool {
	if a.eng == nil {
		return false
	}
	p := !a.eng.Paused()
	a.eachEngine(func(e *agent.Engine) { e.SetPaused(p) })
	a.rebuildTrayMenu() // update the Pause/Resume label
	return p
}

// PauseFor pauses syncing for the given minutes (0 = indefinitely).
func (a *App) PauseFor(minutes int) {
	if a.eng == nil {
		return
	}
	if minutes <= 0 {
		a.eachEngine(func(e *agent.Engine) { e.SetPaused(true) })
	} else {
		a.eachEngine(func(e *agent.Engine) { e.PauseFor(time.Duration(minutes) * time.Minute) })
	}
	a.rebuildTrayMenu()
}

// PauseUntilTomorrow pauses until 08:00 the next day.
func (a *App) PauseUntilTomorrow() {
	if a.eng == nil {
		return
	}
	now := time.Now()
	t := tomorrowMorning(now)
	a.eachEngine(func(e *agent.Engine) { e.PauseFor(t.Sub(now)) })
	a.rebuildTrayMenu()
}

// Resume clears any pause (manual or timed).
func (a *App) Resume() {
	if a.eng != nil {
		a.eachEngine(func(e *agent.Engine) { e.SetPaused(false) })
		a.rebuildTrayMenu()
	}
}

// PauseDTO mirrors the engine's effective pause state for the UI.
type PauseDTO struct {
	Paused bool   `json:"paused"`
	Reason string `json:"reason"`
	Until  string `json:"until"`
}

// PauseInfo returns the current pause state.
func (a *App) PauseInfo() PauseDTO {
	if a.eng == nil {
		return PauseDTO{}
	}
	s := a.eng.PauseState()
	return PauseDTO{Paused: s.Paused, Reason: s.Reason, Until: s.Until}
}

// ScheduleDTO is the quiet-hours auto-pause configuration.
type ScheduleDTO struct {
	Enabled bool `json:"enabled"`
	FromMin int  `json:"fromMin"`
	ToMin   int  `json:"toMin"`
}

// GetPauseSchedule returns the saved quiet-hours window.
func (a *App) GetPauseSchedule() ScheduleDTO {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return ScheduleDTO{Enabled: s.PauseScheduleEnabled, FromMin: s.PauseFromMin, ToMin: s.PauseToMin}
		}
	}
	return ScheduleDTO{}
}

// SetPauseSchedule saves and applies the quiet-hours window.
func (a *App) SetPauseSchedule(enabled bool, fromMin, toMin int) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.PauseScheduleEnabled = enabled
			s.PauseFromMin = fromMin
			s.PauseToMin = toMin
		})
	}
	a.eachEngine(func(e *agent.Engine) {
		e.SetPauseSchedule(agent.PauseSchedule{Enabled: enabled, FromMin: fromMin, ToMin: toMin})
	})
	a.rebuildTrayMenu()
}

// FolderInfo is a synced folder for the flyout's quick buttons.
type FolderInfo struct {
	Name     string `json:"name"`
	LocalDir string `json:"localDir"`
}

// Folders returns the quick-open folders for the flyout: live sync pairs plus
// any on-demand (virtual files) mounts.
func (a *App) Folders() []FolderInfo {
	if a.eng == nil {
		return nil
	}
	out := []FolderInfo{}
	pairs, _ := a.eng.Pairs()
	for _, p := range pairs {
		out = append(out, FolderInfo{Name: filepath.Base(p.LocalDir), LocalDir: p.LocalDir})
	}
	mounts := make([]string, 0, len(a.mounts()))
	for dir := range a.mounts() {
		mounts = append(mounts, dir)
	}
	sort.Strings(mounts) // stable order (map iteration is random)
	for _, dir := range mounts {
		out = append(out, FolderInfo{Name: filepath.Base(dir), LocalDir: dir})
	}
	return out
}

// OpenFolder opens a local folder in the OS file manager.
func (a *App) OpenFolder(localDir string) { openPath(localDir) }

// OpenSyncFolder opens the account's sync folder (base dir) in Explorer.
func (a *App) OpenSyncFolder() {
	dir := a.baseDirOf(a.eng)
	_ = os.MkdirAll(dir, 0o755)
	openPath(dir)
}

// SearchItem is one unified-search hit for the flyout search bar.
type SearchItem struct {
	Title   string `json:"title"`   // file name
	Subline string `json:"subline"` // its folder
	Href    string `json:"href"`    // absolute URL to open it in the browser
}

// Search queries Nextcloud's unified file search for term (for the flyout).
func (a *App) Search(term string) []SearchItem {
	term = strings.TrimSpace(term)
	if a.eng == nil || len(term) < 2 {
		return nil
	}
	results, err := a.eng.SearchFiles(a.ctx, term, 12)
	if err != nil {
		slog.Debug("search failed", "term", term, "err", err)
		return nil
	}
	out := make([]SearchItem, 0, len(results))
	for _, r := range results {
		out = append(out, SearchItem{Title: r.Title, Subline: r.Subline, Href: a.absURL(r.ResourceURL)})
	}
	return out
}

// AppInfo is a Nextcloud app for the flyout (with its pinned state).
// Shortcut reports a Start-menu shortcut for the app (Windows). NOTE: the field
// reaches the frontend through the generated bindings WITHOUT a regen — the
// model constructor's Object.assign passes unknown JSON fields through — so
// keep it additive and read it untyped ((a as any).shortcut) in Svelte.
type AppInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Href     string `json:"href"`
	Icon     string `json:"icon"`
	Pinned   bool   `json:"pinned"`
	Shortcut bool   `json:"shortcut"`
}

// cachedApps returns the navigation-app list, served from a short-lived cache
// when possible. The flyout refetches on every open, so the cache is warm by
// the time a dock icon is clicked — app windows then appear instantly instead
// of waiting a server round-trip before anything shows.
func (a *App) cachedApps(ctx context.Context) ([]transport.App, error) {
	a.appsCacheMu.Lock()
	if a.appsCache != nil && time.Since(a.appsCacheAt) < 2*time.Minute {
		apps := a.appsCache
		a.appsCacheMu.Unlock()
		return apps, nil
	}
	a.appsCacheMu.Unlock()
	apps, err := a.eng.Apps(ctx)
	if err != nil {
		return nil, err
	}
	a.appsCacheMu.Lock()
	a.appsCache, a.appsCacheAt = apps, time.Now()
	a.appsCacheMu.Unlock()
	return apps, nil
}

// Apps returns the account's Nextcloud apps, marking which are pinned.
func (a *App) Apps() []AppInfo {
	if a.eng == nil {
		return nil
	}
	apps, err := a.cachedApps(context.Background())
	if err != nil {
		slog.Warn("apps fetch failed", "err", err)
		return nil
	}
	pinned := map[string]bool{}
	for _, id := range a.eng.PinnedApps() {
		pinned[id] = true
	}
	var st config.Settings
	if d, derr := config.Resolve(); derr == nil {
		st, _ = d.LoadSettings()
	}
	out := make([]AppInfo, 0, len(apps))
	for _, ap := range apps {
		name := ap.Name
		if name == "" {
			name = ap.ID
		}
		out = append(out, AppInfo{ID: ap.ID, Name: name, Href: a.absURL(ap.Href), Icon: a.absURL(ap.Icon),
			Pinned: pinned[ap.ID], Shortcut: shortcutExists(shortcutFileFor(st, ap.ID, name))})
	}
	return out
}

// PinApp / UnpinApp toggle an app's pinned state.
func (a *App) PinApp(id string) {
	if a.eng != nil {
		_ = a.eng.PinApp(id)
	}
}
func (a *App) UnpinApp(id string) {
	if a.eng != nil {
		_ = a.eng.UnpinApp(id)
	}
}

// OpenURL opens a link in the default browser — unless it carries one of the
// nimbo-app URI prefixes the flyout uses, which route to the app-window
// features instead. The prefixes ride the existing binding (adding a bound
// method would need a bindings regen, which has broken a release before).
func (a *App) OpenURL(href string) {
	if id, ok := strings.CutPrefix(href, "nimbo-app://"); ok {
		a.openAppWindow(id)
		return
	}
	if id, ok := strings.CutPrefix(href, "nimbo-app-shortcut://"); ok {
		a.toggleAppShortcut(id)
		return
	}
	openURL(a.absURL(href))
}

// absURL resolves a possibly-relative Nextcloud href (e.g. "/apps/files/")
// against the account's server URL. Absolute URLs are returned unchanged.
func (a *App) absURL(href string) string {
	if a.eng == nil {
		return href
	}
	return resolveServerHref(a.eng.Account.ServerURL, href)
}

// isWebLink reports whether href is an absolute http(s) URL, the only kind a
// server-supplied link is allowed to hand the shell to open.
func isWebLink(href string) bool {
	u, err := url.Parse(href)
	return err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http"))
}

// resolveServerHref joins a Nextcloud href onto the server URL. Hrefs come in
// two shapes: our own paths are relative to the webroot ("/index.php/..."),
// but the server's navigation API returns paths that already carry it
// ("/nextcloud/apps/files/..." for a server at https://host/nextcloud). The
// webroot is stripped when present, the way Nextcloud's own getAbsoluteURL
// does it, so a subpath install doesn't get it twice (GitHub #16). Anything
// with a scheme (https:, mailto:) is returned unchanged.
func resolveServerHref(serverURL, href string) string {
	if href == "" {
		return href
	}
	if u, err := url.Parse(href); err == nil && (u.Scheme != "" || u.Host != "") {
		return href
	}
	base := strings.TrimRight(serverURL, "/")
	if su, err := url.Parse(base); err == nil {
		if root := strings.TrimRight(su.Path, "/"); root != "" {
			if href == root {
				return base
			}
			if rest, ok := strings.CutPrefix(href, root+"/"); ok {
				href = rest
			}
		}
	}
	return base + "/" + strings.TrimLeft(href, "/")
}

// releaseLocksOnExit gives back every account's file locks, and lets go of
// colleagues' files held by the lockout, before the process exits (Deck #722).
// The tray Quit, an in-app update and Windows ending the session all return
// from app.Run without stopping the engines, and a default Nextcloud never
// expires a lock, so without this a document open when OtherSync went away stayed
// locked for everyone until OtherSync next started. Accounts go in parallel under
// one deadline: Windows allows little time at the end of a session, and
// anything left over is still recorded for the startup sweep.
func (a *App) releaseLocksOnExit(timeout time.Duration) {
	var engs []*agent.Engine
	if a.eng != nil {
		engs = append(engs, a.eng)
	}
	for _, se := range a.secs() {
		if se != nil && se.eng != nil {
			engs = append(engs, se.eng)
		}
	}
	if len(engs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, e := range engs {
		wg.Add(1)
		go func(e *agent.Engine) {
			defer wg.Done()
			if n, err := e.ReleaseLocksForExit(ctx); n > 0 || err != nil {
				slog.Info("released locks on exit", "account", e.Account.ID, "released", n, "err", err)
			}
		}(e)
	}
	wg.Wait()
}

// Quit exits the application.
func (a *App) Quit() { a.quit("asked by the app window") }

// quit exits, logging why: without the reason a log that ends looks the same
// whether the user quit, an update did, or the process died (Deck #714).
func (a *App) quit(reason string) {
	slog.Info("quitting", "reason", reason)
	if a.app != nil {
		a.app.Quit()
	}
}

// buildTrayMenu constructs the tray right-click menu reflecting current state.
func (a *App) buildTrayMenu() *application.Menu {
	m := application.NewMenu()
	// Waiting for a sign-in: there is nothing to sync, pause or open, so the
	// menu is the way back in and the way out. Without it, closing the sign-in
	// window on a fresh install left no route to either (GitHub #12).
	if a.NeedsLogin() {
		m.Add("Sign in…").OnClick(func(*application.Context) { a.showLogin() })
		// Updating needs no account, and Settings (where updates normally
		// live) can't open without one (GitHub #11).
		if canApplyUpdate() {
			m.Add("Check for updates…").OnClick(func(*application.Context) { go a.checkForUpdateToast() })
		}
		if u := brand.Current.HelpPage(""); u != "" {
			m.Add("Help").OnClick(func(*application.Context) { openURL(u) })
		}
		m.AddSeparator()
		m.Add("Quit " + brand.Current.Name).OnClick(func(*application.Context) { a.quit("tray menu") })
		return m
	}
	a.addOpenFlyoutItem(m)
	m.Add("Sync now").OnClick(func(*application.Context) { a.SyncNow() })

	ps := a.PauseInfo()
	if ps.Paused {
		if ps.Until != "" {
			info := m.Add("Paused until " + ps.Until)
			info.SetEnabled(false)
		} else {
			info := m.Add("Paused")
			info.SetEnabled(false)
		}
		m.Add("Resume syncing").OnClick(func(*application.Context) { a.Resume() })
	} else {
		sub := m.AddSubmenu("Pause syncing")
		sub.Add("For 1 hour").OnClick(func(*application.Context) { a.PauseFor(60) })
		sub.Add("For 4 hours").OnClick(func(*application.Context) { a.PauseFor(240) })
		sub.Add("Until tomorrow").OnClick(func(*application.Context) { a.PauseUntilTomorrow() })
		sub.Add("Indefinitely").OnClick(func(*application.Context) { a.PauseFor(0) })
	}

	m.AddSeparator()
	if a.eng != nil {
		if pairs, _ := a.eng.Pairs(); len(pairs) == 1 {
			d := pairs[0].LocalDir
			m.Add("Open " + filepath.Base(d)).OnClick(func(*application.Context) { openPath(d) })
		} else if len(pairs) > 1 {
			sub := m.AddSubmenu("Open folder")
			for _, p := range pairs {
				d := p.LocalDir
				sub.Add(filepath.Base(d)).OnClick(func(*application.Context) { openPath(d) })
			}
		}
	}
	m.Add("Sync status").OnClick(func(*application.Context) { a.OpenStatus() })
	m.Add("Settings").OnClick(func(*application.Context) { a.OpenSettings() })
	if u := brand.Current.HelpPage(""); u != "" {
		m.Add("Help").OnClick(func(*application.Context) { openURL(u) })
	}
	m.AddSeparator()
	m.Add("Quit " + brand.Current.Name).OnClick(func(*application.Context) { a.quit("tray menu") })
	return m
}

// rebuildTrayMenu refreshes the tray menu (pause label, folder list) on the main
// thread. Safe to call from any goroutine.
func (a *App) rebuildTrayMenu() {
	if a.tray == nil {
		return
	}
	application.InvokeAsync(func() { a.tray.SetMenu(a.buildTrayMenu()) })
}

// --- Status window data + actions ---

// ActivityItem is one recent sync operation.
type ActivityItem struct {
	Time       string `json:"time"`
	Kind       string `json:"kind"`
	Path       string `json:"path"`       // pair-relative path
	RemotePath string `json:"remotePath"` // files-root-relative path (for sharing)
	LocalPath  string `json:"localPath"`  // absolute local path (for "show in folder"); "" when the event has no owning folder
	Err        string `json:"err"`
	Account    string `json:"account"` // owning account's user name (set when several accounts are configured)
}

// RecentActivity returns the recent sync operations (newest first) across ALL
// syncing accounts, each item tagged with its account when more than one is
// configured.
func (a *App) RecentActivity() []ActivityItem {
	if a.eng == nil {
		return nil
	}
	multi := a.secondaryCount() > 0
	type timed struct {
		item ActivityItem
		at   time.Time
	}
	var all []timed
	collect := func(eng *agent.Engine) {
		// Map each pair's local dir to its remote root so activity (which is
		// pair-relative) can be resolved to a shareable remote path.
		roots := map[string]string{}
		if pairs, err := eng.Pairs(); err == nil {
			for _, p := range pairs {
				roots[p.LocalDir] = strings.Trim(p.RemoteRoot, "/")
			}
		}
		acct := ""
		if multi {
			acct = eng.Account.LoginName
		}
		for _, e := range eng.Recorder().Recent() {
			rp := strings.Trim(e.Path, "/")
			if root := roots[e.Local]; root != "" {
				rp = root + "/" + rp
			}
			// On-demand events are files-root-relative (the watcher reports
			// remoteFor()), so the mount's remote root must come off before the
			// path can be joined to its local dir; live events are pair-relative.
			mountRoot := ""
			if m := a.mount(e.Local); m != nil {
				mountRoot = m.remoteRoot
			}
			all = append(all, timed{
				at: e.Time,
				item: ActivityItem{
					Time: e.Time.Format("15:04:05"), Kind: e.Kind, Path: e.Path, RemotePath: rp,
					LocalPath: activityLocalPath(e.Local, mountRoot, e.Path), Err: e.Err, Account: acct,
				},
			})
		}
	}
	collect(a.eng)
	for _, se := range a.secs() {
		collect(se.eng)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	if len(all) > 200 {
		all = all[:200]
	}
	out := make([]ActivityItem, len(all))
	for i, t := range all {
		out[i] = t.item
	}
	return out
}

// ClearActivity empties the recent activity list for every account, so the
// flyout and Sync status → Activity both start again from nothing. Failures
// that are still unresolved stay in the "needs attention" count.
func (a *App) ClearActivity() {
	if a.eng != nil {
		a.eng.Recorder().Clear()
	}
	for _, se := range a.secs() {
		if se.eng != nil {
			se.eng.Recorder().Clear()
		}
	}
	a.emit("activity")
}

// ConflictItem is a pending conflict awaiting a choice, with both versions'
// size and modified time so the user can decide.
type ConflictItem struct {
	LocalDir     string `json:"localDir"`
	Path         string `json:"path"`
	Kind         string `json:"kind"`
	LocalExists  bool   `json:"localExists"`
	RemoteExists bool   `json:"remoteExists"`
	LocalSize    int64  `json:"localSize"`
	LocalMTime   string `json:"localMTime"` // "YYYY-MM-DD HH:MM" or ""
	RemoteSize   int64  `json:"remoteSize"`
	RemoteMTime  string `json:"remoteMTime"`
}

// Conflicts returns the pending conflicts, each enriched with per-side metadata.
func (a *App) Conflicts() []ConflictItem {
	if a.eng == nil {
		return nil
	}
	const tf = "2006-01-02 15:04"
	var out []ConflictItem
	for _, c := range a.eng.PendingConflicts() {
		it := ConflictItem{
			LocalDir: c.LocalDir, Path: c.Path, Kind: c.Kind,
			LocalExists: c.LocalExists, RemoteExists: c.RemoteExists,
			LocalSize: c.LocalSize, RemoteSize: c.RemoteSize,
		}
		// Metadata was captured when the conflict was detected, so the list opens
		// instantly with no per-conflict server round trip.
		if !c.LocalMTime.IsZero() {
			it.LocalMTime = c.LocalMTime.Format(tf)
		}
		if !c.RemoteMTime.IsZero() {
			it.RemoteMTime = c.RemoteMTime.Format(tf)
		}
		out = append(out, it)
	}
	return out
}

// conflictPreviewMax is how many bytes of each side we sample for the preview —
// enough to eyeball a text file, small enough to fetch instantly (we close the
// remote stream after this, so a big file is never fully downloaded).
const conflictPreviewMax = 16 * 1024

// SidePreview is one side (local or server) of a conflict's content preview.
type SidePreview struct {
	Exists    bool   `json:"exists"`
	Size      int64  `json:"size"`
	IsText    bool   `json:"isText"`
	Preview   string `json:"preview"`   // sampled text (UTF-8), empty for binary/missing
	Truncated bool   `json:"truncated"` // file is larger than the sample
	Note      string `json:"note"`      // why there's no text preview (binary / deleted / error)
}

// ConflictPreview holds both versions' content previews so the user can see what
// they're choosing between, not just sizes and timestamps.
type ConflictPreview struct {
	Local  SidePreview `json:"local"`
	Remote SidePreview `json:"remote"`
}

// ConflictPreview returns a short text sample of each side of a pending conflict.
// Binary files report a note instead of garbled text; the remote stream is closed
// after the sample, so large files aren't fully downloaded just to preview them.
func (a *App) ConflictPreview(localDir, path string) ConflictPreview {
	var out ConflictPreview
	if a.eng == nil {
		return out
	}
	var rroot string
	var lEx, rEx, found bool
	for _, c := range a.eng.PendingConflicts() {
		if c.LocalDir == localDir && c.Path == path {
			rroot, lEx, rEx, found = c.RemoteRoot, c.LocalExists, c.RemoteExists, true
			break
		}
	}
	if !found {
		return out
	}

	if lEx {
		lp := filepath.Join(localDir, filepath.FromSlash(path))
		if fi, err := os.Stat(lp); err == nil && !fi.IsDir() {
			out.Local.Exists = true
			out.Local.Size = fi.Size()
			if f, err := os.Open(lp); err == nil {
				b, _ := io.ReadAll(io.LimitReader(f, conflictPreviewMax))
				f.Close()
				fillPreview(&out.Local, b, fi.Size())
			} else {
				out.Local.Note = "couldn't read the local file"
			}
		}
	} else {
		out.Local.Note = "deleted here"
	}

	if rEx {
		rp := strings.Trim(rroot, "/") + "/" + path
		if rc, hdr, err := a.eng.Client().Get(a.ctx, rp); err == nil {
			b, _ := io.ReadAll(io.LimitReader(rc, conflictPreviewMax))
			rc.Close() // abort the rest of the transfer — preview only
			out.Remote.Exists = true
			if cl := hdr.Get("Content-Length"); cl != "" {
				fmt.Sscan(cl, &out.Remote.Size)
			}
			if out.Remote.Size == 0 {
				out.Remote.Size = int64(len(b))
			}
			fillPreview(&out.Remote, b, out.Remote.Size)
		} else {
			out.Remote.Note = "couldn't fetch the server file"
		}
	} else {
		out.Remote.Note = "deleted on server"
	}
	return out
}

// fillPreview classifies a sampled byte slice and fills a SidePreview: a text
// sample if it looks like text, otherwise a "binary" note.
func fillPreview(s *SidePreview, b []byte, fullSize int64) {
	if looksLikeText(b) {
		s.IsText = true
		s.Preview = string(b)
		s.Truncated = fullSize > int64(len(b))
	} else {
		s.Note = "binary file — no text preview"
	}
}

// looksLikeText reports whether a sample is plausibly UTF-8 text: no NUL bytes and
// valid UTF-8 (tolerating a rune cut off by the sample boundary).
func looksLikeText(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	if utf8.Valid(b) {
		return true
	}
	for k := 1; k <= 3 && k < len(b); k++ { // sample may have sliced mid-rune
		if utf8.Valid(b[:len(b)-k]) {
			return true
		}
	}
	return false
}

// conflictPolicy maps a settings string to the engine policy ("" = Ask).
func conflictPolicy(s string) transfer.ConflictPolicy {
	switch s {
	case "keepboth":
		return transfer.PolicyAuto
	case "newest":
		return transfer.PolicyNewest
	default:
		return transfer.PolicyAsk
	}
}

// GetConflictPolicy returns the saved default conflict policy.
func (a *App) GetConflictPolicy() string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil && s.ConflictPolicy != "" {
			return s.ConflictPolicy
		}
	}
	return "ask"
}

// SetConflictPolicy saves and applies the default conflict policy.
func (a *App) SetConflictPolicy(policy string) {
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.ConflictPolicy = policy
		})
	}
	if a.eng != nil {
		a.eng.SetConflictPolicy(conflictPolicy(policy))
		a.eng.TriggerSync() // re-evaluate any deferred conflicts under the new policy
	}
}

// GetAllowedFilenames returns the filenames the user permits even when normally
// blocked (the builtin web-config block — .htaccess/.htpasswd/.user.ini — or the
// server's forbidden list).
func (a *App) GetAllowedFilenames() []string {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return s.AllowedFilenames
		}
	}
	return nil
}

// SetAllowedFilenames persists the allow-list (trimmed, de-duped) and applies it
// live: the running engine rebuilds its forbidden-name matcher and re-syncs, so a
// change takes effect immediately instead of on next launch.
func (a *App) SetAllowedFilenames(names []string) {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[strings.ToLower(n)] {
			continue
		}
		seen[strings.ToLower(n)] = true
		out = append(out, n)
	}
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.AllowedFilenames = out
		})
	}
	if a.eng != nil {
		a.eng.SetAllowedFilenames(out)
	}
}

// GetIgnorePatterns returns the global ignore patterns (one glob per entry) that
// exclude matching paths from every sync pair, on top of Nimbo's built-in
// defaults (node_modules, .git, OS/editor cruft, …).
func (a *App) GetIgnorePatterns() []string {
	if d, err := config.Resolve(); err == nil {
		if pats, e := d.LoadIgnore(); e == nil {
			return pats
		}
	}
	return nil
}

// SetIgnorePatterns persists the global ignore patterns (trimmed, comments/blank
// lines dropped) and triggers a sync so the change applies promptly. Ignored
// paths are left untouched on both sides (not synced, not deleted).
func (a *App) SetIgnorePatterns(patterns []string) {
	var out []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		out = append(out, p)
	}
	if d, err := config.Resolve(); err == nil {
		_ = d.SaveIgnore(out)
	}
	if a.eng != nil {
		a.eng.TriggerSync() // re-evaluate with the new patterns now
	}
}

// DiagnosticsDTO is a connection/sync health snapshot for the health panel.
type DiagnosticsDTO struct {
	ServerURL     string `json:"serverURL"`
	ServerVersion string `json:"serverVersion"`
	Account       string `json:"account"`
	PushAvailable bool   `json:"pushAvailable"`
	PushConnected bool   `json:"pushConnected"`
	PushUptime    string `json:"pushUptime"`
	LastStatus    string `json:"lastStatus"`
	LastSync      string `json:"lastSync"`
	// AdoptScanDirs is the adopt scan's live heartbeat: directories listed so
	// far, 0 when no scan is running. Rides this already-polled DTO so the
	// scanning overlay gets a moving number without a new binding.
	AdoptScanDirs int `json:"adoptScanDirs"`
	// AdoptConvertDone/Total is the background conversion's heartbeat (files
	// marked so far / plan size); Total 0 = no conversion running.
	AdoptConvertDone  int `json:"adoptConvertDone"`
	AdoptConvertTotal int `json:"adoptConvertTotal"`
	// RevertDone/Total: the leave-VFS pass, same shape.
	RevertDone  int `json:"revertDone"`
	RevertTotal int `json:"revertTotal"`
	// EscapeExtensions: file types currently synced under disguised names
	// (server-forbidden names only). Rides here so the Exclusions UI can list
	// them without a new binding.
	EscapeExtensions []string `json:"escapeExtensions"`
	// LockingAvailable: the server has the files_lock app. When false the UI must
	// say it CANNOT KNOW who has a file open — "nobody has this open" would be a
	// different and untrue claim. Rides here rather than adding a binding.
	LockingAvailable bool `json:"lockingAvailable"`
	// ObservedLocks: files other users currently have open, across every account.
	ObservedLocks []LockDTO `json:"observedLocks"`
	// FileLocking: whether OtherSync takes locks of its own (off by default).
	FileLocking bool `json:"fileLocking"`
	// FileLockout: whether OtherSync also holds other people's locked files open
	// locally, so the editor here refuses them (off by default).
	FileLockout bool `json:"fileLockout"`
	// BadgesRegistered: the current generation of Explorer corner badges is
	// registered on this machine (badges.go). When false in live mode, the UI
	// offers the one-UAC enable step.
	BadgesRegistered bool `json:"badgesRegistered"`
	// HeldLocks: locks NIMBO holds, across every account. Surfaced so the user can
	// see and clear them — the server will never expire one on its own.
	HeldLocks []LockDTO `json:"heldLocks"`
	// Local network route (spec 2026-09-13).
	Route        string `json:"route"`        // "local" | "public"
	RouteReason  string `json:"routeReason"`  // why public, when a local address is set
	LocalAddress string `json:"localAddress"` // configured dial target, "" = none
}

// releaseAllLocks drops every lock OtherSync holds, across the shown account and
// every background one. Returns "" on success or a message for the UI.
//
// Worth having a button for: the server never expires a lock, and no other user
// can clear one, so a stuck lock would otherwise need an administrator.
func (a *App) releaseAllLocks() string {
	if a.eng == nil {
		return "Not signed in."
	}
	ctx := a.ctx
	total := 0
	var firstErr error
	rel := func(eng *agent.Engine) {
		if eng == nil {
			return
		}
		n, err := eng.ReleaseAllLocks(ctx)
		total += n
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	rel(a.eng)
	for _, se := range a.secs() {
		rel(se.eng)
	}
	if firstErr != nil {
		return fmt.Sprintf("Released %d, but some could not be released: %v", total, firstErr)
	}
	return ""
}

// LockDTO is one file another user holds open, for the Settings list.
type LockDTO struct {
	Path      string `json:"path"`
	Owner     string `json:"owner"`     // display name where the server gave one, else the login
	Summary   string `json:"summary"`   // ready-made one-liner; an app lock names no person
	OwnerType int    `json:"ownerType"` // 0 manual, 1 an app (Text/Office), 2 token
	Since     string `json:"since"`     // RFC3339; empty when the server gave no time
	Account   string `json:"account"`   // login name of the account it belongs to
	LocalDir  string `json:"localDir"`  // the sync folder it is listed under, for UnlockStaleLock
	CanUnlock bool   `json:"canUnlock"` // a stale lock on a file this account owns (#733)
}

// UnlockStaleLock clears another person's stale lock on a file the account
// owns: the In use list's Unlock button (#733). account, localDir and path are
// the LockDTO's. Returns "" on success or a message for the UI.
func (a *App) UnlockStaleLock(account, localDir, path string) string {
	eng := a.engineForLogin(account)
	if eng == nil {
		return "That account is not signed in."
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	if err := eng.UnlockStale(ctx, localDir, path); err != nil {
		return "Could not unlock " + filepath.Base(filepath.FromSlash(path)) + ": " + err.Error()
	}
	return ""
}

// engineForLogin finds the shown or background account with this login name.
func (a *App) engineForLogin(login string) *agent.Engine {
	if a.eng != nil && a.eng.Account.LoginName == login {
		return a.eng
	}
	for _, se := range a.secs() {
		if se.eng != nil && se.eng.Account.LoginName == login {
			return se.eng
		}
	}
	return nil
}

// Diagnostics returns Nimbo's current health (no network calls) for the UI.
func (a *App) Diagnostics() DiagnosticsDTO {
	if a.eng == nil {
		return DiagnosticsDTO{LastStatus: "Not signed in"}
	}
	d := a.eng.Diagnostics()
	// The shown account's own file-availability change (setup's overlay reads
	// it here); the account list carries every account's.
	progress := map[string][2]int{}
	if kind, done, total := a.jobProgress(a.eng.Account.ID); kind != "" {
		progress[kind] = [2]int{done, total}
	}
	dto := DiagnosticsDTO{
		ServerURL:         d.ServerURL,
		ServerVersion:     d.ServerVersion,
		Account:           d.Account,
		PushAvailable:     d.PushAvailable,
		PushConnected:     d.PushConnected,
		LastStatus:        d.LastStatus,
		LastSync:          "—",
		AdoptScanDirs:     progress[jobScan][0],
		AdoptConvertDone:  progress[jobConvert][0],
		AdoptConvertTotal: progress[jobConvert][1],
		RevertDone:        progress[jobRevert][0],
		RevertTotal:       progress[jobRevert][1],
		Route:             d.Route,
		RouteReason:       d.RouteReason,
		LocalAddress:      d.LocalAddress,
	}
	if s, err := config.Resolve(); err == nil {
		if set, e := s.LoadSettings(); e == nil {
			dto.EscapeExtensions = set.EscapeExtensions
			dto.FileLocking = set.FileLocking
			dto.FileLockout = set.FileLockout
		}
	}
	dto.BadgesRegistered = badgesRegistered()
	dto.LockingAvailable = a.eng.LockingAvailable()
	dto.ObservedLocks = []LockDTO{}
	collectLocks := func(eng *agent.Engine) {
		if eng == nil {
			return
		}
		now := time.Now()
		for _, f := range eng.LockedFiles() {
			var since string
			if !f.Since.IsZero() {
				since = f.Since.Format(time.RFC3339)
			}
			dto.ObservedLocks = append(dto.ObservedLocks, LockDTO{
				Path: f.Path, Owner: f.Who(), Summary: f.Summary(), OwnerType: int(f.OwnerType),
				Since: since, Account: eng.Account.LoginName,
				LocalDir: f.LocalDir, CanUnlock: f.CanUnlock(eng.Account.DAVUser(), now),
			})
		}
	}
	collectLocks(a.eng)
	// Background accounts too, or a lock held under one is invisible.
	for _, se := range a.secs() {
		collectLocks(se.eng)
	}
	sort.Slice(dto.ObservedLocks, func(i, j int) bool {
		return dto.ObservedLocks[i].Path < dto.ObservedLocks[j].Path
	})
	dto.HeldLocks = []LockDTO{}
	collectHeld := func(eng *agent.Engine) {
		if eng == nil {
			return
		}
		for _, h := range eng.HeldLocks() {
			var since string
			if !h.Taken.IsZero() {
				since = h.Taken.Format(time.RFC3339)
			}
			dto.HeldLocks = append(dto.HeldLocks, LockDTO{
				Path: h.RemotePath, Owner: h.Account, Summary: h.RemotePath,
				Since: since, Account: h.Account,
			})
		}
	}
	collectHeld(a.eng)
	for _, se := range a.secs() {
		collectHeld(se.eng)
	}
	sort.Slice(dto.HeldLocks, func(i, j int) bool { return dto.HeldLocks[i].Path < dto.HeldLocks[j].Path })
	if d.PushConnected && !d.PushSince.IsZero() {
		dto.PushUptime = humanDuration(time.Since(d.PushSince))
	}
	if !d.LastSyncAt.IsZero() {
		dto.LastSync = humanAgo(time.Since(d.LastSyncAt))
	}
	return dto
}

// humanDuration renders an uptime like "2h 14m" / "9m" / "45s".
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// humanAgo renders an elapsed time like "just now" / "12s ago" / "3m ago".
func humanAgo(d time.Duration) string {
	switch {
	case d < 5*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}

// ResolveConflict settles a conflict: choice is "local", "remote", or "both".
func (a *App) ResolveConflict(localDir, path, choice string) string {
	if a.eng == nil {
		return "not signed in"
	}
	var c transfer.Choice
	switch choice {
	case "local":
		c = transfer.ChoiceKeepLocal
	case "remote":
		c = transfer.ChoiceKeepRemote
	default:
		c = transfer.ChoiceKeepBoth
	}
	for _, it := range a.eng.PendingConflicts() {
		if it.LocalDir == localDir && it.Path == path {
			if err := a.eng.ResolveConflict(context.Background(), it, c); err != nil {
				slog.Warn("resolve conflict failed", "path", path, "choice", choice, "err", err)
				return err.Error()
			}
			slog.Info("conflict resolved", "path", path, "choice", choice)
			return ""
		}
	}
	return "" // already settled: a pass or an earlier click got there first
}

// DetachedDTO is a folder that stopped being shared with the user (or whose
// storage was unmounted) and whose kept local copy is waiting for a decision.
type DetachedDTO struct {
	LocalDir  string `json:"localDir"`
	Rel       string `json:"rel"`
	Name      string `json:"name"`
	LocalPath string `json:"localPath"` // where the copy is — the key ResolveDetached takes
	MovedOut  bool   `json:"movedOut"`  // parked beside the sync folder (on-demand), not inside it
	At        string `json:"at"`
}

// DetachedFolders lists the folders awaiting a decision (Status → No longer shared).
func (a *App) DetachedFolders() []DetachedDTO {
	if a.eng == nil {
		return nil
	}
	out := []DetachedDTO{}
	for _, d := range a.eng.DetachedFolders() {
		out = append(out, DetachedDTO{
			LocalDir: d.LocalDir, Rel: d.Rel, Name: d.Name, LocalPath: d.LocalPath, MovedOut: d.MovedOut,
			At: d.At.Format("2006-01-02 15:04"),
		})
	}
	return out
}

// ResolveDetached applies the user's decision for the kept copy at localPath
// (DetachedDTO.LocalPath): "keep" (it becomes their own and syncs to their
// account — a copy parked beside an on-demand folder is moved back in first),
// "move" (into dest, a folder they picked outside their sync folders) or
// "delete" (to the Recycle Bin). Returns "" on success or an error string.
func (a *App) ResolveDetached(localPath, choice, dest string) string {
	if a.eng == nil {
		return "not signed in"
	}
	if err := a.eng.ResolveDetached(localPath, choice, dest); err != nil {
		return err.Error()
	}
	return ""
}

// NotifAction is a button on a notification.
type NotifAction struct {
	Label string `json:"label"`
}

// NotifItem is a Nextcloud notification.
type NotifItem struct {
	ID      int           `json:"id"`
	App     string        `json:"app"`
	Subject string        `json:"subject"`
	Message string        `json:"message"`
	Link    string        `json:"link"`
	Actions []NotifAction `json:"actions"`
	Account string        `json:"account"` // "login@host" of the account it came to (GitHub #20)
}

// NotificationList returns the current notifications.
func (a *App) NotificationList() []NotifItem {
	if a.eng == nil {
		return nil
	}
	var out []NotifItem
	acct := a.eng.Account.Address()
	for _, n := range a.eng.Notifier().List() {
		acts := make([]NotifAction, 0, len(n.Actions))
		for _, ac := range n.Actions {
			acts = append(acts, NotifAction{Label: ac.Label})
		}
		out = append(out, NotifItem{ID: n.ID, App: n.App, Subject: n.Subject, Message: n.Message, Link: n.Link,
			Actions: acts, Account: acct})
	}
	return out
}

// DismissNotification removes a notification by ID.
func (a *App) DismissNotification(id int) {
	if a.eng != nil {
		_ = a.eng.DismissNotification(context.Background(), id)
	}
}

// DismissAllNotifications clears every notification for the active account.
func (a *App) DismissAllNotifications() {
	if a.eng != nil {
		_ = a.eng.DismissAllNotifications(context.Background())
	}
}

// DoNotificationAction runs a notification's action by label on the shown
// account (the Status-window UI binding).
func (a *App) DoNotificationAction(id int, label string) {
	a.doNotificationActionFor("", id, label)
}

// engineFor returns the engine for the given account id: the shown engine when
// the id is empty or matches it, otherwise the matching secondary; falls back to
// the shown engine.
func (a *App) engineFor(acct string) *agent.Engine {
	if a.eng != nil && (acct == "" || a.eng.Account.ID == acct) {
		return a.eng
	}
	if se := a.secondary(acct); se != nil {
		return se.eng
	}
	return a.eng
}

// doNotificationActionFor runs a notification's action by label on the given
// account — so a toast raised by a secondary account acts on THAT account, not
// whichever one the UI happens to show.
func (a *App) doNotificationActionFor(acct string, id int, label string) {
	eng := a.engineFor(acct)
	if eng == nil {
		return
	}
	for _, n := range eng.Notifier().List() {
		if n.ID != id {
			continue
		}
		for _, ac := range n.Actions {
			if ac.Label == label {
				if ac.IsWeb() {
					// A link to open, not a request to send (GitHub #20).
					if href := resolveServerHref(eng.Account.ServerURL, ac.Link); isWebLink(href) {
						openURL(href)
					}
					return
				}
				if err := eng.DoNotificationAction(context.Background(), ac); err != nil {
					slog.Warn("notification action failed", "label", label, "err", err)
				}
				a.emit("notifications")
				return
			}
		}
	}
}

// BlockedItem is a file that can't sync (server-forbidden name), or — when
// Escaping is set — a synthetic row for an extension currently being escaped
// (its "Ext" is what a "stop escaping" action removes).
type BlockedItem struct {
	Abs       string `json:"abs"`
	Path      string `json:"path"`
	Reason    string `json:"reason"`
	Ext       string `json:"ext"`       // file extension (for the escape opt-in label)
	Escapable bool   `json:"escapable"` // opting Ext in would let this file sync
	Escaping  bool   `json:"escaping"`  // synthetic row: this Ext is currently escaped
	// Remote is set for a SERVER item whose name Windows cannot hold (Deck
	// #984): it can only be renamed on the server (RenameOnServer).
	Remote string `json:"remote,omitempty"`
}

// BlockedList returns files that can't sync, plus a synthetic row per
// currently-escaped extension so the UI can offer to stop escaping it.
func (a *App) BlockedList() []BlockedItem {
	if a.eng == nil {
		return nil
	}
	var out []BlockedItem
	for _, b := range a.eng.BlockedFiles() {
		out = append(out, blockedItem(b, a.eng.CanEscape))
	}
	for _, ext := range a.eng.EscapedExtensions() {
		out = append(out, BlockedItem{Path: ext, Ext: ext, Escaping: true,
			Reason: "syncing on the server under a renamed copy"})
	}
	return out
}

// BlacklistBlocked stops attempting to sync a blocked file.
func (a *App) BlacklistBlocked(abs string) {
	if a.eng != nil {
		_ = a.eng.BlacklistPath(abs)
	}
}

// escape-control sentinels smuggled through RenameBlocked's newName argument, so
// the opt-in / opt-out actions need no new Wails binding (a bindings regen once
// broke a release). A real rename target is a basename and can never contain a
// slash, so these can't collide with one.
const (
	escapeOptIn  = "//escape"    // opt in the blocked file's extension
	escapeOptOut = "//unescape:" // + <ext>: stop escaping that extension
)

// RenameOnServer renames a "Can't sync" server item (a row with Remote set,
// identified by its Abs) to newName in the same server folder, never replacing
// anything there. It returns "" on success, else a message for the user.
func (a *App) RenameOnServer(abs, newName string) string {
	if a.eng == nil {
		return "Not signed in."
	}
	for _, b := range a.eng.BlockedFiles() {
		if b.Remote == "" || b.Abs != abs {
			continue
		}
		if err := a.eng.RenameOnServer(b.Remote, strings.TrimSpace(newName)); err != nil {
			return "Couldn't rename it: " + err.Error()
		}
		a.pokeOnDemand() // on-demand: list the folder now so it appears
		a.emit("blocked")
		return ""
	}
	return "It is no longer in the list."
}

// RenameBlocked renames a blocked file so it can sync — or, when newName is an
// escape-control sentinel, opts the file's extension into (or out of) escaping.
func (a *App) RenameBlocked(abs, newName string) {
	if a.eng == nil {
		return
	}
	switch {
	case newName == escapeOptIn:
		if err := a.eng.EnableEscaping(filepath.Ext(filepath.Base(abs))); err != nil {
			notify.Toast(brand.Current.Name, "Couldn't start syncing those files: "+err.Error(), "")
		}
	case strings.HasPrefix(newName, escapeOptOut):
		ext := strings.TrimPrefix(newName, escapeOptOut)
		go func() { // server round-trips (scan + deletes); don't block the UI thread
			if n, err := a.eng.DisableEscaping(a.ctx, ext); err != nil {
				notify.Toast(brand.Current.Name, "Couldn't stop escaping "+ext+": "+err.Error(), "")
			} else {
				slog.Info("stopped escaping", "ext", ext, "serverCopiesRemoved", n)
			}
			a.emit("blocked")
		}()
	default:
		_ = a.eng.RenameBlocked(abs, newName)
	}
}

// DeleteBlocked deletes a blocked file from disk (it can't sync because of its name).
func (a *App) DeleteBlocked(abs string) {
	if a.eng != nil {
		_ = a.eng.DeleteBlocked(abs)
	}
}

// DeleteAllBlocked deletes every blocked file from disk; returns the count removed.
func (a *App) DeleteAllBlocked() int {
	if a.eng == nil {
		return 0
	}
	n, _ := a.eng.DeleteAllBlocked()
	return n
}

// OpenStatus opens (or focuses) the status window.
func (a *App) OpenStatus() { a.openStatus("") }

// OpenStatusTab opens (or focuses) the status window on a specific tab
// ("activity", "conflicts", "notifications", "blocked", "inuse", "detached", "trash").
func (a *App) OpenStatusTab(tab string) {
	// The status line's "needs signing in again" opens that account's sign-in
	// (Deck #1130); reusing this call needs no new binding.
	if id, ok := strings.CutPrefix(tab, signInTab); ok {
		a.showLoginFor(id)
		return
	}
	// So does "needs review", for the account's Settings page (Deck #1224).
	if id, ok := strings.CutPrefix(tab, reviewTab); ok {
		a.openSettingsTab(accountTab + id)
		return
	}
	a.openStatus(tab)
}

// InitialStatusTab returns (and clears) the tab the status window should open
// on; the status view calls it once on mount. "" means the default tab.
func (a *App) InitialStatusTab() string {
	t := a.statusTab
	a.statusTab = ""
	return t
}

func (a *App) openStatus(tab string) {
	a.statusTab = tab
	if a.statusWin != nil {
		a.statusWin.Show()
		a.statusWin.Focus()
		if tab != "" && a.app != nil {
			a.app.Event.Emit("status-tab", tab) // already open → switch its tab
		}
		return
	}
	a.statusWin = a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:   "status",
		Title:  brand.Current.Name,
		Width:  760,
		Height: 580,
		URL:    "/#status",
	})
	a.statusWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { a.statusWin = nil })
}

// --- Sharing ---

// ShareDTO is an existing share on the target path.
type ShareDTO struct {
	ID          string `json:"id"`
	Type        int    `json:"type"`      // 0 = user, 3 = public link
	ShareWith   string `json:"shareWith"` // username (user shares)
	URL         string `json:"url"`       // public-link URL
	Permissions int    `json:"permissions"`
	Expiration  string `json:"expiration"`
}

// OpenShare opens (or focuses) the share window for a remote, files-root-relative
// path (e.g. "Photos/trip.jpg").
// bringToFront shows a window and forces it to the foreground. A brief
// always-on-top toggle defeats Windows' foreground-stealing lock when the window
// is opened from a background activation (e.g. an Explorer context-menu verb).
func bringToFront(w *application.WebviewWindow) {
	if w == nil {
		return
	}
	w.Show()
	w.SetAlwaysOnTop(true)
	w.Focus()
	w.SetAlwaysOnTop(false)
}

func (a *App) OpenShare(remotePath string) {
	a.sharePath = strings.Trim(remotePath, "/")
	if a.shareWin != nil {
		bringToFront(a.shareWin)
		a.emit("share:target") // tell the window to reload for the new path
		return
	}
	a.shareWin = a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "share", Title: brand.Current.Name + " — Share", Width: 480, Height: 560, URL: "/#share",
	})
	a.shareWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { a.shareWin = nil })
	bringToFront(a.shareWin)
}

// ShareTarget returns the path the share window is acting on.
func (a *App) ShareTarget() string { return a.sharePath }

// ShareList returns the existing shares on the target path.
func (a *App) ShareList() []ShareDTO {
	if a.eng == nil || a.sharePath == "" {
		return nil
	}
	shares, err := a.eng.ListShares(a.ctx, a.sharePath)
	if err != nil {
		slog.Warn("list shares failed", "path", a.sharePath, "err", err)
		return nil
	}
	out := make([]ShareDTO, 0, len(shares))
	for _, s := range shares {
		out = append(out, ShareDTO{
			ID: s.ID.String(), Type: s.ShareType, ShareWith: s.ShareWith,
			URL: s.URL, Permissions: s.Permissions, Expiration: s.Expiration,
		})
	}
	return out
}

func sharePerms(allowEdit bool) int {
	if allowEdit {
		return transport.PermRead | transport.PermUpdate | transport.PermCreate | transport.PermDelete
	}
	return transport.PermRead
}

// CreatePublicLink creates a public-link share on the target path. password and
// expiration ("YYYY-MM-DD") are optional. Returns "" on success or an error.
func (a *App) CreatePublicLink(password, expiration string, allowEdit bool) string {
	if a.eng == nil {
		return "not signed in"
	}
	_, err := a.eng.CreatePublicLink(a.ctx, a.sharePath, transport.PublicLinkOptions{
		Password: password, Permissions: sharePerms(allowEdit), Expiration: expiration,
	})
	if err != nil {
		return err.Error()
	}
	notify.Toast("Public link created", filepath.Base(a.sharePath)+" now has a shareable link", "")
	go a.eng.RefreshShares(a.ctx) // the shared marker appears without waiting for the poll
	return ""
}

// CreateUserShare shares the target path with another user. Returns "" on success.
func (a *App) CreateUserShare(user string, allowEdit bool) string {
	if a.eng == nil {
		return "not signed in"
	}
	if strings.TrimSpace(user) == "" {
		return "enter a username"
	}
	if _, err := a.eng.CreateUserShare(a.ctx, a.sharePath, strings.TrimSpace(user), sharePerms(allowEdit)); err != nil {
		return err.Error()
	}
	notify.Toast("Shared", filepath.Base(a.sharePath)+" shared with "+strings.TrimSpace(user), "")
	go a.eng.RefreshShares(a.ctx)
	return ""
}

// DeleteShare removes a share by ID. Returns "" on success.
func (a *App) DeleteShare(id string) string {
	if a.eng == nil {
		return "not signed in"
	}
	if err := a.eng.DeleteShare(a.ctx, id); err != nil {
		return err.Error()
	}
	go a.eng.RefreshShares(a.ctx) // an unshared folder drops its marker promptly
	return ""
}

// CopyToClipboard copies text (e.g. a share link) to the system clipboard.
func (a *App) CopyToClipboard(text string) {
	if a.app != nil {
		a.app.Clipboard.SetText(text)
	}
}

// VersionDTO is a stored version of the version-window's target file.
type VersionDTO struct {
	Href     string `json:"href"`
	Modified string `json:"modified"`
	Size     int64  `json:"size"`
}

// OpenVersions opens (or focuses) the version-history window for a remote,
// files-root-relative path.
func (a *App) OpenVersions(remotePath string) {
	a.versionPath = strings.Trim(remotePath, "/")
	if a.versionsWin != nil {
		bringToFront(a.versionsWin)
		a.emit("versions:target")
		return
	}
	a.versionsWin = a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "versions", Title: brand.Current.Name + " — Version history", Width: 460, Height: 480, URL: "/#versions",
	})
	a.versionsWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { a.versionsWin = nil })
	bringToFront(a.versionsWin)
}

// VersionTarget returns the path the version window is acting on.
func (a *App) VersionTarget() string { return a.versionPath }

// VersionList returns the version history of the version-window's target file.
func (a *App) VersionList() []VersionDTO {
	if a.eng == nil || a.versionPath == "" {
		return nil
	}
	ent, ok, err := a.eng.StatRemote(a.ctx, a.versionPath)
	if err != nil || !ok || ent.FileID == "" {
		return nil
	}
	vs, err := a.eng.Versions(a.ctx, ent.FileID)
	if err != nil {
		slog.Warn("list versions failed", "path", a.versionPath, "err", err)
		return nil
	}
	out := make([]VersionDTO, 0, len(vs))
	for _, v := range vs {
		out = append(out, VersionDTO{Href: v.Href, Modified: v.Modified.Format("2006-01-02 15:04"), Size: v.Size})
	}
	return out
}

// RestoreVersion makes a stored version current. Returns "" on success.
func (a *App) RestoreVersion(href string) string {
	if a.eng == nil {
		return "not signed in"
	}
	if err := a.eng.RestoreVersion(a.ctx, href); err != nil {
		return err.Error()
	}
	notify.Toast("Version restored", filepath.Base(a.versionPath)+" was rolled back", "")
	return ""
}

// --- Trashbin ---

// TrashDTO is a deleted item in the Nextcloud trashbin.
type TrashDTO struct {
	Href             string `json:"href"`
	Name             string `json:"name"`
	OriginalLocation string `json:"originalLocation"`
	DeletedAt        string `json:"deletedAt"`
	Size             int64  `json:"size"`
	IsDir            bool   `json:"isDir"`
}

// TrashList returns the items currently in the trashbin.
func (a *App) TrashList() []TrashDTO {
	if a.eng == nil {
		return nil
	}
	items, err := a.eng.Trash(a.ctx)
	if err != nil {
		slog.Warn("trash list failed", "err", err)
		return nil
	}
	// Newest first, and cap the list so a huge trashbin doesn't choke the UI.
	sort.Slice(items, func(i, j int) bool { return items[i].DeletedAt.After(items[j].DeletedAt) })
	const max = 500
	if len(items) > max {
		items = items[:max]
	}
	out := make([]TrashDTO, 0, len(items))
	for _, t := range items {
		d := ""
		if !t.DeletedAt.IsZero() {
			d = t.DeletedAt.Format("2006-01-02 15:04")
		}
		out = append(out, TrashDTO{
			Href: t.Href, Name: t.Name, OriginalLocation: t.OriginalLocation,
			DeletedAt: d, Size: t.Size, IsDir: t.IsDir,
		})
	}
	return out
}

// RestoreTrash restores a trashed item by href. Returns "" on success.
func (a *App) RestoreTrash(href string) string {
	if a.eng == nil {
		return "not signed in"
	}
	if err := a.eng.RestoreTrash(a.ctx, href); err != nil {
		return err.Error()
	}
	return ""
}

// DeleteTrash permanently deletes a trashed item by href. Returns "" on success.
func (a *App) DeleteTrash(href string) string {
	if a.eng == nil {
		return "not signed in"
	}
	if err := a.eng.DeleteTrash(a.ctx, href); err != nil {
		return err.Error()
	}
	return ""
}

// --- Explorer "Share with Nimbo" integration ---

// argValue extracts the value of "<flag> <value>" or "<flag>=<value>" from argv.
func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, flag+"=") {
			return strings.TrimPrefix(a, flag+"=")
		}
	}
	return ""
}

// dispatchToastActivation routes a clicked toast (or toast button) to an action.
// The activation string is the URL-query we put in the toast's `launch` / button
// `arguments` (see the toast-raising sites). It arrives on a COM RPC thread, so
// all UI work is marshalled to the UI thread via InvokeAsync — mirroring
// onSecondInstance.
func (a *App) dispatchToastActivation(args string) {
	slog.Info("toast activated", "args", args)
	v, err := url.ParseQuery(args)
	if err != nil {
		application.InvokeAsync(func() { a.openStatus("") }) // unparseable → just surface the app
		return
	}
	switch v.Get("action") {
	case "badges":
		// The "enable folder badges?" toast: run the one-UAC registration and
		// report how it went. Not InvokeAsync — the UAC wait must not sit on
		// the UI thread.
		go func() {
			if msg := a.enableBadges(); msg != "" {
				notify.Toast("Folder badges", msg, "")
			}
		}()
	case "conflicts":
		// A "Sync conflict" toast: straight to the choice it is asking for.
		application.InvokeAsync(func() { a.openStatus("conflicts") })
	case "inuse":
		// A "File in use" toast: show WHO has WHAT open, in context.
		application.InvokeAsync(func() { a.openStatus("inuse") })
	case "detached":
		// A "no longer shared with you" toast: the kept copy is waiting for a
		// decision — keep, move out, or delete.
		application.InvokeAsync(func() { a.openStatus("detached") })
	case "explorer-restart":
		// The sync-icons toast after a mode switch: the user consented to the
		// restart by clicking. Off the UI thread — it waits on processes.
		go restartExplorer()
	case "login":
		acct := v.Get("acct") // the account to sign in again; "" = whichever needs it
		application.InvokeAsync(func() { a.showLoginFor(acct) })
	case "update":
		application.InvokeAsync(func() {
			// On success the app restarts; a non-empty return is an error or
			// "already up to date" — surface it (from a toast nobody sees the
			// string ApplyUpdate returns to the Settings UI).
			if msg := a.ApplyUpdate(); msg != "" {
				notify.Toast(brand.Current.Name+" update", msg, "")
			}
		})
	case "notifications":
		application.InvokeAsync(func() { a.openStatus("notifications") })
	case "settings":
		// The "update available" toast's body: open the Settings window on its
		// General tab, where "Check for updates / Update now" and the release
		// notes live. (This used to open the sync-status window on a nonexistent
		// "settings" tab — the wrong menu.) Signed out there are no Settings
		// to open, so show the flyout, whose sign-in card carries the same
		// update controls (GitHub #11).
		application.InvokeAsync(func() {
			if a.NeedsLogin() && a.tray != nil {
				a.tray.ShowWindow()
				return
			}
			a.openSettingsTab("general")
		})
	case "notify": // a Nextcloud notification's Accept/Decline button
		acct := v.Get("acct")
		id, _ := strconv.Atoi(v.Get("id"))
		label := v.Get("label")
		application.InvokeAsync(func() { a.doNotificationActionFor(acct, id, label) })
	default: // "status", the test buttons, empty/unknown → surface the app
		application.InvokeAsync(func() { a.openStatus("") })
	}
}

// onSecondInstance handles a second launch (e.g. from the Explorer context
// menu): it shares or shows versions for the requested path in this instance.
func (a *App) onSecondInstance(args []string) {
	if id := argValue(args, "--app"); id != "" {
		go a.openAppWindow(id) // not InvokeAsync — the app-list fetch mustn't block the UI thread
		return
	}
	if p := argValue(args, "--share"); p != "" {
		application.InvokeAsync(func() { a.shareLocalPath(p) })
		return
	}
	if p := argValue(args, "--versions"); p != "" {
		application.InvokeAsync(func() { a.versionsLocalPath(p) })
		return
	}
	if p := argValue(args, "--keep"); p != "" {
		application.InvokeAsync(func() { a.keepLocalPath(p) })
		return
	}
	if p := argValue(args, "--free"); p != "" {
		application.InvokeAsync(func() { a.freeLocalPath(p) })
		return
	}
	if p := argValue(args, "--sync-first"); p != "" {
		application.InvokeAsync(func() { a.syncFirstLocalPath(p) })
	}
}

// remotePathForLocal maps a local path to its files-root-relative remote path,
// checking on-demand mounts first (in on-demand mode there are no live pairs)
// then live sync pairs. Used by Share / Version history.
func (a *App) remotePathForLocal(localAbs string) (string, bool) {
	c := filepath.Clean(localAbs)
	for dir, m := range a.mounts() {
		rel, err := filepath.Rel(filepath.Clean(dir), c)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		root := strings.Trim(m.remoteRoot, "/")
		switch {
		case rel == ".":
			return root, true
		case root == "":
			return rel, true
		default:
			return root + "/" + rel, true
		}
	}
	if a.eng != nil {
		return a.eng.RemotePathFor(localAbs)
	}
	return "", false
}

// onDemandMountFor returns the mount root containing localAbs, if any.
func (a *App) onDemandMountFor(localAbs string) (string, bool) {
	c := filepath.Clean(localAbs)
	for dir := range a.mounts() {
		rel, err := filepath.Rel(filepath.Clean(dir), c)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			return dir, true
		}
	}
	return "", false
}

func (a *App) warnNotOnDemand(localAbs string) {
	if a.app != nil {
		a.app.Dialog.Warning().
			SetTitle("Not an on-demand item").
			SetMessage(filepath.Base(localAbs) + " isn't inside an on-demand (virtual files) folder.").
			Show()
	}
}

// keepLocalPath pins a file/folder so it's always kept on the device; the
// watcher downloads any online-only content once it hears the attribute
// change or meets the file during reconcile.
func (a *App) keepLocalPath(localAbs string) {
	if localAbs == "" {
		return
	}
	if _, ok := a.onDemandMountFor(localAbs); !ok {
		if !a.mountsReady() { // mounts not ready yet — queue it
			a.pendingKeep = localAbs
			return
		}
		a.warnNotOnDemand(localAbs)
		return
	}
	fi, err := os.Stat(localAbs)
	recurse := err == nil && fi.IsDir()
	if err := cfapi.SetPinState(localAbs, true, recurse); err != nil {
		slog.Warn("keep on device", "path", localAbs, "err", err)
	} else {
		slog.Info("kept on device", "path", localAbs)
	}
}

// freeLocalPath marks a file/folder online-only and drops its local content to
// reclaim disk space (the placeholder stays; it re-downloads on next open).
func (a *App) freeLocalPath(localAbs string) {
	if localAbs == "" {
		return
	}
	if _, ok := a.onDemandMountFor(localAbs); !ok {
		if !a.mountsReady() {
			a.pendingFree = localAbs
			return
		}
		a.warnNotOnDemand(localAbs)
		return
	}
	fi, err := os.Stat(localAbs)
	isDir := err == nil && fi.IsDir()
	_ = cfapi.SetPinState(localAbs, false, isDir)
	if isDir {
		go a.dehydrateTree(localAbs)
	} else if derr := cfapi.Dehydrate(localAbs); derr != nil {
		slog.Debug("dehydrate", "path", localAbs, "err", derr)
	}
	slog.Info("freed up space", "path", localAbs)
}

// dehydrateTree drops local content for every hydrated file under root
// (best-effort; already-online-only files error harmlessly).
func (a *App) dehydrateTree(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		_ = cfapi.Dehydrate(p)
		return nil
	})
}

// versionsLocalPath maps a local file to its remote path and opens the version
// history window. Queued if the engine isn't ready yet.
func (a *App) versionsLocalPath(localAbs string) {
	if localAbs == "" {
		return
	}
	if a.eng == nil {
		a.pendingVersions = localAbs
		return
	}
	remote, ok := a.remotePathForLocal(localAbs)
	if !ok {
		if a.app != nil {
			a.app.Dialog.Warning().
				SetTitle("No version history").
				SetMessage(filepath.Base(localAbs) + " isn't inside a folder synced by " + brand.Current.Name + ".").
				Show()
		}
		return
	}
	a.OpenVersions(remote)
}

// shareLocalPath maps a local file/folder to its remote path and opens the
// share window. If the engine isn't ready yet, the request is queued.
func (a *App) shareLocalPath(localAbs string) {
	if localAbs == "" {
		return
	}
	if a.eng == nil {
		a.pendingShare = localAbs
		return
	}
	remote, ok := a.remotePathForLocal(localAbs)
	if !ok {
		if a.app != nil {
			a.app.Dialog.Warning().
				SetTitle("Can't share").
				SetMessage(filepath.Base(localAbs) + " isn't inside a folder synced by " + brand.Current.Name + ".").
				Show()
		}
		return
	}
	a.OpenShare(remote)
}

// ShellMenuSupported reports whether the Explorer integration is available.
func (a *App) ShellMenuSupported() bool { return shellmenu.Supported() }

// ShellMenuEnabled reports whether the Explorer "Share" entry is registered.
func (a *App) ShellMenuEnabled() bool { return shellmenu.Enabled() }

// SetShellMenu registers or removes the classic Explorer menu entries, and
// remembers the choice so the next launch doesn't put them back.
func (a *App) SetShellMenu(on bool) string {
	var err error
	if on {
		var exe string
		if exe, err = os.Executable(); err == nil {
			err = shellmenu.Register(exe)
		}
	} else {
		err = shellmenu.Unregister()
	}
	if err != nil {
		return err.Error()
	}
	if d, derr := config.Resolve(); derr == nil {
		if serr := d.UpdateSettings(func(s *config.Settings) { s.ShellMenuOff = !on }); serr != nil {
			slog.Warn("could not save the Explorer menu setting", "err", serr)
		}
	}
	return ""
}

// shellMenuTurnedOff reports whether the user turned the classic Explorer
// menu off in Settings.
func shellMenuTurnedOff() bool {
	d, err := config.Resolve()
	if err != nil {
		return false
	}
	s, _ := d.LoadSettings()
	return s.ShellMenuOff
}

func errString(err error) string {
	if err != nil {
		return err.Error()
	}
	return ""
}

// --- Explorer navigation-pane (sidebar) entry ---

// SidebarSupported reports whether the Explorer sidebar entry is available.
func (a *App) SidebarSupported() bool { return shellns.Supported() }

// SidebarEnabled reports whether the OtherSync entry is in the Explorer navigation
// pane.
//
// Answered from our own recorded choice, not the registry: a packaged build
// reads HKCU through the MSIX container, which returns the package's private
// copy rather than the keys Explorer actually uses. With nothing recorded, a
// cloud sync root (on-demand mode) answers "on": Windows puts the root's own
// node in the pane when the root is registered and it stays until we hide it,
// so that is what the user is looking at. Otherwise the registry is consulted
// for an entry left by an older unpackaged build (which is real, and ours).
func (a *App) SidebarEnabled() bool { return a.sidebarWanted() }

func (a *App) sidebarWanted() bool {
	recorded, _, _ := sidebarChoice()
	return sidebarWantedFrom(recorded, len(a.cloudAccounts()) > 0, shellns.Enabled())
}

// sidebarWantedFrom is the rule behind SidebarEnabled: a recorded choice wins;
// otherwise a cloud sync root's node is shown (Windows' default), and without
// one only an entry already in the registry counts.
func sidebarWantedFrom(recorded *bool, cloudRoot, legacyEntry bool) bool {
	if recorded != nil {
		return *recorded
	}
	return cloudRoot || legacyEntry
}

// sidebarChoice returns the recorded preference (nil when never chosen), the
// folder it was applied for and the label our own entry was written with.
func sidebarChoice() (*bool, string, string) {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return s.SidebarEnabled, s.SidebarTarget, s.SidebarName
		}
	}
	return nil, "", ""
}

// sidebarSyncRoot is recorded as the sidebar's target when we deliberately have
// no entry of our own because a cloud sync root supplies one. It can never
// collide with a real folder, so the ordinary "already applied for this folder"
// test still re-registers if the folder later stops being a sync root.
const sidebarSyncRoot = "\x00cloud-sync-root"

// rememberSidebar records the choice (and the folder it was applied for) so the
// next launch knows whether the entry needs rewriting.
func rememberSidebar(on bool, target string) {
	d, err := config.Resolve()
	if err != nil {
		return
	}
	_ = d.UpdateSettings(func(s *config.Settings) {
		s.SidebarEnabled, s.SidebarTarget = &on, target
	})
}

// SetSidebar shows or hides the OtherSync entry in the Explorer navigation pane.
//
// Which entry depends on each account's folder. A cloud sync root (on-demand mode, or a
// live folder with a status root) is given a node by Windows itself when the
// root is registered, and that node is what the user sees: the choice is
// applied to it through its pinned-to-tree flag, and any delegate-folder entry
// of ours is dropped so there is never a second, identical-looking OtherSync beside
// it (#574). Otherwise the entry is our own delegate folder, pointing at the
// default sync location, added or removed as asked.
//
// Until this distinction the toggle only ever touched our own entry, which
// beside a sync root was already stood down, so in on-demand mode it changed
// nothing on screen whichever way it was set (issue #7).
func (a *App) SetSidebar(on bool) string {
	cloud := a.cloudAccounts()
	if err := a.applySidebar(on, cloud); err != nil {
		return err.Error()
	}
	target := ""
	if len(cloud) > 0 {
		target = sidebarSyncRoot
	}
	rememberSidebar(on, target)
	return ""
}

// cloudAccounts lists the accounts whose folder is a cloud sync root, so whose
// sidebar entry is Windows' own. An account that uses virtual files counts
// whether or not it is registered yet: its folder is always mounted as one, so
// asking the registry instead would make this depend on call ordering. So does
// one whose mode can't be read: an entry of ours could end up beside Windows'.
func (a *App) cloudAccounts() map[string]bool {
	out := map[string]bool{}
	d, st, ok := accountsAndDirs()
	if !ok {
		return out
	}
	for _, acc := range st.Accounts {
		mode, err := a.modeOf(acc.ID)
		if err != nil || mode == config.ModeOnDemand || cfapi.ShellSyncRootRegistered(baseDirFromDisk(d, acc.ID)) {
			out[acc.ID] = true
		}
	}
	return out
}

// applySidebar makes every account's entry match on: Windows' own node for the
// accounts in cloud, ours for the others.
//
// Beside a cloud sync root any entry of ours is dropped. With no live account
// the removal is unconditional, NOT behind shellns.Enabled(): that function
// reads the package's private hive inside the MSIX container and so cannot see
// the real entry. Nor is it skipped when a previous launch recorded it as done:
// trusting our own record risks never retrying a removal that silently failed,
// a permanent duplicate, while the cost of retrying is one task run per launch
// (a second or two, waited for).
func (a *App) applySidebar(on bool, cloud map[string]bool) error {
	var err error
	if !on || (len(cloud) > 0 && len(a.wantedSidebarEntries(cloud)) == 0) {
		err = a.removeSidebarEntries()
	} else {
		err = a.applySidebarEntries(cloud)
	}
	if err != nil || len(cloud) == 0 {
		return err
	}
	fallback := ""
	if cloud[a.shownID()] {
		fallback = a.baseDirOf(a.eng)
	}
	// Each account's folder has its own node; an account the user hid stays
	// hidden when the sidebar is turned on.
	return a.pinCloudRoots(fallback, on)
}

// syncSidebar makes the navigation pane match the user's choice for every
// account's folder. Called on startup (after the mounts — see start), after a
// mode switch and after a folder move. Accounts with virtual files and accounts
// with live ones can stand side by side, each kind with its own sort of entry.
//
// Beside a cloud sync root the node is Windows' own, created pinned into the
// pane with every fresh registration (a first mount, a mode switch, a move, a
// sign-in after "start fresh"), so a recorded "off" has to be re-applied here
// or the entry comes back. A plain restart registers the same root again and
// leaves the flag alone (checked on a real machine). Our own entry is dropped
// there regardless — see applySidebar.
//
// For a plain live folder the entry is ours, (re)written when the user has it
// on and the record says it is not yet applied for this folder. That record,
// not the registry, is the test — see SidebarEnabled — and it is also what
// repairs a stale entry: a build that pre-dates it has no SidebarTarget, so the
// first launch rewrites the keys once and fixes whatever an old unpackaged
// install left pointing at a folder that no longer exists.
func (a *App) syncSidebar() {
	if !shellns.Supported() {
		return
	}
	if _, _, ok := accountsAndDirs(); !ok {
		return // can't tell whose entries should be there: change none
	}
	cloud := a.cloudAccounts()
	if len(cloud) == 0 && !a.sidebarWanted() {
		return
	}
	// Never chosen, beside a cloud root: Windows shows its node, and
	// SidebarEnabled says so.
	recorded, _, _ := sidebarChoice()
	on := recorded == nil || *recorded
	if err := a.applySidebar(on, cloud); err != nil {
		slog.Warn("could not apply the sidebar choice to every account's entry", "err", err)
		return // leave the record alone so the next launch retries
	}
	if len(cloud) > 0 {
		rememberSidebar(on, sidebarSyncRoot)
	}
}

// pinCloudRoots shows or hides the node Windows supplies for each mounted
// cloud sync root: shown when the sidebar is on and the root's account is not
// one the user hid. With nothing mounted (a live folder that is a sync root),
// fallback's node is set instead. Returns the first failure.
func (a *App) pinCloudRoots(fallback string, on bool) error {
	hidden := map[string]bool{}
	if _, st, ok := accountsAndDirs(); ok {
		for _, acc := range st.Accounts {
			hidden[acc.ID] = acc.HideSidebar
		}
	}
	mounts := a.mounts()
	if len(mounts) == 0 {
		return pinCloudRoot(fallback, on)
	}
	var first error
	for dir, m := range mounts {
		if err := pinCloudRoot(dir, on && !hidden[m.accountID]); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// pinCloudRoot hides or shows the node Windows supplies for target's cloud
// sync root so that it matches want. The out-of-container round trip is
// skipped when the node already agrees: that key is only ever written outside
// the container (by Windows, or by our task), so unlike our own entry's keys a
// read of it from inside is not shadowed by a private copy. The node can lag
// the registration by a moment, so it is given a short while to appear.
func pinCloudRoot(target string, want bool) error {
	if target == "" {
		return nil
	}
	node := cfapi.ShellSyncRootNamespaceCLSID(target)
	for i := 0; node == "" && i < 8; i++ {
		time.Sleep(250 * time.Millisecond)
		node = cfapi.ShellSyncRootNamespaceCLSID(target)
	}
	if node == "" {
		if want {
			return nil // Windows creates it shown
		}
		slog.Warn("cloud sync root has no navigation-pane node to hide", "dir", target)
		return errors.New("Explorer has no entry for the cloud folder yet, so there is nothing to hide. Try again once the folder shows in Explorer.")
	}
	if pinned, ok := shellns.CloudRootPinned(node); ok && pinned == want {
		return nil
	}
	if err := shellns.SetCloudRootPinned(node, want); err != nil {
		slog.Warn("could not apply the sidebar choice to the cloud folder's entry", "dir", target, "shown", want, "err", err)
		return err
	}
	slog.Info("applied the sidebar choice to the cloud folder's navigation-pane entry", "dir", target, "shown", want)
	return nil
}

// navIconPath writes the embedded app icon to the config dir and returns its
// path. Resolved via config so it lands in the brand's own folder and honours
// the packaged-vs-dev directory split (a hardcoded "nimbo" here used to let a
// dev run write into the packaged app's real config dir).
func navIconPath() (string, error) {
	d, err := config.Resolve()
	if err != nil {
		return "", err
	}
	p := filepath.Join(d.Config, "nimbo.ico")
	if err := os.WriteFile(p, navIconICO, 0o644); err != nil {
		return "", err
	}
	return p, nil
}

// --- Logging ---

// LogPath returns the application log file path.
func (a *App) LogPath() string {
	if d, err := config.Resolve(); err == nil {
		return d.LogFile()
	}
	return ""
}

// TailLog returns the last ~64 KB of the log file for the in-app viewer.
func (a *App) TailLog() string {
	p := a.LogPath()
	if p == "" {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return "(no log yet)"
	}
	defer f.Close()
	const max = 64 << 10
	fi, _ := f.Stat()
	trimmed := false
	if fi != nil && fi.Size() > max {
		_, _ = f.Seek(-max, io.SeekEnd)
		trimmed = true
	}
	b, _ := io.ReadAll(f)
	s := string(b)
	if trimmed { // drop the partial first line left by seeking mid-file
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	// A crash report goes to crash.log, not here: show it too, so Copy
	// carries it (Deck #714).
	if c := crashReportTail(filepath.Join(filepath.Dir(p), "crash.log")); c != "" {
		s += "\n===== crash.log =====\n" + c
	}
	return s
}

// OpenLogFolder reveals the log directory in the file manager.
//
// The path needs de-virtualising first: MSIX filesystem redirection means the
// app WRITES its logs under the package's LocalCache while SEEING the classic
// AppData path — and Explorer, unpackaged, sees only the real (empty or
// absent) classic directory, so the button appeared to do nothing.
func (a *App) OpenLogFolder() {
	if p := a.LogPath(); p != "" {
		openPath(deVirtualizedDir(filepath.Dir(p)))
	}
}

// deVirtualizedDir maps an AppData path to the package-redirected location an
// UNPACKAGED viewer actually finds the files at, when running packaged and the
// redirected directory exists. Everywhere else the path comes back unchanged.
func deVirtualizedDir(dir string) string {
	pfn := packageFamilyName()
	if pfn == "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return dir
	}
	for classic, redirected := range map[string]string{
		filepath.Join(home, "AppData", "Local"):   filepath.Join(home, "AppData", "Local", "Packages", pfn, "LocalCache", "Local"),
		filepath.Join(home, "AppData", "Roaming"): filepath.Join(home, "AppData", "Local", "Packages", pfn, "LocalCache", "Roaming"),
	} {
		rel, rerr := filepath.Rel(classic, dir)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		mapped := filepath.Join(redirected, rel)
		if fi, serr := os.Stat(mapped); serr == nil && fi.IsDir() {
			return mapped
		}
	}
	return dir
}

// OpenLogs opens (or focuses) the in-app log viewer window.
// ReportProblem bundles everything a bug report needs — the log files, a
// diagnostics snapshot, the version, and the (secret-free) settings — into a
// zip in Downloads, reveals it in Explorer, and opens the GitHub new-issue
// page so the user can attach it. Returns "" on success or an error message.
// No data leaves the machine until the user themselves attaches the file.
func (a *App) ReportProblem() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return err.Error()
	}
	out := filepath.Join(home, "Downloads", brand.Current.FileStem()+"-report-"+time.Now().Format("20060102-150405")+".zip")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err.Error()
	}
	f, err := os.Create(out)
	if err != nil {
		return err.Error()
	}
	zw := zip.NewWriter(f)
	add := func(name string, data []byte) {
		w, werr := zw.Create(name)
		if werr == nil {
			_, _ = w.Write(data)
		}
	}
	// Version + environment.
	add("version.txt", []byte(fmt.Sprintf("%s %s\n%s/%s\n", brand.Current.Name, version, runtime.GOOS, runtime.GOARCH)))
	// Diagnostics snapshot (connection health, push state, last sync).
	if b, jerr := json.MarshalIndent(a.Diagnostics(), "", "  "); jerr == nil {
		add("diagnostics.json", b)
	}
	if d, derr := config.Resolve(); derr == nil {
		// Settings hold preferences and paths only — never credentials (those
		// live in the OS keychain).
		if b, rerr := os.ReadFile(filepath.Join(d.Config, "settings.json")); rerr == nil {
			add("settings.json", b)
		}
		// Every file in the logs dir (current + rotated).
		logDir := filepath.Dir(d.LogFile())
		if entries, rerr := os.ReadDir(logDir); rerr == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if b, rerr := os.ReadFile(filepath.Join(logDir, e.Name())); rerr == nil {
					add("logs/"+e.Name(), b)
				}
			}
		}
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err.Error()
	}
	if err := f.Close(); err != nil {
		return err.Error()
	}
	revealPath(out)
	openURL("https://github.com/otherworld-dev/OtherSync/issues/new?template=bug_report.yml")
	return ""
}

func (a *App) OpenLogs() {
	if a.logsWin != nil {
		a.logsWin.Show()
		a.logsWin.Focus()
		return
	}
	a.logsWin = a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "logs", Title: brand.Current.Name + " — Logs", Width: 780, Height: 540, URL: "/#logs",
	})
	a.logsWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { a.logsWin = nil })
}

// Verbose reports whether debug logging is enabled.
func (a *App) Verbose() bool {
	if d, err := config.Resolve(); err == nil {
		if s, e := d.LoadSettings(); e == nil {
			return s.VerboseLog
		}
	}
	return false
}

// SetVerbose turns debug logging on/off (live) and persists the choice.
func (a *App) SetVerbose(on bool) {
	applog.SetVerbose(on)
	slog.Info("log verbosity changed", "verbose", on)
	if d, err := config.Resolve(); err == nil {
		_ = d.UpdateSettings(func(s *config.Settings) {
			s.VerboseLog = on
		})
	}
}

// --- Account & session ---

// AccountDTO describes the signed-in account for the settings UI.
type AccountDTO struct {
	SignedIn bool   `json:"signedIn"`
	User     string `json:"user"`
	Server   string `json:"server"`
	// Local network route (spec 2026-09-13): the saved address as the user
	// typed it, and whether its certificate is pinned. Live route state is on
	// DiagnosticsDTO, which Settings already polls.
	LocalAddress string `json:"localAddress"`
	LocalPinned  bool   `json:"localPinned"`
}

// AccountInfo returns the current account, if signed in.
func (a *App) AccountInfo() AccountDTO {
	if a.eng == nil {
		return AccountDTO{}
	}
	dto := AccountDTO{SignedIn: true, User: a.eng.Account.LoginName, Server: a.eng.Account.ServerURL}
	// Read the store rather than the engine's copy: SaveLocalAddress updates
	// the store without restarting the engine.
	if d, err := config.Resolve(); err == nil {
		if st, err := account.LoadStore(d.AccountsFile()); err == nil {
			if acc, ok := st.Find(a.eng.Account.ID); ok && acc.Local != nil {
				dto.LocalAddress, dto.LocalPinned = acc.Local.Address, acc.Local.Pin != ""
			}
		}
	}
	return dto
}

// AccountEntryDTO is one configured account in the account list.
type AccountEntryDTO struct {
	ID     string `json:"id"`
	User   string `json:"user"`
	Server string `json:"server"`
	Active bool   `json:"active"`
	Status string `json:"status"` // latest engine status line ("" if not running)
	Route  string `json:"route"`  // "local" while syncing over the local network, else "public"
	// Running is true while the account has a running engine; Syncing while
	// that engine is mid-sync. RouteReason says why the route is what it is,
	// LocalAddress/LocalPinned are the saved local network setup (from the
	// store, so they show for an account that isn't running too).
	Running      bool   `json:"running"`
	Syncing      bool   `json:"syncing"`
	RouteReason  string `json:"routeReason"`
	LocalAddress string `json:"localAddress"`
	LocalPinned  bool   `json:"localPinned"`
	// SidebarName is the name the user chose for the account's Explorer
	// sidebar entry ("" = automatic), SidebarAuto the automatic one (the
	// field's placeholder) and SidebarLabel the one actually shown.
	SidebarName  string `json:"sidebarName"`
	SidebarAuto  string `json:"sidebarAuto"`
	SidebarLabel string `json:"sidebarLabel"`
	// SyncMode is the account's file availability, "live" or "ondemand" (""
	// if it couldn't be read). Switching is what is being done about changing
	// it: "" (nothing), "scan", "convert", "revert", "switch" or "finish", with
	// SwitchDone of SwitchTotal files (folders checked, for a scan).
	SyncMode    string `json:"syncMode"`
	Switching   string `json:"switching"`
	SwitchDone  int    `json:"switchDone"`
	SwitchTotal int    `json:"switchTotal"`
	// SidebarShown is whether this account has an entry in the sidebar when
	// the sidebar option is on (the user can hide one account's).
	SidebarShown bool `json:"sidebarShown"`
	// StillVirtual says why an account on live files has a folder that isn't
	// syncing yet because it still holds virtual files ("" = it has none).
	StillVirtual string `json:"stillVirtual"`
	// NotMounted says why an account on virtual files has no folder connected,
	// so that nothing in it syncs or opens ("" = it is connected).
	NotMounted string `json:"notMounted"`
}

// accountEntry builds one account's list entry. The engine-derived fields
// (Running, Syncing, Route, RouteReason) are only filled when eng is that
// account's own running engine; the local address always comes from the store.
func accountEntry(ac account.Account, all []account.Account, defID, status string, eng *agent.Engine) AccountEntryDTO {
	e := AccountEntryDTO{
		ID: ac.ID, User: ac.LoginName, Server: ac.ServerURL,
		Active: ac.ID == defID, Status: status,
		SidebarName: ac.Label, SidebarAuto: autoSidebarLabel(ac, all),
		SidebarLabel: sidebarLabel(ac, all), SidebarShown: !ac.HideSidebar,
	}
	if ac.Local != nil {
		e.LocalAddress, e.LocalPinned = ac.Local.Address, ac.Local.Pin != ""
	}
	if eng != nil && eng.Account.ID == ac.ID {
		e.Running = true
		e.Syncing = eng.Progress().Active
		e.Route, e.RouteReason = eng.Route()
	}
	return e
}

// ListAccounts returns every configured account. All of them sync
// concurrently; Active marks the primary one the windows and flyout show.
func (a *App) ListAccounts() []AccountEntryDTO {
	d, err := config.Resolve()
	if err != nil {
		return nil
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return nil
	}
	def, _ := st.Default()
	a.acctMu.Lock()
	defer a.acctMu.Unlock()
	out := make([]AccountEntryDTO, 0, len(st.Accounts))
	for _, ac := range st.Accounts {
		eng, _ := a.acctEngine(ac.ID) // nil (and an error we don't need) when not running
		e := accountEntry(ac, st.Accounts, def.ID, a.acctStatus[ac.ID], eng)
		e.SyncMode, _ = a.modeOf(ac.ID)
		e.Switching, e.SwitchDone, e.SwitchTotal = a.jobProgress(ac.ID)
		a.sayHeld(&e)
		out = append(out, e)
	}
	return out
}

// sayHeld puts on an account's entry why it isn't syncing, if it is held back.
func (a *App) sayHeld(e *AccountEntryDTO) {
	e.StillVirtual = a.liveHold(e.ID)
	e.NotMounted = a.notMounted(e.ID)
	if e.Status == "Up to date" {
		if held := a.heldStatus(e.ID); held != "" {
			e.Status = held
		}
	}
}

// SwitchAccount makes the given account the primary one — the account the
// windows, flyout and folder settings show. ALL configured accounts keep
// syncing regardless (the previous primary continues as a background
// secondary); each keeps its own sync folders, state database, and caches.
func (a *App) SwitchAccount(id string) string {
	// It restarts every account, which would cut a change of files short.
	if msg := a.switchUnderWay(""); msg != "" {
		return msg
	}
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return err.Error()
	}
	if cur, ok := st.Default(); ok && cur.ID == id {
		return "" // already active
	}
	// Turned down by its server: showing it would fail the same way, so ask it
	// to sign in again instead (that shows it once it has).
	if a.isAuthLost(id) {
		a.setShowOnSignIn(id)
		application.InvokeAsync(func() { a.showLoginFor(id) })
		return ""
	}
	// An account whose app password is gone from the keychain can't be shown
	// until it signs in again, so ask for that and change nothing yet: the
	// sign-in makes it the active account itself (account.Complete, then
	// BeginLogin restarts the engine), and cancelling it must leave the
	// current account shown and syncing.
	if _, err := account.LoadSecret(id); err != nil {
		a.setShowOnSignIn(id)
		application.InvokeAsync(func() { a.showLoginFor(id) })
		return ""
	}
	if err := account.Update(d.AccountsFile(), func(s *account.Store) error { return s.SetDefault(id) }); err != nil {
		return err.Error()
	}
	a.setShowOnSignIn("") // chosen now: an earlier wish to show another account is gone
	a.disconnectAllOnDemand()
	a.stopEngine()
	a.start(a.ctx)
	if a.eng == nil {
		return "couldn't start syncing for that account — check its sign-in"
	}
	a.emit("account")
	a.rebuildTrayMenu()
	return ""
}

// AddAccount opens the sign-in window to connect another Nextcloud account.
// The new account is shown while its setup runs, then the account that was
// shown before comes back (returnAfterSetup): adding one keeps the main one.
func (a *App) AddAccount() { a.showLoginFor("") }

// RemoveAccount disconnects a NON-active account and clears its sync setup and
// local sync state (local files are kept). Signing out the active account is
// SignOut's job — it handles the engine teardown and next-account handover.
func (a *App) RemoveAccount(id string) string {
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return err.Error()
	}
	if msg := removeAccountRefusal(st, a.shownID(), id); msg != "" {
		return msg
	}
	return a.SignOut(id, true)
}

// shownID is the shown engine's account id, "" when nothing is shown.
func (a *App) shownID() string {
	if a.eng == nil {
		return ""
	}
	return a.eng.Account.ID
}

// removeAccountRefusal says why RemoveAccount may not remove id, "" if it may.
// It takes only an account that is configured and is neither the default nor
// the shown one; an empty id never means "the shown account" here.
func removeAccountRefusal(st *account.Store, shownID, id string) string {
	if id == "" {
		return "no such account"
	}
	if _, ok := st.Find(id); !ok {
		return "no such account"
	}
	if cur, ok := st.Default(); (ok && cur.ID == id) || id == shownID {
		return "that account is active — use Sign out instead"
	}
	return ""
}

// signOutRoute decides which account a sign-out acts on. acct "" means the
// shown account (the store default when nothing is shown). shown reports
// whether target takes the full teardown (stop the shown engine, hand over to
// the next account); otherwise target is signed out on its own. The default
// account goes the shown way only when it is the shown one or nothing is
// shown: while another account's engine is shown, stopping that engine would
// act on the wrong account. errMsg is set when nothing may happen.
func signOutRoute(st *account.Store, shownID, acct string) (target string, shown bool, errMsg string) {
	if acct == "" {
		if shownID != "" {
			return shownID, true, ""
		}
		if cur, ok := st.Default(); ok {
			return cur.ID, true, ""
		}
		return "", true, ""
	}
	if _, ok := st.Find(acct); !ok {
		return "", false, "no such account"
	}
	if acct == shownID {
		return acct, true, ""
	}
	if cur, ok := st.Default(); ok && cur.ID == acct && shownID == "" {
		return acct, true, ""
	}
	return acct, false, ""
}

// signOutOther signs out an account that is not the shown one: it never
// touches the shown account's engine, mounts or data.
func (a *App) signOutOther(d config.Dirs, id string, clearData bool) string {
	a.cancelJob(id, jobScan)
	// Its sync state would be cleared from under a running engine.
	if id == a.shownID() {
		return "that account is shown — it can't be signed out on its own"
	}
	if !a.stopFinish(id) {
		return msgStillFinishing
	}
	// Its virtual-files root goes with it: left registered, it stays in the
	// Explorer sidebar pointing at a folder nothing syncs (GitHub #10).
	a.unmountOnDemandFor(id)
	a.unregisterRecordedRoot(id) // and one it had recorded but wasn't mounting
	a.stopSecondary(id)          // stop its background sync before removing its data
	a.acctMu.Lock()
	delete(a.acctStatus, id)
	a.acctMu.Unlock()
	if err := forgetAccountFiles(d, id, a.shownID(), clearData, account.DeleteSecret, func(ad config.Dirs, acct string) {
		a.stopSecondary(acct) // started again before it left the store (startSecondaries)
		a.clearSyncData(ad, acct)
	}); err != nil {
		return err.Error()
	}
	a.stopSecondary(id)
	// Folders held back because the removed account used them too can sync
	// again: re-ask the gate now rather than at the next start.
	a.regateAll()
	a.emit("account")
	return ""
}

// forgetAccountFiles drops an account's keychain secret and store entry, and
// its sync setup and local sync database only when clearData is set. The
// secret deleter and the data clearer are injected so tests stay off the real
// keychain.
//
// shownID is the account on screen ("" = none). When the store default is the
// one going, which only happens while a switch or a sign-in is under way, the
// shown account becomes the default in the same write. Left blank, the default
// falls back to the first account in the file, so the next launch could open
// on another one.
func forgetAccountFiles(d config.Dirs, id, shownID string, clearData bool, deleteSecret func(string) error, clear func(config.Dirs, string)) error {
	_ = deleteSecret(id)
	if err := account.Update(d.AccountsFile(), func(s *account.Store) error {
		wasDefault := s.DefaultID == id
		s.Remove(id)
		if wasDefault && shownID != "" {
			_ = s.SetDefault(shownID) // no longer configured: the usual fallback stands
		}
		return nil
	}); err != nil {
		return err
	}
	if clearData {
		clear(d.WithAccount(id), id)
	}
	return nil
}

// SignOut forgets the account (store + keychain), tears down syncing and any
// on-demand mount, closes the signed-in windows, and shows the sign-in window —
// a clean reset to the not-signed-in state. Local files are left untouched.
// (A full process restart is unreliable for a packaged app: the OS job object
// kills any relauncher when we exit, so we reset in place instead.)
// SignOut disconnects the account. With clearData false it's a temporary
// sign-out — the synced-folder setup and local sync database are kept for a
// quick re-login. With clearData true they're wiped too, for a clean reset (and
// so a fresh login can't mistake a since-deleted local folder for user deletions
// and propagate them to the server). UI preferences are kept either way.
//
// acct names the account to sign out; "" or the shown account's id signs out
// the shown account as described above (see signOutRoute). Any other
// configured account is disconnected on its own, leaving the shown account's
// syncing untouched.
func (a *App) SignOut(acct string, clearData bool) string {
	if !a.policyNow().AllowSignOut {
		return "Sign out is disabled by your organisation's policy."
	}
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return err.Error()
	}
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	target, shown, msg := signOutRoute(st, a.shownID(), acct)
	if msg != "" {
		return msg
	}
	// Signing out the shown account restarts the others too.
	busy := target
	if shown {
		busy = ""
	}
	if msg := a.switchUnderWay(busy); msg != "" {
		return msg
	}
	if !shown {
		return a.signOutOther(d, target, clearData)
	}
	if !a.stopFinish(target) {
		return msgStillFinishing
	}
	// Unmount only the account signing out; the others keep their roots
	// registered (unmounting them too flattened their folders, GitHub #11).
	if target != "" {
		a.unmountOnDemandFor(target)
	}
	a.disconnectAllOnDemand()
	a.stopEngine()
	// Normally a no-op: stopEngine has just stopped the background accounts
	// too. But a switch finishing since the route was chosen can have made the
	// target one of them again, and its data is about to be removed.
	if target != "" {
		a.stopSecondary(target)
	}
	a.setShowOnSignIn("")
	moreAccounts := false
	// Remove the account resolved above by its id, not whatever is the default
	// by now: a switch in between would otherwise sign out the wrong account.
	_ = account.Update(d.AccountsFile(), func(st *account.Store) error {
		if _, ok := st.Find(target); ok {
			_ = account.DeleteSecret(target)
			st.Remove(target)
		}
		moreAccounts = len(st.Accounts) > 0
		return nil
	})
	if target != "" {
		a.stopSecondary(target) // again, now that nothing can start it any more
		// Its root, if its engine wasn't running to unmount it above.
		a.unregisterRecordedRoot(target)
		if clearData {
			a.clearSyncData(d.WithAccount(target), target)
		}
	}
	// No account left: the live-mode sidebar entry has nothing to point at.
	if !moreAccounts {
		if err := a.removeSidebarEntries(); err != nil {
			slog.Warn("could not remove the sidebar entry after signing out", "err", err)
		}
	}
	// Another account is configured: hand over to it instead of signing out of
	// the app entirely (its own pairs/state/caches take effect with the engine).
	if moreAccounts {
		a.start(a.ctx)
		if a.eng != nil {
			a.emit("account")
			a.rebuildTrayMenu()
			return ""
		}
	}
	a.setStatus("Signed out")
	// Close any signed-in windows so only the login window remains.
	for _, w := range []**application.WebviewWindow{&a.statusWin, &a.settingsWin, &a.shareWin, &a.versionsWin, &a.logsWin} {
		if *w != nil {
			(*w).Close()
			*w = nil
		}
	}
	a.rebuildTrayMenu()
	a.showLogin()
	return ""
}

// LocalTestDTO is the outcome of TestLocalAddress. Result is one of "ok",
// "invalid", "unreachable", "not-https", "not-nextcloud", "untrusted",
// "different-server", "error"; Message is user-facing. The certificate fields
// are filled for "untrusted" (the trust dialog) and "ok". Address is the
// canonical form of what was typed — Save stores that.
type LocalTestDTO struct {
	Result      string `json:"result"`
	Message     string `json:"message"`
	Fingerprint string `json:"fingerprint"`
	Subject     string `json:"subject"`
	Issuer      string `json:"issuer"`
	Expires     string `json:"expires"`
	Address     string `json:"address"`
}

// testLocalAddress runs the whole setup check for eng's account: validate,
// bare TLS handshake (no request, no credentials), then the same-server
// comparison. The second value is the route to store, non-nil only on "ok".
func (a *App) testLocalAddress(ctx context.Context, eng *agent.Engine, addr, pin string) (LocalTestDTO, *account.LocalRoute) {
	if eng == nil {
		return LocalTestDTO{Result: "error", Message: "Not signed in."}, nil
	}
	u, err := url.Parse(eng.Account.ServerURL)
	if err != nil || u.Scheme != "https" {
		return LocalTestDTO{Result: "error", Message: "A local network address needs an https:// account."}, nil
	}
	canon, err := account.ParseLocalAddress(addr, u.Hostname())
	if err != nil {
		return LocalTestDTO{Result: "invalid", Message: err.Error()}, nil
	}
	dial := canon
	if _, _, e := net.SplitHostPort(canon); e != nil {
		port := u.Port()
		if port == "" {
			port = "443"
		}
		dial = canon + ":" + port
	}
	p, err := transport.ProbeTLS(ctx, dial, u.Hostname(), pin)
	if err != nil {
		return LocalTestDTO{Result: "unreachable", Address: canon, Message: "Nothing answered at " + canon + " (" + err.Error() + ")."}, nil
	}
	dto := LocalTestDTO{Address: canon, Fingerprint: p.Fingerprint, Subject: p.Subject, Issuer: p.Issuer}
	if !p.NotAfter.IsZero() {
		dto.Expires = p.NotAfter.Format("2006-01-02")
	}
	switch {
	case p.PlainHTTP:
		dto.Result = "not-https"
		dto.Message = "This address doesn't use HTTPS. " + brand.Current.Name + " needs HTTPS here too; a self-signed certificate is fine. If Nextcloud sits behind a reverse proxy, use the proxy's address, not the Nextcloud machine's."
		return dto, nil
	case !p.Verified && !p.Pinned:
		// Before anyone is asked to trust this certificate, check that a
		// Nextcloud is even answering there. status.php is public, so this
		// sends no credentials, and the connection is pinned to the leaf just
		// seen so nothing else can answer. The common mistake is a wrong LAN
		// host — a router or NAS admin page with its own certificate — and it
		// used to draw the trust dialog. This is a wrong-host guard, not a
		// security check: an impostor faking status.php is still caught by
		// the oc:id comparison after Trust.
		nc, nerr := transport.ProbeNextcloud(ctx, eng.Account.ServerURL, dial, p.Fingerprint)
		if nerr != nil || !nc.Nextcloud {
			detail := nc.Detail
			if nerr != nil {
				detail = nerr.Error()
			}
			dto.Result = "not-nextcloud"
			dto.Message = "Nothing at " + canon + " answers as a Nextcloud server (" + detail + "). Check the address — the certificate there is for " + p.Subject + "."
			return dto, nil
		}
		dto.Result = "untrusted"
		dto.Message = "Windows doesn't trust this certificate for " + u.Hostname() + " (" + p.VerifyError + "). It answers as " + nc.Product + " " + nc.Version + ". If it's your own server's certificate, you can trust exactly this one."
		return dto, nil
	}
	usePin := ""
	if !p.Verified {
		usePin = strings.ToLower(pin) // pinned only when the store can't verify it: a verified cert survives rotation, a pin doesn't
	}
	rootID, err := eng.CheckLocalRoute(ctx, dial, usePin)
	switch {
	case errors.Is(err, agent.ErrDifferentServer):
		dto.Result, dto.Message = "different-server", err.Error()
		return dto, nil
	case err != nil:
		dto.Result, dto.Message = "error", err.Error()
		return dto, nil
	}
	dto.Result = "ok"
	if p.Verified {
		dto.Message = "Same server; the certificate is trusted."
	} else {
		dto.Message = "Same server; this certificate will be pinned."
	}
	return dto, &account.LocalRoute{Address: canon, Pin: usePin, RootID: rootID}
}

// TestLocalAddress checks a candidate local network address for an account
// (acct "" = the shown one) without saving anything. pin is "" or a SHA-256
// fingerprint the user chose to trust from a previous "untrusted" result.
func (a *App) TestLocalAddress(acct, addr, pin string) LocalTestDTO {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return LocalTestDTO{Result: "error", Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
	defer cancel()
	dto, _ := a.testLocalAddress(ctx, eng, addr, pin)
	return dto
}

// SaveLocalAddress re-runs the check in Go (never trusting what the frontend
// passes back), stores the route on an account (acct "" = the shown one) and
// applies it to that account's running engine. An empty addr removes the
// route. Returns "" or a user-facing error.
func (a *App) SaveLocalAddress(acct, addr, pin string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	d, err := config.Resolve()
	if err != nil {
		return err.Error()
	}
	st, err := account.LoadStore(d.AccountsFile())
	if err != nil {
		return err.Error()
	}
	if _, ok := st.Find(eng.Account.ID); !ok {
		return "Account not found."
	}
	ctx, cancel := context.WithTimeout(a.ctx, 25*time.Second)
	defer cancel()
	if strings.TrimSpace(addr) == "" {
		if err := setLocalRoute(d.AccountsFile(), eng.Account.ID, nil); err != nil {
			return err.Error()
		}
		if err := eng.ApplyLocalRoute(ctx, nil); err != nil {
			return err.Error()
		}
		a.emit("account") // the Settings page shows the change at once
		return ""
	}
	dto, lr := a.testLocalAddress(ctx, eng, addr, pin)
	if lr == nil {
		return dto.Message
	}
	if err := setLocalRoute(d.AccountsFile(), eng.Account.ID, lr); err != nil {
		return err.Error()
	}
	if err := eng.ApplyLocalRoute(ctx, lr); err != nil {
		return err.Error()
	}
	a.emit("account")
	return ""
}

// setLocalRoute records lr as the account's local network route (nil clears
// it) and nothing else. The address test before it can run for 25 seconds, so
// a copy of the store loaded ahead of the test is stale by the time it would
// be saved: an account signed in meanwhile would vanish with it.
func setLocalRoute(path, id string, lr *account.LocalRoute) error {
	return account.Update(path, func(st *account.Store) error {
		acc, ok := st.Find(id)
		if !ok {
			return fmt.Errorf("account %s is no longer configured", id)
		}
		acc.Local = lr
		st.Upsert(acc)
		return nil
	})
}

// removeWhenFree deletes a file, trying again until the deadline while
// something still has it open. One that isn't there is fine.
func removeWhenFree(path string, deadline time.Time) error {
	for {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// clearSyncData removes this device's sync setup (the pair list) and local sync
// database (the per-account baseline + clone state) plus the on-demand etag
// cache, so a later login starts clean. UI preferences (settings.json) are kept.
func (a *App) clearSyncData(d config.Dirs, accountID string) {
	// d must be account-bound (WithAccount): only the scoped files are removed.
	// Legacy unscoped files need no handling here — engine start migrates them
	// to the active account's scoped names before any UI action can reach this,
	// and deleting them blind could destroy ANOTHER account's unmigrated setup.
	// The backup config goes with the pair list it is keyed to. Left behind, a
	// later sign-in inherits PairKeys that match nothing — and a folder recreated
	// with the same local and remote paths would silently come back one-way, so
	// the user's edits would stop reaching the server with nothing to explain it.
	// It deliberately does NOT touch any .nimbo-attic folder: those sit inside the
	// user's own directories and hold their files, exactly like the synced files
	// this function also leaves in place.
	paths := []string{
		d.PairsFile(),
		d.VFSETagsFile(),
		d.VFSFileIDsFile(),
		d.VFSMountRootsFile(),
		d.GuardStateFile(),
		d.AccountStateFile(), // the account folder and its parked pairs
	}
	if accountID != "" {
		db := d.StateDB(accountID)
		paths = append(paths, db, db+"-wal", db+"-shm")
	}
	// The account's engine was only told to stop: Windows refuses to delete the
	// database until its last pass has ended and closed it. A baseline left
	// behind makes a later sign-in take missing files for deletions.
	deadline := time.Now().Add(stopFoldersTimeout)
	left := ""
	for _, p := range paths {
		if err := removeWhenFree(p, deadline); err != nil {
			slog.Warn("clear sync data", "path", p, "err", err)
			left = p
		}
	}
	if left != "" {
		a.toastAccount("Some of the signed-out account's old sync data couldn't be removed. Quit " + brand.Current.Name + " and delete " + left + " before you sign in to that account again.")
		return
	}
	slog.Info("cleared local sync data on sign-out")
}

// onAuthLost is invoked by the engine when the server rejects our credentials:
// stop the failing engine and prompt re-authentication (the account is kept so
// the user just signs in again to the same server).
//
// The shown account is the one that failed. When another account can still
// sign in, it becomes the shown one and everything else keeps syncing, the way
// a background account losing its sign-in only ever stopped itself. Before
// GitHub #20 this stopped every account and the app read as signed out until
// the one account signed in again.
//
// eng is the engine that was turned down, nil when one couldn't start for it.
// Called on that engine's own goroutine or with engineMu held, so the work is
// done on another: it waits for whatever is being restarted or switched, then
// looks again. Stopping things in the middle of another account's switch left
// two engines on one account.
func (a *App) onAuthLost(eng *agent.Engine) { go a.shownTurnedDown(eng) }

func (a *App) shownTurnedDown(eng *agent.Engine) {
	lost, next, ok := a.replaceShown(eng)
	if !ok {
		return
	}
	if next.ID != "" {
		slog.Warn("shown account can't sign in; showing another", "account", lost.LoginName, "now", next.LoginName)
		notify.RaiseActionable("Sign in required", lost.Address()+" needs signing in again. Your other accounts carry on syncing.",
			signInArgs(lost.ID), []notify.ToastButton{{Label: "Sign in", Args: signInArgs(lost.ID)}})
		a.emit("account")
	} else {
		a.setStatus("Sign in again")
		notify.RaiseActionable("Sign in required", brand.Current.Name+" couldn't authenticate — please sign in again.", "action=login",
			[]notify.ToastButton{{Label: "Sign in", Args: "action=login"}})
	}
	a.rebuildTrayMenu()
	application.InvokeAsync(func() { a.showLoginFor(lost.ID) })
}

// replaceShown stops everything because the shown account was turned down, and
// starts again with another account shown if one can still sign in (next, else
// zero: nothing runs until a sign-in). ok is false when eng isn't the shown
// engine any more: the one running now finds out for itself.
func (a *App) replaceShown(eng *agent.Engine) (lost, next account.Account, ok bool) {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if a.eng != eng || a.closing.Load() {
		return lost, next, false
	}
	if eng != nil {
		lost = eng.Account
	} else {
		lost, _ = defaultAccount()
	}
	a.disconnectAllOnDemand()
	a.stopEngine()
	if lost.ID != "" {
		a.markAuthLost(lost.ID)
		if fallback, found := a.fallbackAccount(); found {
			d, err := config.Resolve()
			if err == nil {
				err = account.Update(d.AccountsFile(), func(s *account.Store) error { return s.SetDefault(fallback.ID) })
			}
			if err == nil {
				a.setShowOnSignIn(lost.ID)
				a.steps().start()
				return lost, fallback, true
			}
			// Starting now would bind to the account that just failed again.
			slog.Warn("could not show another account", "err", err)
		}
	}
	a.authLost.Store(true) // before the status event: the flyout re-checks NeedsLogin on it
	return lost, next, true
}

// stopEngine cancels the running engines — primary and secondaries — and
// clears the per-account on-demand stores, so a different account can't
// inherit them.
func (a *App) stopEngine() {
	a.stopSecondaries()
	a.stopShown()
}

// stopShown cancels the shown account's engine only; the background ones carry
// on.
func (a *App) stopShown() {
	if a.engCancel != nil {
		a.engCancel()
		a.engCancel = nil
	}
	a.eng = nil
	a.etags = nil
	a.fileids = nil
	a.mountroots = nil
}

// showLogin opens (or focuses) the sign-in window.
func (a *App) showLogin() {
	if a.loginWin != nil {
		a.raiseLogin()
		return
	}
	// Created on top: opened by a password the server turned down, OtherSync is
	// rarely the foreground app, and Windows then puts a new window behind the
	// one in use rather than let it take focus (GitHub #20 testing). It drops
	// back to an ordinary window a moment later, staying in front.
	w := a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "login", Title: brand.Current.Name + " — Sign in", Width: 440, Height: 400, URL: "/#login",
		AlwaysOnTop: true,
	})
	a.loginWin = w
	go func() {
		time.Sleep(2 * time.Second)
		w.SetAlwaysOnTop(false)
	}()
	// Closing the window abandons any in-flight browser login — stop polling so
	// the goroutine doesn't leak (an unapproved flow polls 404 forever).
	a.loginWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
		a.cancelLoginPoll()
		a.loginWin = nil
		a.setSignInFor("")
		a.setupClosed()
	})
}

// afterStart runs fn once the Wails main loop is up. onAuthLost goes through
// InvokeAsync, which panics before app.Run (the VM crash of 2026-08-21), and
// the launch-time engine start runs on a goroutine that can beat Run to it.
func (a *App) afterStart(fn func()) {
	if a.started == nil {
		fn()
		return
	}
	go func() {
		<-a.started
		fn()
	}()
}

// cancelLoginPoll stops any in-flight login-flow poll.
func (a *App) cancelLoginPoll() {
	a.loginMu.Lock()
	cancel := a.loginCancel
	a.loginCancel = nil
	a.loginMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// --- Login (first run) ---

// NeedsLogin reports whether the app is waiting for the user to sign in: no
// engine is running and there is no usable account — none configured (first
// run, or the last one signed out), its app password gone from the keychain,
// or the server turned the credentials down. A server that is only
// unreachable is not this: that one retries by itself.
func (a *App) NeedsLogin() bool {
	if a.eng != nil {
		return false
	}
	return a.authLost.Load() || !hasAccount()
}

// BeginLogin starts Login Flow v2: it opens the browser and polls in the
// background, emitting "login:done" or "login:error". Returns the login URL (or
// an "error: …" string if it couldn't start).
func (a *App) BeginLogin(server string) string {
	// A managed deployment can pin the server: ignore whatever was typed and
	// sign in to the admin-specified one, so staff can't connect OtherSync to a
	// personal Nextcloud.
	if p := a.policyNow(); p.LockServer && p.ServerURL != "" {
		server = p.ServerURL
	}
	flow, err := account.InitLogin(a.ctx, normalizeServer(server))
	if err != nil {
		return "error: " + err.Error()
	}
	// A fresh attempt supersedes any previous one (the user re-typed / retried);
	// give this poll its own cancellable, time-bounded context. An abandoned
	// Nextcloud login flow polls 404 indefinitely, so without a deadline the
	// window would wait forever — hence the timeout backstop plus cancel-on-close
	// and the frontend Cancel button.
	a.cancelLoginPoll()
	// 20 minutes: as long as Nextcloud keeps a login flow open. Ten cut off a
	// slow sign-in on the VM (GitHub #20 testing).
	lctx, lcancel := context.WithTimeout(a.ctx, 20*time.Minute)
	a.loginMu.Lock()
	a.loginCancel = lcancel
	a.loginMu.Unlock()

	// The account the window asked for, fixed now: the grant must be for it.
	want := a.SignInTarget()
	openURL(flow.LoginURL)
	a.loginStepAside()
	go func() {
		defer lcancel()
		creds, perr := flow.Poll(lctx)
		if perr != nil {
			switch {
			case errors.Is(lctx.Err(), context.Canceled):
				return // superseded by a newer attempt or the window closed — stay silent
			case errors.Is(lctx.Err(), context.DeadlineExceeded):
				a.loginFailed("timed out waiting for browser sign-in — please try again")
			default:
				a.loginFailed(perr.Error())
			}
			return
		}
		again, cerr := a.completeSignIn(creds, want)
		if cerr != nil {
			a.loginFailed(cerr.Error())
			return
		}
		// true = an account signing in again: the window closes instead of
		// going on to setup.
		a.app.Event.Emit("login:done", again)
		a.emit("account")
	}()
	return flow.LoginURL
}

// CloseLogin closes the sign-in window.
func (a *App) CloseLogin() {
	if a.loginWin != nil {
		a.loginWin.Close()
		a.loginWin = nil
	}
	a.setupClosed()
}

// setupClosed ends the shown account's setup when the sign-in window goes. A
// setup that was skipped or closed without choosing a folder gets the default
// one, mounted now rather than before setup asked, which keeps what skipping
// did before (GitHub #11). A completed setup has already ended, and a folder
// chosen but not yet switched to (an adopt still to confirm) is left alone.
func (a *App) setupClosed() {
	eng := a.eng
	if eng == nil || !a.endSetup(eng.Account.ID) {
		return
	}
	// Closed while asking whether to keep a folder's files: that folder was
	// never chosen.
	a.restoreSetupFolder(eng)
	if mode, err := a.modeOf(eng.Account.ID); err != nil || mode != config.ModeOnDemand || eng.StoredBaseDir() != "" {
		a.emit("setup:done")
		go func() {
			a.syncSidebar()
			a.returnAfterSetup(eng.Account.ID)
		}()
		return
	}
	slog.Info("setup closed without choosing a folder; using the default", "account", eng.Account.LoginName)
	go func() {
		a.engineMu.Lock()
		if a.isShown(eng) {
			a.mountAccountOnDemand()
		}
		a.engineMu.Unlock()
		a.syncSidebar()
		a.emit("setup:done")
		a.returnAfterSetup(eng.Account.ID)
	}()
}

// --- First-run setup (mirrors the official client's final "Add account" step) ---

// SetupInfo seeds the post-login configuration screen.
type SetupInfo struct {
	User            string `json:"user"`
	Server          string `json:"server"`
	DefaultDir      string `json:"defaultDir"`
	AccountBytes    int64  `json:"accountBytes"` // used space on the server ("everything" size)
	FreeBytes       int64  `json:"freeBytes"`    // free space on the chosen local volume
	OnDemandSupport bool   `json:"onDemandSupport"`
}

// GetSetupInfo returns account + storage details for the setup screen.
func (a *App) GetSetupInfo() SetupInfo {
	si := SetupInfo{DefaultDir: a.baseDirOf(a.eng), OnDemandSupport: cfapi.Supported()}
	if a.eng != nil {
		si.User = a.eng.Account.LoginName
		si.Server = a.eng.Account.ServerURL
		if q, err := a.eng.Quota(a.ctx); err == nil {
			si.AccountBytes = q.Used
		}
	}
	si.FreeBytes = int64(diskFree(si.DefaultDir))
	return si
}

// FreeSpace reports the free bytes on the volume holding dir (for live updates
// as the user picks a different folder).
func (a *App) FreeSpace(dir string) int64 { return int64(diskFree(dir)) }

// EnterSetup resizes the sign-in window to fit the configuration screen.
func (a *App) EnterSetup() {
	a.raiseLogin() // it stepped aside for the browser; setup needs it back
	if a.loginWin != nil {
		a.loginWin.SetSize(560, 640)
		a.loginWin.Center()
	}
}

// CompleteSetup applies the chosen initial-sync option for the whole account
// into localDir, then finishes onboarding. mode is one of:
//
//	"everything" — classic two-way sync of the entire account; may be
//	               "everything:" + a JSON array of folders to download first
//	"choose"     — set the base dir only; the caller opens Sync settings to pick
//	"ondemand"   — virtual files (Cloud Files placeholders, download on open)
//
// Returns "" on success or an error message for the UI.
func (a *App) CompleteSetup(localDir, mode string) string {
	if a.eng == nil {
		return "not signed in"
	}
	// Captured first: a successful setup restarts the engine under the mode.
	id := a.eng.Account.ID
	msg := a.completeSetup(localDir, mode)
	if msg == "" {
		a.endSetup(id)
		a.emit("setup:done")
		// Its folder is chosen now, so it can have its sidebar entry; then the
		// account that was shown before it was added is shown again.
		go func() {
			a.syncSidebar()
			a.returnAfterSetup(id)
		}()
	}
	return msg
}

func (a *App) completeSetup(localDir, mode string) string {
	if localDir == "" {
		return "choose a local folder"
	}
	if msg := a.folderClashFor(localDir); msg != "" {
		return msg
	}
	// Before anything is recorded: the switch below would refuse too.
	if msg := a.switchUnderWay(""); msg != "" {
		return msg
	}
	// Everything here is about the account being set up and no other: the
	// file availability chosen is its own.
	id := a.eng.Account.ID
	mode, first := parseSetupMode(mode)
	switch mode {
	case "everything":
		if msg := a.SetSyncMode("live"); msg != "" {
			return msg
		}
		_ = a.eng.SetBaseDir(localDir)
		return a.addSyncPair(a.eng, localDir, "", first)
	case "choose":
		_ = a.eng.SetBaseDir(localDir)
		return a.SetSyncMode("live")
	case "ondemand":
		if !cfapi.Supported() {
			return "virtual files aren't supported on this system"
		}
		// The account folder becomes the single whole-account virtual-files
		// mount; SetSyncMode("ondemand") mounts it. The scan below reads it
		// from the account, so it is recorded now, and put back if setup ends
		// without the switch.
		prev := setupFolder{baseDir: a.eng.StoredBaseDir(), root: a.eng.OnDemandRoot()}
		if err := a.eng.ChooseFolder(localDir); err != nil {
			return err.Error()
		}
		a.holdSetupFolder(a.eng.Account.ID, prev)
		// A folder that already holds files (e.g. the official client's old
		// sync folder) gets the adopt flow here too, not just in Settings: the
		// summary JSON goes back to the setup UI, which shows the same confirm
		// dialog and then calls SetSyncMode("ondemand-adopt"). JSON is
		// distinguishable from this method's plain error strings by its shape.
		raw := a.scanAdopt(id)
		var sum adoptSummary
		if json.Unmarshal([]byte(raw), &sum) == nil {
			if sum.Error != "" && !folderEmpty(localDir) {
				a.restoreSetupFolder(a.eng)
				return sum.Error
			}
			if sum.Keep+sum.Conflict+sum.Upload+sum.Replace > 0 {
				return raw // the folder stays provisional until this is answered
			}
		}
		a.takePendingAdopt(id)
		a.takeSetupFolder(id) // switching now: the folder is chosen
		return a.SetSyncMode("ondemand")
	default:
		return "unknown setup mode"
	}
}

func normalizeServer(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	return strings.TrimRight(s, "/")
}

// --- Sync settings window ---

// OpenSettings opens (or focuses) the sync-settings window on its default tab.
// Kept as-is (a bound method) so the frontend bindings don't need regenerating.
func (a *App) OpenSettings() { a.openSettingsTab("") }

// accountTab is the settings tab of one account's page, followed by its ID.
const accountTab = "account:"

// openSettingsTab opens (or focuses) the settings window on a specific page
// ("sync" | "exclusions" | "appearance" | "general" | "account:<id>"; "" = the
// shown account).
// Internal, NOT a binding — the tab reaches the frontend via the URL-hash query
// on first open and a "settings-tab" event when the window is already open, so
// no new App method (and no risky bindings regen) is needed.
func (a *App) openSettingsTab(tab string) {
	if a.settingsWin != nil {
		a.settingsWin.Show()
		a.settingsWin.Focus()
		if tab != "" && a.app != nil {
			a.app.Event.Emit("settings-tab", tab)
		}
		return
	}
	url := "/#settings"
	if tab != "" {
		url += settingsQuery(tab)
	}
	a.settingsWin = a.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "settings", Title: brand.Current.Name + " — Settings", Width: 880, Height: 640, URL: url,
	})
	a.settingsWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { a.settingsWin = nil })
}

// settingsQuery carries the tab in the window's address, escaped: an account ID
// is a login and a server, so it can hold spaces and anything else.
func settingsQuery(tab string) string { return "?tab=" + url.QueryEscape(tab) }

// GetBaseDir / SetBaseDir manage the local root for newly-synced folders.
// acct "" means the shown account. An account that isn't running is read from
// its saved settings on disk.
func (a *App) GetBaseDir(acct string) string {
	if acct == "" {
		return a.baseDirOf(a.eng)
	}
	eng, err := a.acctEngine(acct)
	if err != nil {
		if d, ok := notRunningDirs(acct, err); ok {
			return baseDirFromDisk(d, acct)
		}
		return ""
	}
	return a.baseDirOf(eng)
}

// baseDirOf is eng's account folder (nil eng = signed out, so a suggestion).
// Per account: a single global one handed a new account the first account's
// folder (GitHub #11).
func (a *App) baseDirOf(eng *agent.Engine) string {
	if eng != nil {
		if d, err := config.Resolve(); err == nil {
			mode, _ := a.modeOf(eng.Account.ID)
			if dir := accountDir(d, eng.Account.ID, mode); dir != "" {
				return dir
			}
		}
	}
	// None chosen yet: a default no other account uses.
	return a.suggestedFolderFor(eng)
}

// SetBaseDir sets an account's folder (acct "" = the shown one). It refuses a
// folder another account uses; the refusal is shown as a dialog because this
// binding returns nothing (changing that would mean regenerating the Wails
// bindings). An account that isn't running is left alone.
func (a *App) SetBaseDir(acct, dir string) {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return
	}
	if msg := a.folderClashForAccount(eng.Account.ID, dir); msg != "" {
		slog.Warn("refused an account folder that another account uses", "dir", dir)
		if a.app != nil {
			a.app.Dialog.Warning().SetTitle("Folder already in use").SetMessage(msg).Show()
		}
		return
	}
	if why := a.liveHold(eng.Account.ID); why != "" {
		slog.Warn("refused a new account folder: the old one still holds virtual files", "account", acct, "dir", dir)
		if a.app != nil {
			a.app.Dialog.Warning().SetTitle("The folder can't be changed yet").SetMessage(why).Show()
		}
		return
	}
	if err := eng.ChooseFolder(dir); err != nil {
		slog.Warn("could not change the account folder", "dir", dir, "err", err)
	}
	a.regateAll()
}

// healBaseDir repairs a stored baseDir that no longer matches the whole-account
// sync pair (an older setup, or a re-pointed pair, could leave it at the
// default). The empty-remoteRoot pair's local directory is the authoritative
// account root, so persist it. No-op when there's no whole-account pair (e.g.
// "choose what to sync" mode, where baseDir is the parent of several pairs).
func (a *App) healBaseDir() {
	a.healBaseDirOf(a.eng)
}

// healBaseDirOf is healBaseDir for eng's account: it only ever writes eng's
// own stored baseDir.
func (a *App) healBaseDirOf(eng *agent.Engine) {
	if eng == nil {
		return
	}
	pairs, err := eng.Pairs()
	if err != nil {
		return
	}
	cur := eng.BaseDir()
	if dir, ok := healedBaseDir(pairs, cur); ok {
		_ = eng.SetBaseDir(dir)
		slog.Info("healed stale baseDir", "account", eng.Account.ID, "from", cur, "to", dir)
	}
}

// healedBaseDir decides whether an account's baseDir cur needs healing: it
// returns the whole-account pair's local directory and true when there is one
// and cur differs from it, else "" and false.
func healedBaseDir(pairs []config.SyncPair, cur string) (string, bool) {
	for _, p := range pairs {
		if strings.Trim(p.RemoteRoot, "/") == "" {
			if cur != p.LocalDir {
				return p.LocalDir, true
			}
			return "", false
		}
	}
	return "", false
}

// BrowseEntry is a remote folder/file for the folder picker.
type BrowseEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	// Size is the server's size in bytes. For a folder it is everything inside
	// it, all the way down (oc:size); 0 when the server didn't say.
	Size int64 `json:"size"`
}

// BrowseRemote lists a remote directory of an account (acct "" = the shown
// one), one level, excluding the dir itself and anything the account's ignore
// rules exclude; folders first, then A-Z.
func (a *App) BrowseRemote(acct, path string) []BrowseEntry {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return nil
	}
	entries, err := eng.Browse(a.ctx, path)
	if err != nil {
		slog.Warn("browse failed", "path", path, "err", err)
		return nil
	}
	pairs, _ := eng.Pairs()
	return browseEntries(path, entries, pairRelFunc(pairs), eng.GlobalIgnoreMatcher())
}

// PairDTO describes a configured sync pair.
//
// The backup fields ride here rather than on a new bound method: DTO fields
// carry no hashed method ids, so adding them needs no bindings regen (the
// generated model copies unknown fields straight through).
type PairDTO struct {
	LocalDir   string   `json:"localDir"`
	RemoteRoot string   `json:"remoteRoot"`
	Excludes   []string `json:"excludes"`
	// Frozen is true when the damage guard paused this folder pending review.
	Frozen bool `json:"frozen"`
	// FreezeReason is the human-readable explanation shown in the banner.
	FreezeReason string `json:"freezeReason,omitempty"`
	// FreezeSample is a few affected paths, so the user can judge the trip.
	FreezeSample []string `json:"freezeSample,omitempty"`
	// HeldReason says why this folder is not syncing because another account
	// uses it (GitHub #11); "" when it syncs normally.
	HeldReason string `json:"heldReason,omitempty"`
}

// GetPairs returns an account's configured sync pairs (acct "" = the shown
// one). An account that isn't running is read from disk, without freeze or
// hold state.
func (a *App) GetPairs(acct string) []PairDTO {
	eng, err := a.acctEngine(acct)
	if err != nil {
		if d, ok := notRunningDirs(acct, err); ok {
			return pairsFromDisk(d, acct)
		}
		return nil
	}
	pairs, _ := eng.Pairs()
	views := eng.FrozenViews()
	out := make([]PairDTO, 0, len(pairs))
	for _, p := range pairs {
		d := PairDTO{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot, Excludes: p.Excludes, HeldReason: eng.HeldReason(p.LocalDir)}
		if v, ok := views[p.LocalDir]; ok {
			d.Frozen = v.Frozen
			d.FreezeReason = v.FreezeReason
			d.FreezeSample = v.FreezeSample
		}
		out = append(out, d)
	}
	return out
}

// SyncedRemotes returns the remote paths an account (acct "" = the shown one)
// has configured as sync pairs. An account that isn't running is read from
// disk.
func (a *App) SyncedRemotes(acct string) []string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		d, ok := notRunningDirs(acct, err)
		if !ok {
			return nil
		}
		var out []string
		for _, p := range pairsFromDisk(d, acct) {
			out = append(out, strings.Trim(p.RemoteRoot, "/"))
		}
		return out
	}
	m := eng.SyncedRemotes()
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// AddSyncFolder / RemoveSyncFolder add or remove a synced folder.
func (a *App) AddSyncFolder(remotePath string) {
	if a.eng != nil {
		// The same path the engine will use (<account folder>/<remote path>).
		local := filepath.Join(a.eng.BaseDir(), filepath.FromSlash(strings.Trim(remotePath, "/")))
		if msg := a.folderClashFor(local); msg != "" {
			slog.Warn("refused a sync folder that another account uses", "dir", local)
			if a.app != nil {
				a.app.Dialog.Warning().SetTitle("Folder already in use").SetMessage(msg).Show()
			}
			return
		}
		_ = a.eng.AddSyncFolder(remotePath)
		a.rebuildTrayMenu()
	}
}

// AddSyncPair sets up a sync connection for an account (acct "" = the shown
// one) from a remote folder to an explicit local directory. Returns "" on
// success or an error message for the UI.
func (a *App) AddSyncPair(acct, localDir, remotePath string) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	return a.addSyncPair(eng, localDir, remotePath, nil)
}

// addSyncPair is AddSyncPair on eng's account, with folders for the first sync
// to download first (setup's "Download these first").
func (a *App) addSyncPair(eng *agent.Engine, localDir, remotePath string, first []string) string {
	if eng == nil {
		return "not signed in"
	}
	if msg := a.folderClashForAccount(eng.Account.ID, localDir); msg != "" {
		return msg
	}
	if mode, err := a.modeOf(eng.Account.ID); err != nil {
		return msgUnreadable
	} else if mode != config.ModeLive {
		return "This account uses virtual files, so all of it is in its folder already."
	}
	if err := eng.AddSyncPairFirst(localDir, remotePath, first); err != nil {
		return err.Error()
	}
	// A whole-account pair (empty remote root) defines the account root; keep the
	// stored baseDir in step so the Explorer sidebar and "Open sync folder"
	// resolve to it rather than drifting to the default.
	if strings.Trim(remotePath, "/") == "" {
		_ = eng.SetBaseDir(localDir)
	}
	a.regateAll()
	a.rebuildTrayMenu()
	return ""
}

// PickLocalFolder opens a native folder picker and returns the chosen path (or
// "" if cancelled). start seeds the initial directory.
func (a *App) PickLocalFolder(start string) string {
	if a.app == nil {
		return ""
	}
	d := a.app.Dialog.OpenFile().
		CanChooseDirectories(true).
		CanChooseFiles(false).
		CanCreateDirectories(true)
	// Only seed a starting directory that actually exists — pointing the native
	// dialog at a missing path (e.g. a default carried from another machine) can
	// make it fail to open.
	if start != "" {
		if fi, serr := os.Stat(start); serr == nil && fi.IsDir() {
			d = d.SetDirectory(start)
		}
	}
	if a.settingsWin != nil {
		d = d.AttachToWindow(a.settingsWin)
	} else if a.statusWin != nil {
		d = d.AttachToWindow(a.statusWin) // "Move it out…" for a folder no longer shared
	} else if a.loginWin != nil {
		d = d.AttachToWindow(a.loginWin)
	}
	// The cfd folder picker wraps Windows' COM IFileDialog, which must run on the
	// main STA thread. PickLocalFolder is a bound method invoked on a background
	// goroutine, so marshal the modal dialog onto the main thread — calling it off
	// the main thread makes it silently no-op on some machines (Browse "does
	// nothing"). The other in-process dialogs already go through Invoke*.
	path, err := application.InvokeSyncWithResultAndError(func() (string, error) {
		return d.PromptForSingleSelection()
	})
	if err != nil {
		// A user cancel comes back as an error too — respect it (return no path)
		// rather than popping the PowerShell fallback dialog. Only fall back when
		// the native dialog genuinely failed to open.
		if strings.Contains(strings.ToLower(err.Error()), "cancel") {
			return ""
		}
		slog.Warn("native folder dialog failed; using fallback", "err", err)
		return pickFolderFallback(start)
	}
	return path
}

// pickFolderFallback opens a folder picker in a separate PowerShell process
// (WinForms FolderBrowserDialog, STA). It sidesteps in-process COM/dialog quirks
// that make the native dialog fail to open on some machines.
func pickFolderFallback(start string) string {
	script := "Add-Type -AssemblyName System.Windows.Forms | Out-Null; " +
		"$d = New-Object System.Windows.Forms.FolderBrowserDialog; "
	if start != "" {
		script += "try { $d.SelectedPath = " + psquote.Quote(start) + " } catch {}; "
	}
	script += "if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }"
	cmd := exec.Command("powershell", "-NoProfile", "-STA", "-Command", script)
	hideConsole(cmd) // suppress the console-window flash; the folder dialog still shows
	out, err := cmd.Output()
	if err != nil {
		slog.Warn("fallback folder dialog failed", "err", err)
		return ""
	}
	return strings.TrimSpace(string(out))
}

// RemoveSyncFolder acts on acct's account ("" = the shown one); an account
// that isn't running is left alone.
func (a *App) RemoveSyncFolder(acct, remotePath string, deleteLocal bool) {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return
	}
	// A connection the user removes takes its backup setting with it — otherwise
	// the entry outlives the pair, and re-adding the same folder (which the UI
	// offers as an ordinary two-way sync) would silently bring back a one-way
	// folder whose local edits never reach the server. ForgetSyncFolder does both
	// halves in the one order that is safe; see it for why the gate matters.
	//
	// This method is bound to the frontend and returns nothing, so a failure can
	// only be logged. Changing that means a new signature, hence a bindings
	// regen — deliberately not done here.
	// Look the pair up BEFORE it goes: its local dir's status root should not
	// outlive the pair.
	var localDir string
	if pairs, err := eng.Pairs(); err == nil {
		for _, p := range pairs {
			if p.RemoteRoot == remotePath {
				localDir = p.LocalDir
				break
			}
		}
	}
	if msg := localDeleteBlocked(eng, localDir, deleteLocal); msg != "" {
		slog.Warn("refused deleting the files of a folder another account uses", "dir", localDir)
		if a.app != nil {
			a.app.Dialog.Warning().SetTitle("Files not deleted").SetMessage(msg).Show()
		}
		return
	}
	if err := eng.ForgetSyncFolder(remotePath, deleteLocal); err != nil {
		slog.Warn("could not remove the sync folder", "remote", remotePath, "err", err)
	} else if localDir != "" {
		a.dropStatusRoot(eng, localDir)
	}
	a.regateAll() // another account's folder held back by this one may sync now
	a.rebuildTrayMenu()
}

// AddExclude / RemoveExclude toggle selective-sync excludes within a pair.
func (a *App) AddExclude(localDir, rel string) {
	if a.eng != nil {
		_ = a.eng.AddExclude(localDir, rel)
		a.eng.TriggerSync()
	}
}
func (a *App) RemoveExclude(acct, localDir, rel string) {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return
	}
	_ = eng.RemoveExclude(localDir, rel)
	eng.TriggerSync()
}

// DeselectFolder stops syncing rel within acct's pair at localDir (acct "" =
// the shown account). The server copy is always kept; deleteLocal also removes
// the downloaded local copy to free space. Returns "" on success or an error
// string.
func (a *App) DeselectFolder(acct, localDir, rel string, deleteLocal bool) string {
	eng, err := a.acctEngine(acct)
	if err != nil {
		return err.Error()
	}
	if msg := localDeleteBlocked(eng, localDir, deleteLocal); msg != "" {
		return msg
	}
	if err := eng.DeselectFolder(localDir, rel, deleteLocal); err != nil {
		return err.Error()
	}
	return ""
}

// LimitsDTO is the bandwidth configuration (KiB/s; 0 = unlimited).
type LimitsDTO struct {
	Up   int `json:"up"`
	Down int `json:"down"`
}

func (a *App) GetLimits() LimitsDTO {
	if p := a.policyNow(); p.LockBandwidth {
		return LimitsDTO{Up: p.UploadKBps, Down: p.DownloadKBps}
	}
	if a.eng == nil {
		return LimitsDTO{}
	}
	u, d := a.eng.Limits()
	return LimitsDTO{Up: u, Down: d}
}
func (a *App) SetLimits(up, down int) {
	if a.policyNow().LockBandwidth {
		return // bandwidth is admin-enforced
	}
	if a.eng != nil {
		_ = a.eng.SetLimits(up, down)
	}
}

func (a *App) GetIgnore() []string {
	if a.eng == nil {
		return nil
	}
	p, _ := a.eng.GlobalIgnore()
	return p
}
func (a *App) SetIgnore(patterns []string) {
	if a.eng != nil {
		_ = a.eng.SetGlobalIgnore(patterns)
	}
}

// --- General (autostart) ---

func (a *App) AutostartSupported() bool { return autostart.Supported() }
func (a *App) AutostartEnabled() bool   { ok, _ := autostart.Enabled(); return ok }
func (a *App) SetAutostart(on bool) string {
	exe, err := launchPath()
	if err != nil {
		return err.Error()
	}
	if on {
		err = autostart.Enable(exe)
	} else {
		err = autostart.Disable()
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func openURL(href string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", href)
	case "darwin":
		cmd = exec.Command("open", href)
	default:
		cmd = exec.Command("xdg-open", href)
	}
	_ = cmd.Start()
}

// toAgentPairs converts persisted pairs to agent pairs.
func toAgentPairs(pairs []config.SyncPair) []agent.Pair {
	out := make([]agent.Pair, len(pairs))
	for i, p := range pairs {
		out[i] = agent.Pair{LocalDir: p.LocalDir, RemoteRoot: p.RemoteRoot, Excludes: p.Excludes}
	}
	return out
}

func openPath(path string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", path)
	case "darwin":
		cmd = exec.Command("open", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	_ = cmd.Start()
}
