//go:build windows

package engine

import (
	"io/fs"
	"syscall"
)

// IsLink reports whether fi (from Lstat or a directory listing) is a link: a
// symlink, a junction or a mounted volume. Never a cloud placeholder: those are
// reparse points too, but not ones that stand for another item, and Go keeps
// calling a placeholder folder a folder. A junction it calls neither a folder
// nor a symlink, only irregular, with the folder attribute still set.
func IsLink(fi fs.FileInfo) bool {
	m := fi.Mode()
	if m&fs.ModeSymlink != 0 {
		return true
	}
	if m&fs.ModeIrregular == 0 || m.IsDir() {
		return false
	}
	d, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	return ok && d.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0
}
