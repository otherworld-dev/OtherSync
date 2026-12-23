//go:build !linux

package main

import "github.com/wailsapp/wails/v3/pkg/events"

// navigationCompleted fires each time a window has finished loading a page.
var navigationCompleted = events.Windows.WebViewNavigationCompleted
