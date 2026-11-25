// Package process runs agent CLIs as subprocesses in their own process group,
// with bounded output capture and graceful-then-forced termination.
package process

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Errors reported in Result.Limit.
var (
	ErrOutputLimit = errors.New("stdout exceeded the configured byte limit")
	ErrLineLimit   = errors.New("a stdout line exceeded the configured byte limit")
)

// Spec describes one subprocess.
type Spec struct {
	Path           string
	Args           []string
	Dir            string
	Env            []string
	Stdin          []byte
	MaxStdoutBytes int64
	MaxLineBytes   int64
	MaxStderrBytes int64
	// Grace is the delay between SIGTERM and SIGKILL.
	Grace time.Duration
	// OnStart and OnExit receive the process group ID (equal to the PID).
	OnStart func(pgid int)
	OnExit  func(pgid int)
}

// Result describes how the subprocess ended.
type Result struct {
	// ExitCode is -1 when the process was killed by a signal.
	ExitCode        int
	Stderr          string
	StderrTruncated bool
	// Limit is ErrOutputLimit or ErrLineLimit when output caps were hit.
	Limit error
	// CallbackErr is the first error returned by the line callback.
	CallbackErr error
	// Terminated is true when this package signalled the process group.
	Terminated bool
	Duration   time.Duration
}

// LineFunc receives each complete stdout line without the trailing newline.
// The slice is only valid during the call.
type LineFunc func(line []byte) error

// Run starts the process, feeds stdin, streams stdout lines to onLine and
// waits for exit. It returns an error only if the process could not start.
// Cancelling ctx terminates the whole process group.
func Run(ctx context.Context, spec Spec, onLine LineFunc) (Result, error) {
	start := time.Now()
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdin = bytes.NewReader(spec.Stdin)
	setProcAttr(cmd)

	outR, outW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return Result{}, err
	}
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{outR, outW, errR, errW} {
			_ = f.Close()
		}
		return Result{}, err
	}
	_ = outW.Close()
	_ = errW.Close()
	pgid := cmd.Process.Pid
	if spec.OnStart != nil {
		spec.OnStart(pgid)
	}
	if spec.OnExit != nil {
		defer spec.OnExit(pgid)
	}

	var res Result
	var mu sync.Mutex
	grace := spec.Grace
	if grace <= 0 {
		grace = 10 * time.Second
	}

	termOnce := sync.Once{}
	termDone := make(chan struct{})
	terminate := func() {
		termOnce.Do(func() {
			mu.Lock()
			res.Terminated = true
			mu.Unlock()
			go func() {
				defer close(termDone)
				terminateGroup(pgid, grace)
			}()
		})
	}

	// Drain stdout.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		limitErr, cbErr := readLines(outR, spec.MaxStdoutBytes, spec.MaxLineBytes, onLine, terminate)
		mu.Lock()
		res.Limit = limitErr
		res.CallbackErr = cbErr
		mu.Unlock()
	}()
	// Drain stderr.
	var stderr bytes.Buffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		trunc := copyBounded(&stderr, errR, spec.MaxStderrBytes)
		mu.Lock()
		res.StderrTruncated = trunc
		mu.Unlock()
	}()

	// Watch for cancellation.
	exited := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			terminate()
		case <-exited:
		}
	}()

	_ = cmd.Wait() // exit status read from ProcessState below
	close(exited)

	// The leader has exited. Descendants in the group may still hold the
	// pipes open; give them a moment, then terminate the group.
	readersDone := func() bool {
		select {
		case <-stdoutDone:
		default:
			return false
		}
		select {
		case <-stderrDone:
			return true
		default:
			return false
		}
	}
	waitReaders := func(d time.Duration) bool {
		deadline := time.After(d)
		for {
			if readersDone() {
				return true
			}
			select {
			case <-deadline:
				return readersDone()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	if groupAlive(pgid) {
		// Stray descendants: they belong to this job, so stop them.
		terminate()
	}
	if !waitReaders(time.Second) {
		terminate()
		if !waitReaders(grace + time.Second) {
			_ = outR.Close()
			_ = errR.Close()
		}
	}
	<-stdoutDone
	<-stderrDone
	_ = outR.Close()
	_ = errR.Close()
	mu.Lock()
	terminated := res.Terminated
	mu.Unlock()
	if terminated {
		<-termDone
	}

	res.ExitCode = cmd.ProcessState.ExitCode()
	res.Stderr = stderr.String()
	res.Duration = time.Since(start)
	return res, nil
}

// readLines reads newline-delimited output with a total cap and a per-line
// cap. After a cap is hit or the callback fails it keeps draining (and
// discarding) so the child never blocks on a full pipe.
func readLines(r io.Reader, maxTotal, maxLine int64, onLine LineFunc, onAbort func()) (limitErr, cbErr error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var total int64
	var line []byte
	aborted := false
	abort := func() {
		if !aborted {
			aborted = true
			onAbort()
		}
	}
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			total += int64(len(chunk))
			if !aborted {
				if maxTotal > 0 && total > maxTotal {
					limitErr = ErrOutputLimit
					abort()
				} else if maxLine > 0 && int64(len(line)+len(chunk)) > maxLine+1 {
					limitErr = ErrLineLimit
					abort()
				} else {
					line = append(line, chunk...)
				}
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !aborted && len(line) > 0 && (err == nil || err == io.EOF) {
			l := bytes.TrimRight(line, "\r\n")
			if len(l) > 0 && onLine != nil {
				if e := onLine(l); e != nil && cbErr == nil {
					cbErr = e
					abort()
				}
			}
		}
		line = line[:0]
		if err != nil {
			return limitErr, cbErr
		}
	}
}

// copyBounded copies up to max bytes into dst, discarding the rest.
func copyBounded(dst *bytes.Buffer, r io.Reader, max int64) bool {
	if max <= 0 {
		max = 256 << 10
	}
	n, _ := io.Copy(dst, io.LimitReader(r, max))
	extra, _ := io.Copy(io.Discard, r)
	return n >= max && extra > 0
}
