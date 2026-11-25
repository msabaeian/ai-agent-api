// Package job implements the durable scheduler: it claims queued jobs from
// SQLite, enforces session/workspace/browser locks, runs them through an
// Executor and persists terminal results.
package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/storage"
)

// Executor runs a job on some provider, in-process or through the worker.
type Executor interface {
	Execute(ctx context.Context, provider string, req agent.ExecutionRequest, obs agent.Observer) (agent.ExecutionResult, error)
	Health(ctx context.Context, provider string) error
}

// LocalExecutor runs providers inside the current process.
type LocalExecutor struct{ Registry *agent.Registry }

// Execute implements Executor.
func (l LocalExecutor) Execute(ctx context.Context, provider string, req agent.ExecutionRequest, obs agent.Observer) (agent.ExecutionResult, error) {
	p, err := l.Registry.Get(provider)
	if err != nil {
		return agent.ExecutionResult{}, err
	}
	return p.Execute(ctx, req, obs)
}

// Health implements Executor.
func (l LocalExecutor) Health(ctx context.Context, provider string) error {
	p, err := l.Registry.Get(provider)
	if err != nil {
		return err
	}
	return p.Health(ctx)
}

var (
	errCancelRequested = errors.New("cancel requested")
	errTimeout         = errors.New("job timeout")
	errShutdown        = errors.New("server shutting down")
)

// Scheduler dispatches queued jobs to the executor.
type Scheduler struct {
	store *storage.Store
	exec  Executor
	cfg   *config.Config
	log   *slog.Logger

	wake    chan struct{}
	mu      sync.Mutex
	running map[string]context.CancelCauseFunc
	wg      sync.WaitGroup

	base       context.Context
	cancelBase context.CancelCauseFunc
	loopDone   chan struct{}
}

// New creates a scheduler. Call Start to begin dispatching.
func New(store *storage.Store, exec Executor, cfg *config.Config, log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{
		store:   store,
		exec:    exec,
		cfg:     cfg,
		log:     log,
		wake:    make(chan struct{}, 1),
		running: map[string]context.CancelCauseFunc{},
	}
}

// Start begins the dispatch loop. Job contexts derive from the scheduler's
// own lifecycle, never from an HTTP request.
func (s *Scheduler) Start() {
	s.base, s.cancelBase = context.WithCancelCause(context.Background())
	s.loopDone = make(chan struct{})
	go s.loop()
}

// Notify wakes the dispatcher. Polling recovers missed notifications.
func (s *Scheduler) Notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Cancel signals a running job. It is a no-op for jobs not running here.
func (s *Scheduler) Cancel(jobID string) {
	s.mu.Lock()
	cancel := s.running[jobID]
	s.mu.Unlock()
	if cancel != nil {
		cancel(errCancelRequested)
	}
}

// Running returns the number of jobs currently executing.
func (s *Scheduler) Running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

// Stop stops dispatching, terminates running jobs (they become
// interrupted) and waits for them to finish or ctx to expire.
func (s *Scheduler) Stop(ctx context.Context) error {
	if s.cancelBase == nil {
		return nil
	}
	s.cancelBase(errShutdown)
	<-s.loopDone
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) loop() {
	defer close(s.loopDone)
	ticker := time.NewTicker(s.cfg.Workers.PollInterval.D())
	defer ticker.Stop()
	for {
		s.dispatch()
		select {
		case <-s.base.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

func (s *Scheduler) dispatch() {
	for {
		if s.base.Err() != nil || s.Running() >= s.cfg.Workers.Concurrency {
			return
		}
		job, sess, err := s.store.ClaimNext(s.base, s.cfg.Workers.MaxBrowserJobs)
		if err != nil {
			if s.base.Err() == nil {
				s.log.Error("claim job", "err", err)
			}
			return
		}
		if job == nil {
			return
		}
		ctx, cancel := context.WithCancelCause(s.base)
		s.mu.Lock()
		s.running[job.ID] = cancel
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.running, job.ID)
				s.mu.Unlock()
				cancel(nil)
				s.Notify()
			}()
			s.run(ctx, job, sess)
		}()
	}
}

func (s *Scheduler) run(ctx context.Context, job *storage.Job, sess *storage.Session) {
	log := s.log.With("job_id", job.ID, "session_id", sess.ID, "sequence", job.Sequence)
	start := time.Now()
	log.Info("job started", "provider", sess.Provider, "model", sess.Model, "profile", sess.PermissionProfile, "browser", sess.BrowserEnabled)

	// A cancel may have landed between the claim and registration.
	if cur, err := s.store.GetJob(ctx, job.ID); err == nil && cur.CancelRequested {
		s.Cancel(job.ID)
	}

	timeout := time.Duration(job.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = s.cfg.Workers.DefaultTimeout.D()
	}
	tctx, cancelT := context.WithTimeoutCause(ctx, timeout, errTimeout)
	defer cancelT()

	view, _ := s.cfg.Provider(sess.Provider) // a disabled provider fails in the executor
	confirmed := sess.NativeState == storage.NativeConfirmed
	var confirmMu sync.Mutex
	obs := agent.ObserverFunc(func(nativeID string) error {
		confirmMu.Lock()
		defer confirmMu.Unlock()
		// Persist even if the job is being cancelled.
		pctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.store.ConfirmNativeSession(pctx, sess.ID, nativeID); err != nil {
			return err
		}
		confirmed = true
		return nil
	})

	req := agent.ExecutionRequest{
		JobID:             job.ID,
		SessionID:         sess.ID,
		NativeSessionID:   sess.NativeSessionID,
		Model:             sess.Model,
		Prompt:            job.Prompt,
		Project:           sess.Project,
		WorkingDirectory:  sess.WorkingDirectory,
		PermissionProfile: sess.PermissionProfile,
		Resume:            sess.NativeState == storage.NativeConfirmed,
		BrowserEnabled:    sess.BrowserEnabled,
		Timeout:           timeout,
		MaxTurns:          view.MaxTurns,
		Effort:            sess.Effort,
	}
	if s.cfg.Storage.SaveRawOutput {
		req.RawOutputPath = filepath.Join(s.cfg.Storage.RawOutputDir, job.ID+".jsonl")
		if err := s.store.SetRawOutputPath(ctx, job.ID, req.RawOutputPath); err != nil {
			log.Warn("record raw output path", "err", err)
		}
	}

	var res agent.ExecutionResult
	if _, ok := s.cfg.PermissionProfiles[sess.PermissionProfile]; !ok {
		// Fail closed when a profile was removed after the session started.
		res = agent.ExecutionResult{ErrorCode: agent.ErrProfileRevoked, ErrorMessage: "permission profile is no longer configured"}
	} else {
		if v := PolicyVersion(s.cfg, sess.Provider, sess.PermissionProfile); v != sess.PolicyVersion {
			log.Warn("permission profile changed since session creation; using current policy", "profile", sess.PermissionProfile)
		}
		var err error
		res, err = s.exec.Execute(tctx, sess.Provider, req, obs)
		if err != nil {
			log.Error("executor failed", "err", err)
			res = agent.ExecutionResult{ErrorCode: agent.ErrProviderUnavailable, ErrorMessage: "execution worker unavailable"}
		}
	}

	f := classify(res, context.Cause(tctx))
	if res.CostUSD != nil && view.CumulativeCost {
		f.CostUSD, f.SessionReportedCostUSD = perJobCost(*res.CostUSD, sess.ReportedCostUSD)
	}
	confirmMu.Lock()
	isConfirmed := confirmed
	confirmMu.Unlock()
	switch {
	case f.Status == storage.StatusInterrupted:
		f.BlockReason = "a job was interrupted by server shutdown; side effects are unknown"
	case !isConfirmed && res.ExitCode != nil:
		f.BlockReason = "the provider never confirmed the native session; resolve before continuing"
	case res.ErrorCode == agent.ErrSessionNotFound:
		f.BlockReason = "the provider no longer has this native session"
	}

	fctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	applied, err := s.store.FinishJob(fctx, job.ID, f)
	if err != nil {
		log.Error("persist job result", "err", err)
		return
	}
	attrs := []any{"status", f.Status, "duration", time.Since(start).Round(time.Millisecond), "applied", applied}
	if f.ErrorCode != "" {
		attrs = append(attrs, "error_code", f.ErrorCode)
	}
	if f.BlockReason != "" {
		attrs = append(attrs, "session_blocked", true)
	}
	log.Info("job finished", attrs...)
}

// classify turns an execution result and the job context cause into a
// terminal state. A successful result always wins over a late cancel.
func classify(res agent.ExecutionResult, cause error) storage.Finish {
	f := storage.Finish{
		Answer:       res.Answer,
		ErrorCode:    res.ErrorCode,
		ErrorMessage: res.ErrorMessage,
		ExitCode:     res.ExitCode,
		InputTokens:  res.InputTokens,
		OutputTokens: res.OutputTokens,
		CostUSD:      res.CostUSD,
	}
	if res.DurationMS > 0 {
		d := res.DurationMS
		f.DurationMS = &d
	}
	switch {
	case !res.Failed():
		f.Status = storage.StatusCompleted
	case errors.Is(cause, errShutdown) || res.ErrorCode == agent.ErrInterrupted:
		f.Status = storage.StatusInterrupted
		f.ErrorCode = agent.ErrInterrupted
		f.ErrorMessage = "server shut down while the job was running"
	case errors.Is(cause, errCancelRequested) || res.ErrorCode == agent.ErrCancelled:
		f.Status = storage.StatusCancelled
		f.ErrorCode = agent.ErrCancelled
		if f.ErrorMessage == "" {
			f.ErrorMessage = "cancelled"
		}
	case errors.Is(cause, errTimeout) || res.ErrorCode == agent.ErrExecutionTimeout:
		f.Status = storage.StatusTimedOut
		f.ErrorCode = agent.ErrExecutionTimeout
		f.ErrorMessage = "execution exceeded the job timeout"
	default:
		f.Status = storage.StatusFailed
	}
	return f
}

// perJobCost converts a cumulative session total into this job's share. If
// the total went down (a fresh native session), the whole total is used.
func perJobCost(total float64, previous *float64) (job *float64, sessionTotal *float64) {
	t := total
	j := total
	if previous != nil && total >= *previous {
		j = total - *previous
	}
	// Remove float noise such as 0.00012396999999999994.
	j = math.Round(j*1e8) / 1e8
	return &j, &t
}

// PolicyVersion fingerprints a profile's settings file so sessions record
// which policy they were created under.
func PolicyVersion(cfg *config.Config, provider, profile string) string {
	p, ok := cfg.PermissionProfiles[profile]
	if !ok {
		return ""
	}
	v, err := fileDigest(p.PolicyFile(provider))
	if err != nil {
		return "unreadable"
	}
	return fmt.Sprintf("%s:%t", v, p.Browser)
}
