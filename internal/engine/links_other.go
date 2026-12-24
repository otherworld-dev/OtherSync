//go:build !windows

package engine

import "io/fs"

// IsLink reports whether fi (from Lstat or a directory listing) is a symlink.
func IsLink(fi fs.FileInfo) bool { return fi.Mode()&fs.ModeSymlink != 0 }
