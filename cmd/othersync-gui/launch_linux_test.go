//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAppImageOr(t *testing.T) {
	const mounted = "/tmp/.mount_OtherSAbc/usr/bin/nimbo-gui"
	cases := []struct{ name, exe, dir, image, want string }{
		{"plain binary", "/opt/othersync/nimbo-gui", "", "", "/opt/othersync/nimbo-gui"},
		{"from its AppImage", mounted, "/tmp/.mount_OtherSAbc", "/home/u/OtherSync.AppImage", "/home/u/OtherSync.AppImage"},
		{"started by another AppImage", "/opt/othersync/nimbo-gui", "/tmp/.mount_TermXyz", "/home/u/Term.AppImage", "/opt/othersync/nimbo-gui"},
		{"mount name is only a prefix", mounted, "/tmp/.mount_OtherS", "/home/u/Term.AppImage", mounted},
		{"unpacked, no image", "/x/squashfs-root/usr/bin/nimbo-gui", "/x/squashfs-root", "", "/x/squashfs-root/usr/bin/nimbo-gui"},
	}
	for _, c := range cases {
		if got := appImageOr(c.exe, c.dir, c.image); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// The helper must wait for the old process, then start the new one, in a path
// with a space and a quote in it.
func TestRelaunchCommandWaitsThenStarts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	app, mark := filepath.Join(dir, "app"), filepath.Join(dir, "started")
	if err := os.WriteFile(app, []byte("#!/bin/sh\n: > \"$(dirname \"$0\")/started\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := exec.Command("sleep", "60")
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	helper := relaunchCommand(old.Process.Pid, app)
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("started while the old process was still running")
	}
	_ = old.Process.Kill()
	_ = old.Wait()
	if err := helper.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("the app was not started: %v", err)
	}
}
