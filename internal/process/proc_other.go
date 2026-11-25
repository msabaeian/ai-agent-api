//go:build !unix

package process

import (
	"errors"
	"os/exec"
	"time"
)

// Non-Unix platforms are not supported targets. These stubs keep the package
// compiling so tooling works; process groups are not available.

func setProcAttr(*exec.Cmd) {}

func groupAlive(int) bool { return false }

func terminateGroup(int, time.Duration) {}

// KillGroup is unsupported on this platform.
func KillGroup(int) error { return errors.New("process groups are not supported on this platform") }

// GroupAlive is unsupported on this platform.
func GroupAlive(int) bool { return false }
