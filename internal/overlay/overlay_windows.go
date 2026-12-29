//go:build windows

// Package overlay hosts the local IPC endpoint that the Windows Explorer shell
// extension queries for per-file sync status, and the notification used to make
// Explorer refresh an overlay when a file's state changes.
package overlay

import (
	"context"
	"net"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// PipeName is the named pipe the shell extension connects to. It must match the
// name compiled into the overlay DLL.
const PipeName = `\\.\pipe\Nimbo-overlay`

// Server answers shell-extension queries over a named pipe. The protocol
// itself lives in protocol.go (platform-neutral, so it is tested everywhere).
type Server struct {
	ln net.Listener
}

// Serve starts the pipe server. The server runs until ctx is cancelled.
func Serve(ctx context.Context, h Handlers) (*Server, error) {
	ln, err := winio.ListenPipe(PipeName, &winio.PipeConfig{
		// Grant access to authenticated users so explorer.exe (same user) can
		// connect regardless of integrity-level quirks.
		SecurityDescriptor: "D:P(A;;GA;;;AU)",
	})
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go s.accept(h)
	return s, nil
}

func (s *Server) accept(h Handlers) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // listener closed
		}
		go func() {
			defer conn.Close()
			hh := h
			// Status answers are harmless, but a thumbnail is a picture of the
			// user's file and the accounts say where they keep them: only a
			// process running as the same Windows user (the shell extension
			// inside their own Explorer, their own OtherLook) may ask. The
			// pipe's DACL lets any signed-in user connect (see above), which on
			// a shared PC includes the other users.
			if !sameUser(conn) {
				hh.Thumbnail, hh.Accounts = nil, nil
			}
			Handle(conn, hh)
		}()
	}
}

var (
	kernel32                        = windows.NewLazySystemDLL("kernel32.dll")
	procGetNamedPipeClientProcessId = kernel32.NewProc("GetNamedPipeClientProcessId")
	shell32                         = windows.NewLazySystemDLL("shell32.dll")
	procSHChangeNotify              = shell32.NewProc("SHChangeNotify")
)

const (
	shcneUpdateItem = 0x00002000 // SHCNE_UPDATEITEM
	shcnfPathW      = 0x0005     // SHCNF_PATHW
)

// NotifyChange asks Explorer to refresh the display (and thus the overlay icon)
// for absPath. Safe to call from any goroutine; a no-op on error.
func NotifyChange(absPath string) {
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return
	}
	_, _, _ = procSHChangeNotify.Call(uintptr(shcneUpdateItem), uintptr(shcnfPathW), uintptr(unsafe.Pointer(p)), 0)
}

// sameUser reports whether the process on the other end of conn runs as the
// same Windows user as this one. Any failure to tell counts as "no".
func sameUser(conn net.Conn) bool {
	fc, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	var pid uint32
	if r, _, _ := procGetNamedPipeClientProcessId.Call(fc.Fd(), uintptr(unsafe.Pointer(&pid))); r == 0 {
		return false
	}
	client, err := processUser(pid)
	if err != nil {
		return false
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	return windows.EqualSid(client, self.User.Sid)
}

func processUser(pid uint32) (*windows.SID, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return nil, err
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid.Copy()
}
