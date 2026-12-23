//go:build !linux

package main

import "os"

// launchPath is the file that starts this app.
func launchPath() (string, error) { return os.Executable() }
