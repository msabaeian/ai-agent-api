//go:build unix && !linux

package process

import "syscall"

// platformProcAttr is a no-op on macOS and BSDs, which lack Pdeathsig. The
// orphan registry (see Registry) terminates leftover groups on restart.
func platformProcAttr(*syscall.SysProcAttr) {}
