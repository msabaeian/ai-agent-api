// Package app wires configuration, storage, scheduler, executor and HTTP
// server together for the serve and worker subcommands.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/agent/claude"
	"github.com/msabawellis/go-ai-agent/internal/agent/opencode"
	"github.com/msabawellis/go-ai-agent/internal/api"
	"github.com/msabawellis/go-ai-agent/internal/auth"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/job"
	"github.com/msabawellis/go-ai-agent/internal/process"
	"github.com/msabawellis/go-ai-agent/internal/storage"
	"github.com/msabawellis/go-ai-agent/internal/worker"
)

// API is a fully wired API server.
type API struct {
	Config    *config.Config
	Store     *storage.Store
	Scheduler *job.Scheduler
	Handler   http.Handler
	log       *slog.Logger
	registry  *process.Registry
}

// NewProviderRegistry builds the enabled providers for in-process or worker
// execution.
func NewProviderRegistry(cfg *config.Config, procs *process.Registry) (*agent.Registry, error) {
	reg := agent.NewRegistry()
	if *cfg.Providers.Claude.Enabled {
		if err := reg.Register(claude.New(cfg, procs)); err != nil {
			return nil, err
		}
	}
	if *cfg.Providers.Opencode.Enabled {
		if err := reg.Register(opencode.New(cfg, procs)); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// BuildAPI opens storage and wires the API. token is the bearer token.
func BuildAPI(cfg *config.Config, token string, log *slog.Logger) (*API, error) {
	if log == nil {
		log = slog.Default()
	}
	store, err := storage.Open(cfg.Database.Path, cfg.Database.BusyTimeout.D())
	if err != nil {
		return nil, err
	}
	a := &API{Config: cfg, Store: store, log: log}

	var exec job.Executor
	if cfg.Workers.Socket != "" {
		exec = worker.NewClient(cfg.Workers.Socket, cfg.Workers.TerminationGrace.D())
		log.Info("using execution worker", "socket", cfg.Workers.Socket)
	} else {
		procs, err := process.NewRegistry(cfg.Workers.StateDir, cfg.Providers.Claude.Executable)
		if err != nil {
			_ = store.Close()
			return nil, err
		}
		a.registry = procs
		reg, err := NewProviderRegistry(cfg, procs)
		if err != nil {
			_ = store.Close()
			return nil, err
		}
		exec = job.LocalExecutor{Registry: reg}
		log.Info("running jobs in-process (no worker socket configured)")
	}
	a.Scheduler = job.New(store, exec, cfg, log)
	mw := auth.NewMiddleware(cfg.Auth, auth.NewVerifier(token), store, log)
	for prov, names := range cfg.ProfilesMissingPolicy() {
		log.Warn("permission profiles cannot be used with this provider until they set "+config.PolicyKey(prov),
			"provider", prov, "profiles", names)
	}
	a.Handler = api.New(api.Deps{Config: cfg, Store: store, Scheduler: a.Scheduler, Executor: exec, Auth: mw, Logger: log}).Handler()
	return a, nil
}

// Start recovers state from a previous run and starts the scheduler.
func (a *API) Start(ctx context.Context) error {
	// Terminate orphaned in-process agent groups before marking jobs
	// interrupted. In worker mode the worker does this at its own startup,
	// and dropped IPC connections already terminate their jobs.
	if n := a.registry.KillStale(); n > 0 {
		a.log.Warn("terminated orphaned agent processes", "count", n)
	}
	n, err := a.Store.RecoverInterrupted(ctx)
	if err != nil {
		return fmt.Errorf("recover jobs: %w", err)
	}
	if n > 0 {
		a.log.Warn("marked jobs interrupted after restart; their sessions are blocked", "count", n)
	}
	a.Scheduler.Start()
	return nil
}

// Close stops the scheduler and closes storage.
func (a *API) Close(ctx context.Context) error {
	err := a.Scheduler.Stop(ctx)
	return errors.Join(err, a.Store.Close())
}

// maintenance purges expired idempotency keys and bans.
func (a *API) maintenance(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := a.Store.PurgeIdempotency(ctx); err == nil && n > 0 {
			a.log.Info("purged idempotency keys", "count", n)
		}
		if n, err := a.Store.PurgeExpiredBans(ctx); err == nil && n > 0 {
			a.log.Info("purged expired bans", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Serve runs the HTTP API until ctx is cancelled.
func Serve(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	token, err := auth.LoadToken(cfg.Auth)
	if err != nil {
		return err
	}
	a, err := BuildAPI(cfg, token, log)
	if err != nil {
		return err
	}
	if err := a.Start(ctx); err != nil {
		_ = a.Store.Close()
		return err
	}
	go a.maintenance(ctx)

	addr := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           a.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = a.Close(context.Background())
		return err
	}
	log.Info("api listening", "addr", ln.Addr().String())
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			_ = a.Close(context.Background())
			return err
		}
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout.D())
	defer cancel()
	err = srv.Shutdown(sctx)
	return errors.Join(err, a.Close(sctx))
}

// RunWorker runs the execution worker until ctx is cancelled.
func RunWorker(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	procs, err := process.NewRegistry(cfg.Workers.StateDir, cfg.Providers.Claude.Executable)
	if err != nil {
		return err
	}
	if n := procs.KillStale(); n > 0 {
		log.Warn("terminated orphaned agent processes", "count", n)
	}
	reg, err := NewProviderRegistry(cfg, procs)
	if err != nil {
		return err
	}
	srv := worker.NewServer(cfg, reg, log)
	if err := srv.Listen(); err != nil {
		return err
	}
	return srv.Serve(ctx)
}
