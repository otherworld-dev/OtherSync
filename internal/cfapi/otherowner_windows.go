//go:build windows

package cfapi

import (
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procCfGetSyncRootInfoByPath = cldapi.NewProc("CfGetSyncRootInfoByPath")

// rootInfo is what Windows knows about the sync root a path is in.
type rootInfo struct {
	name     string // the provider's name, as first registered
	identity string // the provider's own blob, byte for byte
	status   uint32 // CF_SYNC_PROVIDER_STATUS, 0 with nobody connected
}

// syncRootInfo reads the sync root path is in, or false when it isn't in one.
func syncRootInfo(path string) (rootInfo, bool, error) {
	pathW, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return rootInfo{}, false, err
	}
	// CF_SYNC_ROOT_STANDARD_INFO, followed by the identity (at most 64 KB).
	type standardInfo struct {
		FileID         int64
		Hydration      hydrationPolicy
		Population     populationPolicy
		InSync         uint32
		HardLink       uint32
		Status         uint32
		Name           [256]uint16
		Version        [256]uint16
		IdentityLength uint32
	}
	const standard = 1 // CF_SYNC_ROOT_INFO_STANDARD
	head := unsafe.Sizeof(standardInfo{})
	buf := make([]uint64, (int(head)+64<<10)/8+1) // uint64 for the alignment
	size := uint32(len(buf) * 8)
	var got uint32
	hr, _, _ := procCfGetSyncRootInfoByPath.Call(uintptr(unsafe.Pointer(pathW)), standard,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(size), uintptr(unsafe.Pointer(&got)))
	if uint32(hr) == 0x80070186 { // ERROR_CLOUD_FILE_NOT_UNDER_SYNC_ROOT
		return rootInfo{}, false, nil
	}
	if int32(hr) < 0 {
		return rootInfo{}, false, fmt.Errorf("CfGetSyncRootInfoByPath: 0x%08x", uint32(hr))
	}
	in := (*standardInfo)(unsafe.Pointer(&buf[0]))
	at := unsafe.Offsetof(in.IdentityLength) + 4
	id := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), at)), int(min(in.IdentityLength, 64<<10)))
	return rootInfo{
		name:     windows.UTF16ToString(in.Name[:]),
		identity: string(id),
		status:   in.Status,
	}, true, nil
}

// isOurs reports whether the root at dir is registered by us. Our identity blob
// is the root's path: as UTF-16 from registerRoot, and as UTF-8 once
// RegisterShellSyncRoot has registered it with the shell as well.
func (in rootInfo) isOurs(dir string) bool {
	if strings.EqualFold(strings.TrimRight(in.identity, "\x00"), dir) {
		return true
	}
	wide := make([]uint16, len(in.identity)/2)
	for i := range wide {
		wide[i] = uint16(in.identity[2*i]) | uint16(in.identity[2*i+1])<<8
	}
	return strings.EqualFold(windows.UTF16ToString(wide), dir)
}

// OtherApp names the other sync app that is connected to path, or to a folder
// it is in: "" when there is none, or Windows can't say. Windows allows one
// app per folder, but not every version of it stops a second one: on some,
// registering succeeds and replaces the first app's registration while it is
// running, and only connecting then fails.
//
// An app that isn't connected doesn't count. An uninstalled one can leave its
// registration behind, and that must not keep anyone out of their folder.
func OtherApp(path string) string {
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		in, ok, err := syncRootInfo(dir)
		if err != nil || !ok {
			return "" // not in a sync root, or no longer in one further up
		}
		// Only the root itself reports the status; anything in it reads 0. The
		// top bit marks an app that was killed, or its error.
		connected := in.status != 0 && in.status&0x80000000 == 0
		if connected && !in.isOurs(dir) {
			if in.name == "" {
				return "another app"
			}
			return in.name
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
}

// OtherAppError is why a folder wasn't registered: another app is using it.
type OtherAppError struct{ Name string }

func (e *OtherAppError) Error() string {
	return "the folder is in use by another sync app: " + e.Name
}
