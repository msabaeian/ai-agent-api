package opencode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/agent/cliutil"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/process"
)

// maxStepsText is what opencode 2.4.1 answers when the step limit ends a run.
const maxStepsText = "Maximum steps for this agent have been reached"

// Name is the provider identifier.
const Name = config.ProviderOpencode

// Provider runs the opencode CLI.
type Provider struct {
	full       *config.Config
	cfg        config.OpencodeConfig
	grace      time.Duration
	registry   *process.Registry
	denyEnv    map[string]bool
	configHome string
	database   string
	// browserProfile is the dedicated Chrome profile directory that
	// replaces BrowserProfileToken in profile configs.
	browserProfile string

	healthMu  sync.Mutex
	healthAt  time.Time
	healthErr error
	healthTTL time.Duration
}

// New builds the provider from configuration. registry may be nil.
func New(cfg *config.Config, registry *process.Registry) *Provider {
	p := &Provider{
		full:      cfg,
		cfg:       cfg.Providers.Opencode,
		grace:     cfg.Workers.TerminationGrace.D(),
		registry:  registry.WithExecutable(cfg.Providers.Opencode.Executable),
		denyEnv:   cliutil.DenyToken(cfg),
		healthTTL: 30 * time.Second,
	}
	base := cfg.Workers.StateDir
	if base == "" {
		base = filepath.Dir(cfg.Database.Path)
	}
	if *p.cfg.IsolateUserConfig {
		p.configHome = filepath.Join(base, "opencode-config-home")
	}
	p.browserProfile = p.cfg.BrowserProfileDir
	if p.browserProfile == "" {
		p.browserProfile = filepath.Join(base, "opencode-chrome-profile")
	}
	if db := p.cfg.Database; db != "" && db != "shared" {
		p.database = db
	}
	return p
}

// Name implements agent.Provider.
func (p *Provider) Name() string { return Name }

// Capabilities implements agent.Provider.
func (p *Provider) Capabilities() agent.Capabilities {
	return agent.Capabilities{Resume: true, ModelSelection: true, BrowserControl: p.cfg.BrowserEnabled, UsageReporting: true}
}

// Health checks that the executable resolves and answers --version.
func (p *Provider) Health(ctx context.Context) error {
	p.healthMu.Lock()
	defer p.healthMu.Unlock()
	if !p.healthAt.IsZero() && time.Since(p.healthAt) < p.healthTTL {
		return p.healthErr
	}
	p.healthErr = p.version(ctx)
	p.healthAt = time.Now()
	return p.healthErr
}

func (p *Provider) version(ctx context.Context) error {
	exe, err := exec.LookPath(p.cfg.Executable)
	if err != nil {
		return errors.New("opencode executable not found")
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.HealthCheckTimeout.D())
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.Env = p.env()
	if out, err := cmd.Output(); err != nil || len(bytes.TrimSpace(out)) == 0 {
		return errors.New("opencode --version failed")
	}
	return nil
}

func (p *Provider) env() []string {
	env := cliutil.Env(p.cfg.ExtraEnv, p.denyEnv)
	env = cliutil.SetEnv(env, "OPENCODE_DISABLE_AUTOUPDATE", "1")
	if p.configHome != "" {
		env = cliutil.SetEnv(env, "XDG_CONFIG_HOME", p.configHome)
		// opencode also reads Claude Code's ~/.claude/CLAUDE.md and skills.
		env = cliutil.SetEnv(env, "OPENCODE_DISABLE_CLAUDE_CODE", "1")
	}
	if p.database != "" {
		env = cliutil.SetEnv(env, "OPENCODE_DB", p.database)
	}
	return env
}

// Execute implements agent.Provider.
func (p *Provider) Execute(ctx context.Context, req agent.ExecutionRequest, obs agent.Observer) (agent.ExecutionResult, error) {
	start := time.Now()
	policy, code, err := cliutil.CheckRequest(p.full, Name, req)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: code, ErrorMessage: err.Error()}, nil
	}
	if req.MaxTurns < 1 {
		req.MaxTurns = p.cfg.MaxSteps
	}
	args, err := BuildArgs(req, OptionsFromConfig(p.cfg))
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrInternal, ErrorMessage: err.Error()}, nil
	}
	content, err := ConfigContent(p.cfg.BaseConfig, policy, p.cfg.Agent, req.MaxTurns)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrProfileRevoked, ErrorMessage: err.Error()}, nil
	}
	content, sharedProfile, err := WithBrowserProfile(content, p.browserProfile)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrBrowserUnavailable, ErrorMessage: err.Error()}, nil
	}
	exe, err := exec.LookPath(p.cfg.Executable)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrProviderUnavailable, ErrorMessage: "opencode executable not found"}, nil
	}
	for _, dir := range []string{p.configHome, dirOf(p.database)} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return agent.ExecutionResult{ErrorCode: agent.ErrInternal, ErrorMessage: "cannot create opencode state directory"}, nil
		}
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	if sharedProfile {
		// One Chrome per profile directory: wait for other browser jobs
		// (in any process) that use the same profile.
		if err := os.MkdirAll(p.browserProfile, 0o700); err != nil {
			return agent.ExecutionResult{ErrorCode: agent.ErrBrowserUnavailable, ErrorMessage: "cannot create the browser profile directory"}, nil
		}
		unlock, err := lockFile(ctx, p.browserProfile+".lock")
		if err != nil {
			code := agent.ErrBrowserUnavailable
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				code = agent.ErrExecutionTimeout
			case errors.Is(ctx.Err(), context.Canceled):
				code = agent.ErrCancelled
			}
			return agent.ExecutionResult{ErrorCode: code, ErrorMessage: "waiting for another browser job: " + err.Error()}, nil
		}
		defer unlock()
	}
	raw := cliutil.OpenRaw(req.RawOutputPath)
	if raw != nil {
		defer func() { _ = raw.Close() }()
	}

	var stream Stream
	onLine := func(line []byte) error {
		if raw != nil {
			_, _ = raw.Write(line)
			_, _ = raw.Write([]byte{'\n'})
		}
		if id := stream.Feed(line); id != "" && obs != nil {
			if err := obs.OnSessionStarted(id); err != nil {
				return fmt.Errorf("persist native session: %w", err)
			}
		}
		return nil
	}
	spec := process.Spec{
		Path:           exe,
		Args:           args,
		Dir:            req.WorkingDirectory,
		Env:            cliutil.SetEnv(p.env(), "OPENCODE_CONFIG_CONTENT", content),
		MaxStdoutBytes: p.cfg.MaxOutputBytes,
		MaxLineBytes:   p.cfg.MaxLineBytes,
		MaxStderrBytes: p.cfg.MaxStderrBytes,
		Grace:          p.grace,
	}
	if p.cfg.PromptVia != "argument" {
		spec.Stdin = []byte(req.Prompt)
	}
	if p.registry != nil {
		spec.OnStart = p.registry.Add
		spec.OnExit = p.registry.Remove
	}
	res, err := process.Run(ctx, spec, onLine)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrProcessFailed, ErrorMessage: "failed to start opencode"}, nil
	}
	out := p.buildResult(ctx, req, &stream, res)
	out.DurationMS = time.Since(start).Milliseconds()
	return out, nil
}

func (p *Provider) buildResult(ctx context.Context, req agent.ExecutionRequest, s *Stream, res process.Result) agent.ExecutionResult {
	exit := res.ExitCode
	out := agent.ExecutionResult{NativeSessionID: s.SessionID, ExitCode: &exit,
		InputTokens: s.InputTokens, OutputTokens: s.OutputTokens, CostUSD: s.CostUSD}
	stderr := cliutil.Sanitize(res.Stderr, req.WorkingDirectory)
	fail := func(code, msg string) agent.ExecutionResult {
		out.ErrorCode = code
		out.ErrorMessage = cliutil.Truncate(cliutil.Sanitize(msg, req.WorkingDirectory), 2000)
		return out
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fail(agent.ErrExecutionTimeout, "execution timed out")
	case errors.Is(ctx.Err(), context.Canceled):
		return fail(agent.ErrCancelled, "execution cancelled")
	case res.Limit != nil:
		return fail(agent.ErrOutputLimitExceeded, res.Limit.Error())
	case res.CallbackErr != nil:
		return fail(agent.ErrInternal, "failed to record native session")
	}
	if s.ErrName != "" {
		msg := cliutil.FirstNonEmpty(s.ErrMessage, stderr, "opencode reported "+s.ErrName)
		return fail(classify(s.ErrName, s.ErrStatus, s.ErrMessage, stderr), msg)
	}
	if exit != 0 {
		return fail(classify("", 0, stderr), cliutil.FirstNonEmpty(stderr, fmt.Sprintf("opencode exited with status %d", exit)))
	}
	if s.SessionID == "" {
		return fail(agent.ErrInvalidProviderOutput, fmt.Sprintf("no session ID in output (%d lines, %d malformed)", s.Lines, s.Malformed))
	}
	answer := s.Answer()
	if s.LastReason == "tool-calls" && s.Steps >= req.MaxTurns || strings.Contains(answer, maxStepsText) {
		return fail(agent.ErrMaxTurns, "the agent reached the step limit")
	}
	if strings.TrimSpace(answer) == "" {
		return fail(agent.ErrInvalidProviderOutput, fmt.Sprintf("no answer text (%d lines, %d malformed)", s.Lines, s.Malformed))
	}
	out.Answer = answer
	return out
}

// CheckResult reports the outcome of CheckCLI.
type CheckResult struct {
	Executable      string
	Version         string
	MissingRequired []string
	MissingOptional []string
}

// CheckCLI runs `opencode --version`, `opencode --help` and
// `opencode run --help` and reports flags the adapter uses that the
// installed CLI does not document.
func CheckCLI(ctx context.Context, executable string, optional []string) (CheckResult, error) {
	var r CheckResult
	exe, err := exec.LookPath(executable)
	if err != nil {
		return r, fmt.Errorf("opencode executable %q not found", executable)
	}
	r.Executable = exe
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	v, err := exec.CommandContext(ctx, exe, "--version").Output()
	if err != nil {
		return r, fmt.Errorf("opencode --version failed: %w", err)
	}
	r.Version = strings.TrimSpace(string(v))
	runHelp, err := exec.CommandContext(ctx, exe, "run", "--help").CombinedOutput()
	if err != nil {
		return r, fmt.Errorf("opencode run --help failed: %w", err)
	}
	rootHelp, _ := exec.CommandContext(ctx, exe, "--help").CombinedOutput()
	h := string(runHelp) + "\n" + string(rootHelp)
	for _, f := range RequiredFlags {
		if !strings.Contains(h, f) {
			r.MissingRequired = append(r.MissingRequired, f)
		}
	}
	for _, f := range optional {
		if !strings.Contains(h, f) {
			r.MissingOptional = append(r.MissingOptional, f)
		}
	}
	return r, nil
}

func dirOf(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}
