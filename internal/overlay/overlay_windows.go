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
			Handle(conn, h)
		}()
	}
}

var (
	shell32            = windows.NewLazySystemDLL("shell32.dll")
	procSHChangeNotify = shell32.NewProc("SHChangeNotify")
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
