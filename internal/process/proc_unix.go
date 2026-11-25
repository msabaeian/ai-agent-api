//go:build unix

package process

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// setProcAttr places the child in a new process group so the whole tree can
// be signalled without touching the server or shared processes like Chrome.
func setProcAttr(cmd *exec.Cmd) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	platformProcAttr(attr)
	cmd.SysProcAttr = attr
}

// signalGroup sends sig to every process in the group.
func signalGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return errors.New("refusing to signal an invalid process group")
	}
	return syscall.Kill(-pgid, sig)
}

// groupAlive reports whether any process remains in the group.
func groupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// terminateGroup sends SIGTERM, waits up to grace, then SIGKILL.
func terminateGroup(pgid int, grace time.Duration) {
	if signalGroup(pgid, syscall.SIGTERM) != nil {
		return
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !groupAlive(pgid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = signalGroup(pgid, syscall.SIGKILL)
	// Give the kernel a moment to deliver SIGKILL.
	for i := 0; i < 40 && groupAlive(pgid); i++ {
		time.Sleep(25 * time.Millisecond)
	}
}

// KillGroup forcibly terminates a process group. Used for orphan cleanup.
func KillGroup(pgid int) error { return signalGroup(pgid, syscall.SIGKILL) }

// GroupAlive is the exported form of groupAlive.
func GroupAlive(pgid int) bool { return groupAlive(pgid) }
