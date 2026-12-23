//go:build !windows && !linux

package main

// diskFree is unavailable here.
func diskFree(string) uint64 { return 0 }
