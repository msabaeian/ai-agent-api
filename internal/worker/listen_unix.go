//go:build unix

package worker

import (
	"net"
	"sync"
	"syscall"
)

var umaskMu sync.Mutex

// listenUnixRestricted binds the socket with a umask that leaves it
// owner/group-only until the explicit chmod.
func listenUnixRestricted(path string) (net.Listener, error) {
	umaskMu.Lock()
	old := syscall.Umask(0o117)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	umaskMu.Unlock()
	return ln, err
}
