//go:build !linux && !darwin

package worker

import (
	"errors"
	"net"
)

// peerUID is not implemented on this platform; connections are rejected.
func peerUID(*net.UnixConn) (int, error) {
	return -1, errors.New("peer credential checks are not supported on this platform")
}
