//go:build !linux

package main

import (
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// flyoutShown fires when the flyout has come up.
var flyoutShown = events.Common.WindowShow

// attachFlyout ties the flyout to the tray icon, so a click opens it there, and
// returns the window to hand to tray.PositionWindow.
func attachFlyout(_ *application.App, tray *application.SystemTray, flyout *application.WebviewWindow) application.Window {
	tray.AttachWindow(flyout)
	return flyout
}

// addOpenFlyoutItem adds nothing here: a click on the icon opens the flyout.
func (a *App) addOpenFlyoutItem(*application.Menu) {}
