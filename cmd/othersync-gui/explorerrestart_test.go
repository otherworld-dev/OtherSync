package main

import (
	"os"
	"strings"
	"testing"
)

// Explorer attaches the cloud Status column (and drops it again) only at
// process start — verified live 2026-08-22: after registering a sync root, a
// fresh WINDOW in the old Explorer process never gains the column, while a
// fresh PROCESS shows it fully populated. So every file-availability switch
// that registers or unregisters a sync root must offer an Explorer restart,
// or the user sits in front of stale columns wondering where the icons went.
//
// The offer itself is a toast, so this checks the source: what follows a switch
// offers it, only when the switch changed the account's root (a first-run
// "live" setup, where no root ever existed, must not toast noise), and the
// toast's click is handled. TestSwitch… in syncmode_test.go covers when a root
// counts as changed.
func TestModeSwitchOffersExplorerRestart(t *testing.T) {
	src, err := os.ReadFile("syncmode.go")
	if err != nil {
		t.Fatal(err)
	}
	_, fn, ok := strings.Cut(string(src), "func (a *App) modeSettled(")
	if !ok {
		t.Fatal("modeSettled not found")
	}
	fn, _, _ = strings.Cut(fn, "\n}")
	if !strings.Contains(fn, "if rootChanged {\n\t\ta.offerExplorerRestart()") {
		t.Error("a mode switch never offers an Explorer restart, or offers it when no root changed")
	}

	svc, err := os.ReadFile("service.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(svc), `case "explorer-restart":`) {
		t.Error("dispatchToastActivation has no explorer-restart case — the toast would be a dead click")
	}
}
