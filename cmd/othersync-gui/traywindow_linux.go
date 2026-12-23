//go:build linux

package main

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/otherworld-dev/othersync/internal/brand"
)

// flyoutShown fires when the flyout has come up. Wails has no show event on
// Linux; the flyout takes the focus each time, so that stands in for it.
var flyoutShown = events.Common.WindowFocus

// attachFlyout ties the flyout to the tray icon, so a click opens it there, and
// returns the window to hand to tray.PositionWindow.
func attachFlyout(app *application.App, tray *application.SystemTray, flyout *application.WebviewWindow) application.Window {
	// The item's Id and Title on the bus both come from the label, and read
	// "Wails" without one. Desktops show the title and remember the item
	// (hidden, pinned) by its id. It has to be set before the tray runs: the
	// id can't change afterwards.
	tray.SetLabel(brand.Current.Name)

	placed := &flyoutWindow{WebviewWindow: flyout, screens: app.Screen.GetAll}
	tray.AttachWindow(placed)
	// Pressing the icon while the flyout is open takes the focus from it, which
	// closes it (see main); the click that follows must not open it again.
	var lostFocus atomic.Int64
	flyout.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) {
		lostFocus.Store(time.Now().UnixMilli())
	})
	tray.OnClick(func() {
		if clickIsMenuOpening() || time.Now().UnixMilli()-lostFocus.Load() < 300 {
			return
		}
		tray.ToggleWindow()
	})
	return placed
}

// addOpenFlyoutItem puts the flyout in the tray menu. Some desktops only ever
// open the menu, whichever button is used (GNOME's AppIndicator extension).
func (a *App) addOpenFlyoutItem(m *application.Menu) {
	m.Add("Open " + brand.Current.Name).OnClick(func(*application.Context) {
		if a.tray != nil {
			a.tray.ShowWindow()
		}
	})
	m.AddSeparator()
}

// clickIsMenuOpening reports whether the tray's click handler is running
// because the menu, or a submenu in it, was opened. Wails calls the same
// handler for that as for a real click, which would flip the flyout behind the
// open menu. There is no other way to tell the two apart, so look at who is
// calling; if Wails renames the method, the flyout goes back to opening too.
func clickIsMenuOpening() bool {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "(*linuxSystemTray).Event") {
			return true
		}
		if !more {
			return false
		}
	}
}

// flyoutWindow is the flyout as the tray sees it: Wails puts the window in the
// middle of the screen when it doesn't know where the icon is, or over the bar
// when it does, and this keeps it beside the bar.
type flyoutWindow struct {
	*application.WebviewWindow
	screens func() []*application.Screen

	mu     sync.Mutex
	placed bool
	x, y   int // where SetPosition last put it
}

// Show puts the window back in its place once it is up: a hidden window is not
// on the screen in X terms, so the window manager picks a spot for it as it
// appears and the position set just before is lost.
func (w *flyoutWindow) Show() application.Window {
	w.WebviewWindow.Show()
	w.mu.Lock()
	placed, x, y := w.placed, w.x, w.y
	w.mu.Unlock()
	if placed {
		w.WebviewWindow.SetPosition(x, y)
	}
	return w
}

func (w *flyoutWindow) SetPosition(x, y int) {
	var areas []screenArea
	for _, s := range w.screens() {
		areas = append(areas, screenArea{bounds: s.Bounds, work: s.WorkArea})
	}
	width, height := w.Size()
	x, y = flyoutPosition(x, y, width, height, areas)
	w.mu.Lock()
	w.placed, w.x, w.y = true, x, y
	w.mu.Unlock()
	w.WebviewWindow.SetPosition(x, y)
}

type screenArea struct{ bounds, work application.Rect }

const (
	// flyoutMargin is the gap between the flyout and the edges it sits by.
	flyoutMargin = 8
	// assumedBarHeight clears a bar when the toolkit doesn't say how much of
	// the screen panels take up (GTK 4 has no call for it).
	assumedBarHeight = 32
)

// flyoutPosition is where to put a width x height flyout that Wails wants at
// x, y. The middle of a screen is Wails' answer for "no click point": that
// becomes the corner by the panel, top right, or bottom right when the panel is
// there. Anything else is beside the icon and only moves clear of the panel,
// as the click is in it.
func flyoutPosition(x, y, width, height int, screens []screenArea) (int, int) {
	for _, s := range screens {
		b, wa := s.bounds, s.work
		if x < b.X || x >= b.X+b.Width || y < b.Y || y >= b.Y+b.Height {
			continue
		}
		known := wa != b && wa.Width > 0 && wa.Height > 0
		above, below := wa.Y-b.Y, b.Y+b.Height-(wa.Y+wa.Height)
		if !known {
			wa, above, below = b, assumedBarHeight, assumedBarHeight
		}
		top := b.Y + above + flyoutMargin
		bottom := b.Y + b.Height - below - height - flyoutMargin
		if x != b.X+b.Width/2-width/2 || y != b.Y+b.Height/2-height/2 {
			return x, max(min(y, bottom), top)
		}
		x = max(wa.X+wa.Width-width-flyoutMargin, wa.X)
		if below > above {
			return x, max(bottom, top)
		}
		return x, top
	}
	return x, y
}
