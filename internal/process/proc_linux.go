//go:build linux

package process

import "syscall"

// platformProcAttr asks the Linux kernel to kill the CLI if the worker dies.
// Pdeathsig is tied to the creating OS thread; the orphan registry covers
// cases it misses.
func platformProcAttr(attr *syscall.SysProcAttr) {
	attr.Pdeathsig = syscall.SIGKILL
}
