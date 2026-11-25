package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
)

// Server is the execution worker's IPC listener.
type Server struct {
	cfg      *config.Config
	registry *agent.Registry
	log      *slog.Logger
	allowed  map[int]bool

	mu   sync.Mutex
	ln   net.Listener
	jobs sync.WaitGroup
}

// NewServer creates a worker server.
func NewServer(cfg *config.Config, registry *agent.Registry, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	allowed := map[int]bool{}
	for _, u := range cfg.Workers.AllowedPeerUIDs {
		allowed[u] = true
	}
	if len(allowed) == 0 {
		allowed[os.Getuid()] = true
	}
	return &Server{cfg: cfg, registry: registry, log: log, allowed: allowed}
}

// Listen creates the socket with restrictive permissions. A stale socket
// file is removed only if nothing answers on it.
func (s *Server) Listen() error {
	path := s.cfg.Workers.Socket
	if path == "" {
		return errors.New("workers.socket is not configured")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	if _, err := os.Lstat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = c.Close()
			return errors.New("another worker is already listening on the socket")
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove stale socket: %w", err)
		}
	}
	// Restrict permissions from creation; the umask covers the bind window.
	ln, err := listenUnixRestricted(path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, os.FileMode(s.cfg.Workers.SocketMode)); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod socket: %w", err)
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	return nil
}

// Serve accepts connections until ctx is cancelled, then waits for running
// jobs to report (they are terminated and reported as interrupted).
func (s *Server) Serve(ctx context.Context) error {
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		return errors.New("Listen must be called before Serve")
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	s.log.Info("worker listening", "socket", s.cfg.Workers.Socket)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				s.jobs.Wait()
				_ = os.Remove(s.cfg.Workers.Socket)
				return nil
			}
			s.log.Warn("accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		uc, ok := c.(*net.UnixConn)
		if !ok {
			_ = c.Close()
			continue
		}
		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			s.handle(ctx, uc)
		}()
	}
}

func (s *Server) handle(srvCtx context.Context, c *net.UnixConn) {
	defer func() { _ = c.Close() }()
	uid, err := peerUID(c)
	if err != nil || !s.allowed[uid] {
		s.log.Warn("rejected ipc peer", "uid", uid, "err", err)
		return
	}
	cd := newCodec(c, MaxRequestMessageBytes)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := cd.read()
	if err != nil {
		s.log.Warn("bad ipc request", "err", err)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	switch first.Type {
	case MsgHealth:
		msg := Message{Type: MsgHealthResult, OK: true}
		p, err := s.registry.Get(first.Provider)
		if err == nil {
			hctx, cancel := context.WithTimeout(srvCtx, 20*time.Second)
			err = p.Health(hctx)
			cancel()
		}
		if err != nil {
			msg.OK = false
			msg.Error = err.Error()
		}
		_ = cd.write(msg)
	case MsgExecute:
		s.execute(srvCtx, cd, first)
	default:
		_ = cd.write(Message{Type: MsgError, Error: "unsupported message type"})
	}
}

// validate checks IPC-level invariants before the provider's own checks.
func (s *Server) validate(m Message) (agent.Provider, error) {
	if m.Request == nil {
		return nil, errors.New("missing request")
	}
	p, err := s.registry.Get(m.Provider)
	if err != nil {
		return nil, err
	}
	r := m.Request
	if _, err := uuid.Parse(r.JobID); err != nil {
		return nil, errors.New("invalid job id")
	}
	if _, err := uuid.Parse(r.SessionID); err != nil {
		return nil, errors.New("invalid session id")
	}
	if r.MaxTurns < 1 || r.MaxTurns > s.cfg.Providers.Claude.MaxTurns {
		return nil, errors.New("max turns outside the worker's limit")
	}
	if r.Timeout <= 0 || r.Timeout > s.cfg.Workers.MaximumTimeout.D() {
		return nil, errors.New("timeout outside the worker's limit")
	}
	if r.RawOutputPath != "" {
		dir := s.cfg.Storage.RawOutputDir
		if dir == "" || filepath.Dir(filepath.Clean(r.RawOutputPath)) != dir || !strings.HasSuffix(r.RawOutputPath, ".jsonl") {
			return nil, errors.New("raw output path is outside the worker's raw output directory")
		}
	}
	return p, nil
}

func (s *Server) execute(srvCtx context.Context, cd *codec, m Message) {
	p, err := s.validate(m)
	if err != nil {
		s.log.Warn("rejected execution request", "err", err)
		_ = cd.write(Message{Type: MsgError, Error: err.Error()})
		return
	}
	req := *m.Request
	log := s.log.With("job_id", req.JobID, "session_id", req.SessionID)
	jobCtx, cancel := context.WithCancelCause(srvCtx)
	defer cancel(nil)

	errAPIGone := errors.New("api connection closed")
	errCancel := errors.New("cancel requested")
	acks := make(chan Message, 1)
	go func() {
		for {
			msg, err := cd.read()
			if err != nil {
				cancel(errAPIGone)
				return
			}
			switch msg.Type {
			case MsgCancel:
				cancel(errCancel)
			case MsgSessionAck:
				select {
				case acks <- msg:
				default:
				}
			}
		}
	}()

	obs := agent.ObserverFunc(func(nativeID string) error {
		if err := cd.write(Message{Type: MsgSessionStarted, NativeSessionID: nativeID}); err != nil {
			return err
		}
		select {
		case ack := <-acks:
			if ack.Error != "" {
				return errors.New(ack.Error)
			}
			return nil
		case <-time.After(15 * time.Second):
			return errors.New("timed out waiting for session acknowledgement")
		case <-jobCtx.Done():
			return context.Cause(jobCtx)
		}
	})

	log.Info("worker executing job", "provider", p.Name())
	res, err := p.Execute(jobCtx, req, obs)
	if err != nil {
		res = agent.ExecutionResult{ErrorCode: agent.ErrInternal, ErrorMessage: "provider error"}
		log.Error("provider execute", "err", err)
	}
	if srvCtx.Err() != nil && res.Failed() {
		res.ErrorCode = agent.ErrInterrupted
		res.ErrorMessage = "worker shut down while the job was running"
	}
	if errors.Is(context.Cause(jobCtx), errAPIGone) {
		log.Warn("api disconnected; job terminated")
		return
	}
	if err := cd.write(Message{Type: MsgResult, Result: &res}); err != nil {
		log.Warn("send result", "err", err)
	}
}
