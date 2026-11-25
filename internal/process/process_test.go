//go:build unix

package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sh(script string) Spec {
	return Spec{Path: "/bin/sh", Args: []string{"-c", script}, MaxStdoutBytes: 1 << 20, MaxLineBytes: 64 << 10, MaxStderrBytes: 4096, Grace: 500 * time.Millisecond}
}

func collect(lines *[]string) LineFunc {
	return func(l []byte) error { *lines = append(*lines, string(l)); return nil }
}

func TestRunLinesStdinAndExit(t *testing.T) {
	var lines []string
	spec := sh(`read x; echo "got:$x"; echo second; echo oops >&2; exit 3`)
	spec.Stdin = []byte("hello\n")
	res, err := Run(context.Background(), spec, collect(&lines))
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit = %d", res.ExitCode)
	}
	if strings.Join(lines, ",") != "got:hello,second" {
		t.Fatalf("lines = %q", lines)
	}
	if strings.TrimSpace(res.Stderr) != "oops" {
		t.Fatalf("stderr = %q", res.Stderr)
	}
}

func TestLargeLineAboveScannerDefault(t *testing.T) {
	var lines []string
	spec := sh(`head -c 200000 /dev/zero | tr '\0' 'a'; echo`)
	spec.MaxLineBytes = 300000
	res, err := Run(context.Background(), spec, collect(&lines))
	if err != nil || res.Limit != nil {
		t.Fatalf("err=%v limit=%v", err, res.Limit)
	}
	if len(lines) != 1 || len(lines[0]) != 200000 {
		t.Fatalf("got %d lines", len(lines))
	}
}

func TestLineLimit(t *testing.T) {
	spec := sh(`head -c 100000 /dev/zero | tr '\0' 'a'; echo; sleep 5`)
	spec.MaxLineBytes = 1000
	start := time.Now()
	res, _ := Run(context.Background(), spec, nil)
	if !errors.Is(res.Limit, ErrLineLimit) {
		t.Fatalf("limit = %v", res.Limit)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("process was not terminated after the line limit")
	}
}

func TestOutputLimit(t *testing.T) {
	spec := sh(`while true; do echo 0123456789; done`)
	spec.MaxStdoutBytes = 10000
	res, _ := Run(context.Background(), spec, nil)
	if !errors.Is(res.Limit, ErrOutputLimit) || !res.Terminated {
		t.Fatalf("limit=%v terminated=%v", res.Limit, res.Terminated)
	}
}

func TestStderrCap(t *testing.T) {
	spec := sh(`head -c 50000 /dev/zero | tr '\0' 'e' >&2`)
	res, _ := Run(context.Background(), spec, nil)
	if len(res.Stderr) != 4096 || !res.StderrTruncated {
		t.Fatalf("stderr len=%d truncated=%v", len(res.Stderr), res.StderrTruncated)
	}
}

func TestCancelKillsWholeGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child")
	spec := sh(`sleep 30 & echo $! > ` + pidFile + `; echo started; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		<-started
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	once := false
	res, err := Run(ctx, spec, func(l []byte) error {
		if !once {
			once = true
			close(started)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Terminated {
		t.Fatal("expected termination")
	}
	assertDead(t, pidFile)
}

func TestSigtermIgnoredEscalatesToSigkill(t *testing.T) {
	spec := sh(`trap '' TERM; echo ready; while true; do sleep 0.1; done`)
	spec.Grace = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	res, _ := Run(ctx, spec, func([]byte) error { cancel(); return nil })
	if res.ExitCode != -1 {
		t.Fatalf("expected signal exit, got %d", res.ExitCode)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("SIGKILL escalation too slow")
	}
}

func TestDescendantsHoldingPipeAreTerminated(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child")
	// The leader exits immediately; its child keeps stdout open.
	spec := sh(`sleep 30 & echo $! > ` + pidFile + `; echo done`)
	start := time.Now()
	res, err := Run(context.Background(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d", res.ExitCode)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Run blocked on a descendant holding the pipe")
	}
	assertDead(t, pidFile)
}

func TestCallbackErrorAborts(t *testing.T) {
	spec := sh(`echo one; sleep 10; echo two`)
	start := time.Now()
	res, _ := Run(context.Background(), spec, func([]byte) error { return errors.New("stop") })
	if res.CallbackErr == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("callback err=%v", res.CallbackErr)
	}
}

func TestRegistryKillStale(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(filepath.Join(dir, "state"), "sleep")
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Path: "/bin/sleep", Args: []string{"30"}, Grace: 200 * time.Millisecond}
	pgidCh := make(chan int, 1)
	spec.OnStart = func(p int) { reg.Add(p); pgidCh <- p }
	done := make(chan struct{})
	go func() { _, _ = Run(context.Background(), spec, nil); close(done) }()
	pgid := <-pgidCh
	if n := reg.KillStale(); n != 1 {
		t.Fatalf("killed %d groups", n)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stale group not killed")
	}
	if GroupAlive(pgid) {
		t.Fatal("group still alive")
	}
}

func assertDead(t *testing.T, pidFile string) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p, err := os.FindProcess(pid)
		if err != nil || p.Signal(syscallZero()) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child %d still alive", pid)
}
