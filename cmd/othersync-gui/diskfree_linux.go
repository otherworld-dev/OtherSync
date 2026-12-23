//go:build linux

package main

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// diskFree returns the number of free bytes available on the volume containing
// path (0 if it can't be determined). The folder itself may not exist yet: the
// nearest parent that does is on the volume it would be made on.
func diskFree(path string) uint64 {
	if !filepath.IsAbs(path) {
		return 0
	}
	for {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err == nil {
			return st.Bavail * uint64(st.Bsize)
		} else if err != unix.ENOENT || path == "/" {
			return 0
		}
		path = filepath.Dir(path)
	}
}
