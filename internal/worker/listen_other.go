//go:build !unix

package worker

import "net"

func listenUnixRestricted(path string) (net.Listener, error) { return net.Listen("unix", path) }
