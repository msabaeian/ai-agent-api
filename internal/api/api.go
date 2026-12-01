// Package api implements the REST routes, request validation and response
// types.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/auth"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/httpx"
	"github.com/msabawellis/go-ai-agent/internal/job"
	"github.com/msabawellis/go-ai-agent/internal/storage"
)

// Scheduler is the subset of job.Scheduler the API uses.
type Scheduler interface {
	Notify()
	Cancel(jobID string)
}

// Deps are the server's collaborators.
type Deps struct {
	Config    *config.Config
	Store     *storage.Store
	Scheduler Scheduler
	Executor  job.Executor
	Auth      *auth.Middleware
	Logger    *slog.Logger
}

// Server serves the HTTP API.
type Server struct {
	cfg   *config.Config
	store *storage.Store
	sched Scheduler
	exec  job.Executor
	auth  *auth.Middleware
	log   *slog.Logger
}

// New builds the server.
func New(d Deps) *Server {
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Server{cfg: d.Config, store: d.Store, sched: d.Scheduler, exec: d.Executor, auth: d.Auth, log: log}
}

// Handler returns the full middleware chain and routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions", s.createSession)
	mux.HandleFunc("POST /sessions/{id}/messages", s.addMessage)
	mux.HandleFunc("GET /sessions/{id}", s.getSession)
	mux.HandleFunc("GET /jobs/{id}", s.getJob)
	mux.HandleFunc("GET /jobs/{id}/result", s.getResult)
	mux.HandleFunc("POST /jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("GET /providers", s.providers)
	mux.HandleFunc("GET /permission-profiles", s.profiles)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /ready", s.ready)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, http.StatusNotFound, "NOT_FOUND", "route not found")
	})
	var h http.Handler = mux
	if s.auth != nil {
		protected := s.auth.Wrap(mux)
		// /health is a public liveness probe: no token, bans or rate limits.
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				mux.ServeHTTP(w, r)
				return
			}
			protected.ServeHTTP(w, r)
		})
	}
	return s.recoverer(s.logRequests(h))
}

// ---- middleware ----

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/health" && rec.status == http.StatusOK {
			return
		}
		ip := "unknown"
		if a, err := auth.ClientIP(r, s.cfg.Auth.TrustedProxyPrefixes(), s.cfg.Auth.ClientIPHeader); err == nil {
			ip = a.String()
		}
		s.log.Info("http request", "method", r.Method, "path", redactPath(r.URL.Path), "status", rec.status,
			"duration", time.Since(start).Round(time.Microsecond), "ip", ip)
	})
}

// redactPath keeps route shape; IDs are not secret but are long.
func redactPath(p string) string {
	if len(p) > 128 {
		return p[:128]
	}
	return p
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				s.log.Error("panic in handler", "path", r.URL.Path, "panic", v)
				httpx.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// ---- request helpers ----

type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

func badRequest(code, msg string) *apiError { return &apiError{http.StatusBadRequest, code, msg} }

func writeErr(w http.ResponseWriter, err *apiError) {
	httpx.WriteError(w, err.status, err.code, err.message)
}

// decodeJSON enforces content type, size cap, a strict schema and a single
// JSON object.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) *apiError {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return &apiError{http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json"}
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Server.MaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return &apiError{http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large"}
		}
		return badRequest("INVALID_REQUEST", "request body must be a JSON object matching the schema: "+safeJSONError(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return &apiError{http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large"}
		}
		return badRequest("INVALID_REQUEST", "request body must contain a single JSON object")
	}
	return nil
}

func safeJSONError(err error) string {
	msg := err.Error()
	if strings.HasPrefix(msg, "json: unknown field") {
		return strings.TrimPrefix(msg, "json: ")
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return "field " + te.Field + " has the wrong type"
	}
	return "malformed JSON"
}

func pathID(r *http.Request) (string, bool) {
	id := r.PathValue("id")
	u, err := uuid.Parse(id)
	if err != nil || u.String() != strings.ToLower(id) {
		return "", false
	}
	return u.String(), true
}

func idempotencyKey(r *http.Request) (string, *apiError) {
	k := r.Header.Get("Idempotency-Key")
	if k == "" {
		return "", nil
	}
	if len(k) > 200 {
		return "", badRequest("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must be at most 200 characters")
	}
	for _, c := range k {
		if c > unicode.MaxASCII || !unicode.IsPrint(c) {
			return "", badRequest("INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must be printable ASCII")
		}
	}
	return k, nil
}

func hashRequest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Server) timeoutSeconds(v *int) (int, *apiError) {
	max := int(s.cfg.Workers.MaximumTimeout.D() / time.Second)
	if v == nil {
		return int(s.cfg.Workers.DefaultTimeout.D() / time.Second), nil
	}
	if *v < 1 || *v > max {
		return 0, badRequest("INVALID_TIMEOUT", "timeout_seconds must be between 1 and the server maximum")
	}
	return *v, nil
}

func validatePrompt(p string) *apiError {
	if strings.TrimSpace(p) == "" {
		return badRequest("INVALID_PROMPT", "prompt must not be blank")
	}
	if strings.ContainsRune(p, 0) {
		return badRequest("INVALID_PROMPT", "prompt must not contain NUL characters")
	}
	return nil
}

// providerAvailable checks that a provider is enabled and healthy.
func (s *Server) providerAvailable(ctx context.Context, name string) *apiError {
	if !s.cfg.ProviderEnabled(name) {
		return &apiError{http.StatusServiceUnavailable, "PROVIDER_UNAVAILABLE", "provider is disabled"}
	}
	hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := s.exec.Health(hctx, name); err != nil {
		s.log.Warn("provider health check failed", "provider", name, "err", err)
		return &apiError{http.StatusServiceUnavailable, "PROVIDER_UNAVAILABLE", "provider is not available"}
	}
	return nil
}

func storeErr(err error) *apiError {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return &apiError{http.StatusNotFound, "NOT_FOUND", "not found"}
	case errors.Is(err, storage.ErrQueueFull):
		return &apiError{http.StatusTooManyRequests, "QUEUE_FULL", "the job queue is full; retry later"}
	case errors.Is(err, storage.ErrIdempotencyConflict):
		return &apiError{http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key was already used with a different request"}
	case errors.Is(err, storage.ErrSessionBlocked):
		return &apiError{http.StatusConflict, "SESSION_BLOCKED", "session is blocked pending operator resolution"}
	}
	return &apiError{http.StatusInternalServerError, "INTERNAL_ERROR", "internal error"}
}
