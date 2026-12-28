//go:build windows

package cfapi

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The other sync app has to be another process, so it is this test binary run
// again for this one test.
const otherAppEnv = "NIMBO_TEST_OTHER_APP_ROOT"

func TestOtherAppHelper(t *testing.T) {
	root := os.Getenv(otherAppEnv)
	if root == "" {
		t.Skip("only runs as the other sync app")
	}
	pathW, _ := windows.UTF16PtrFromString(root)
	name, _ := windows.UTF16PtrFromString("Some Drive")
	ver, _ := windows.UTF16PtrFromString("1.0")
	id, _ := windows.UTF16FromString("an account")
	reg := syncRegistration{ProviderName: name, ProviderVersion: ver,
		SyncRootIdentity: uintptr(unsafe.Pointer(&id[0])), SyncRootIdentityLength: uint32(len(id) * 2),
		ProviderID: windows.GUID{Data1: 0x11223344}}
	reg.StructSize = uint32(unsafe.Sizeof(reg))
	pol := syncPolicies{Hydration: hydrationPolicy{Primary: cfHydrationPolicyFull}, Population: populationPolicy{Primary: cfPopulationPolicyFull}}
	pol.StructSize = uint32(unsafe.Sizeof(pol))
	if hr, _, _ := procCfRegisterSyncRoot.Call(uintptr(unsafe.Pointer(pathW)), uintptr(unsafe.Pointer(&reg)), uintptr(unsafe.Pointer(&pol)), cfRegisterFlagDisableOnDemandPopulationOnRoot); int32(hr) < 0 {
		t.Fatalf("register: 0x%08x", uint32(hr))
	}
	table := []callbackRegistration{{Type: -1}}
	var key int64
	if hr, _, _ := procCfConnectSyncRoot.Call(uintptr(unsafe.Pointer(pathW)), uintptr(unsafe.Pointer(&table[0])), 0, 0, uintptr(unsafe.Pointer(&key))); int32(hr) < 0 {
		t.Fatalf("connect: 0x%08x", uint32(hr))
	}
	time.Sleep(time.Minute) // until it is killed
}

func TestAFolderAnotherAppIsConnectedTo(t *testing.T) {
	if os.Getenv("NIMBO_CFAPI_LIVE") == "" {
		t.Skip("set NIMBO_CFAPI_LIVE=1 to run against the real Cloud Files API")
	}
	root := filepath.Join(t.TempDir(), "drive")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := OtherApp(root); got != "" {
		t.Fatalf("a plain folder belongs to %q", got)
	}
	other := exec.Command(os.Args[0], "-test.run=^TestOtherAppHelper$")
	other.Env = append(os.Environ(), otherAppEnv+"="+root)
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait(); _ = Purge(root) })
	for i := 0; OtherApp(root) == "" && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	for _, dir := range []string{root, sub, strings.ToUpper(root)} {
		if got := OtherApp(dir); got != "Some Drive" {
			t.Errorf("OtherApp(%q) = %q", dir, got)
		}
	}
	before, _, _ := syncRootInfo(root)
	var owned *OtherAppError
	for _, register := range []func(string) error{RegisterSyncRoot, RegisterStatusRoot} {
		if err := register(root); !errors.As(err, &owned) {
			t.Errorf("registered over the other app: %v", err)
		}
	}
	if after, _, _ := syncRootInfo(root); after != before {
		t.Errorf("the other app's registration changed: %+v, was %+v", after, before)
	}

	// Gone, with its registration left behind: the folder is free.
	_ = other.Process.Kill()
	_ = other.Wait()
	for i := 0; OtherApp(root) != "" && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if got := OtherApp(root); got != "" {
		t.Fatalf("still %q after it was killed", got)
	}
	if err := RegisterSyncRoot(root); err != nil {
		t.Errorf("a folder left behind can't be registered: %v", err)
	}
}

func TestOurOwnFolderIsNotAnotherApps(t *testing.T) {
	if os.Getenv("NIMBO_CFAPI_LIVE") == "" {
		t.Skip("set NIMBO_CFAPI_LIVE=1 to run against the real Cloud Files API")
	}
	root := filepath.Join(t.TempDir(), "ours")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Registered only with the filter, the identity is the UTF-16 one.
	if err := RegisterSyncRoot(root); err != nil {
		t.Fatal(err)
	}
	if in, ok, err := syncRootInfo(root); err != nil || !ok || !in.isOurs(root) {
		t.Errorf("not known as ours before the shell registration: %+v %v %v", in, ok, err)
	}
	key, err := MountStream(root, "NimboOwnRootTest", "", nil, func(string) []PlaceholderInfo { return []PlaceholderInfo{} })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Unmount(root, key) })
	for _, dir := range []string{root, strings.ToUpper(root)} {
		if got := OtherApp(dir); got != "" {
			t.Errorf("OtherApp(%q) = %q while we are connected", dir, got)
		}
	}
	if err := RegisterSyncRoot(root); err != nil {
		t.Errorf("our own folder can't be registered again: %v", err)
	}
}
