// Package agent defines the provider abstraction shared by every CLI agent
// adapter, plus the registry used to look providers up by name.
package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Provider executes prompts through one agent CLI. Each CLI adapter lives in
// its own package under internal/agent (claude, opencode) and implements
// this interface; the scheduler, worker and API only use this interface and
// the provider-neutral request and result types below.
type Provider interface {
	Name() string
	Capabilities() Capabilities
	Health(ctx context.Context) error
	Execute(ctx context.Context, req ExecutionRequest, observer Observer) (ExecutionResult, error)
}

// Observer receives events while a job runs.
type Observer interface {
	// OnSessionStarted is called as soon as the provider reports its native
	// session ID. Implementations must persist it before returning.
	OnSessionStarted(nativeID string) error
}

// ObserverFunc adapts a function to Observer.
type ObserverFunc func(nativeID string) error

// OnSessionStarted implements Observer.
func (f ObserverFunc) OnSessionStarted(id string) error { return f(id) }

// Capabilities describes what a provider supports.
type Capabilities struct {
	Resume         bool `json:"resume"`
	ModelSelection bool `json:"model_selection"`
	BrowserControl bool `json:"browser_control"`
	UsageReporting bool `json:"usage_reporting"`
}

// ExecutionRequest is the provider-neutral description of one job.
type ExecutionRequest struct {
	JobID             string        `json:"job_id"`
	SessionID         string        `json:"session_id"`
	NativeSessionID   string        `json:"native_session_id"`
	Model             string        `json:"model"`
	Prompt            string        `json:"prompt"`
	Project           string        `json:"project"`
	WorkingDirectory  string        `json:"working_directory"`
	PermissionProfile string        `json:"permission_profile"`
	Resume            bool          `json:"resume"`
	BrowserEnabled    bool          `json:"browser_enabled"`
	Timeout           time.Duration `json:"timeout"`
	MaxTurns          int           `json:"max_turns"`
	// Effort is the reasoning effort level, or "" for the CLI default.
	Effort string `json:"effort,omitempty"`
	// RawOutputPath, when set, asks the provider to save bounded raw output
	// to this file with owner-only permissions.
	RawOutputPath string `json:"raw_output_path,omitempty"`
}

// ExecutionResult is the provider-neutral outcome of one job.
type ExecutionResult struct {
	NativeSessionID string   `json:"native_session_id"`
	Answer          string   `json:"answer"`
	InputTokens     *int64   `json:"input_tokens"`
	OutputTokens    *int64   `json:"output_tokens"`
	CostUSD         *float64 `json:"cost_usd"`
	DurationMS      int64    `json:"duration_ms"`
	ExitCode        *int     `json:"exit_code"`
	ErrorCode       string   `json:"error_code"`
	ErrorMessage    string   `json:"error_message"`
}

// Failed reports whether the result carries an error.
func (r ExecutionResult) Failed() bool { return r.ErrorCode != "" }

// Normalized error codes.
const (
	ErrAuthenticationRequired = "AUTHENTICATION_REQUIRED"
	ErrModelUnavailable       = "MODEL_UNAVAILABLE"
	ErrRateLimited            = "RATE_LIMITED"
	ErrSessionNotFound        = "SESSION_NOT_FOUND"
	ErrPermissionDenied       = "PERMISSION_DENIED"
	ErrBrowserUnavailable     = "BROWSER_UNAVAILABLE"
	ErrUserActionRequired     = "USER_ACTION_REQUIRED"
	ErrExecutionTimeout       = "EXECUTION_TIMEOUT"
	ErrOutputLimitExceeded    = "OUTPUT_LIMIT_EXCEEDED"
	ErrInvalidProviderOutput  = "INVALID_PROVIDER_OUTPUT"
	ErrProcessFailed          = "PROCESS_FAILED"
	ErrMaxTurns               = "MAX_TURNS_EXCEEDED"
	ErrCancelled              = "CANCELLED"
	ErrInterrupted            = "INTERRUPTED"
	ErrProfileRevoked         = "PROFILE_REVOKED"
	ErrProviderUnavailable    = "PROVIDER_UNAVAILABLE"
	ErrInternal               = "INTERNAL_ERROR"
)

// ErrUnknownProvider is returned for unregistered provider names.
var ErrUnknownProvider = errors.New("unknown provider")

// Registry holds enabled providers.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{providers: map[string]Provider{}} }

// Register adds a provider; duplicate names are an error.
func (r *Registry) Register(p Provider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.providers[p.Name()]; dup {
		return fmt.Errorf("provider %q already registered", p.Name())
	}
	r.providers[p.Name()] = p
	return nil
}

// Get returns a provider by name.
func (r *Registry) Get(name string) (Provider, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	if !ok {
		return nil, ErrUnknownProvider
	}
	return p, nil
}

// Names returns registered provider names, sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.providers))
	for n := range r.providers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
