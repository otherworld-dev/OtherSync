//go:build linux

package main

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// launchPath is the file that starts this app. Inside an AppImage that is the
// .AppImage: the executable itself sits in a mount that goes away on exit.
func launchPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return appImageOr(exe, os.Getenv("APPDIR"), os.Getenv("APPIMAGE")), nil
}

// appImageOr returns appImage when exe runs from its mount at appDir. Both come
// from the environment, which is inherited: started from a program that is an
// AppImage itself, they name that program.
func appImageOr(exe, appDir, appImage string) string {
	if appDir == "" || !filepath.IsAbs(appImage) {
		return exe
	}
	if rel, err := filepath.Rel(appDir, exe); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return exe
	}
	return appImage
}

// relaunchSelf starts a detached helper that waits for this process to exit
// (releasing the single-instance name) and then launches a fresh instance.
func relaunchSelf() {
	path, err := launchPath()
	if err == nil {
		err = relaunchCommand(os.Getpid(), path).Start()
	}
	if err != nil {
		slog.Warn("could not start the relaunch helper", "err", err)
	}
}

// relaunchCommand is the helper: it waits up to 30 s for pid to go, then
// becomes path. A session of its own keeps it alive past this process.
func relaunchCommand(pid int, path string) *exec.Cmd {
	const script = `i=0
while kill -0 "$1" 2>/dev/null && [ "$i" -lt 150 ]; do sleep 0.2; i=$((i+1)); done
exec "$2"`
	cmd := exec.Command("/bin/sh", "-c", script, "relaunch", strconv.Itoa(pid), path)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}
