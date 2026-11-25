package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/agent/cliutil"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/process"
)

// Name is the provider identifier.
const Name = "claude"

// Provider runs the Claude Code CLI.
type Provider struct {
	full     *config.Config
	cfg      config.ClaudeConfig
	profiles map[string]config.PermissionProfile
	projects map[string]string
	grace    time.Duration
	registry *process.Registry
	denyEnv  map[string]bool

	healthMu  sync.Mutex
	healthAt  time.Time
	healthErr error
	healthTTL time.Duration
}

// New builds the provider from configuration. registry may be nil.
func New(cfg *config.Config, registry *process.Registry) *Provider {
	return &Provider{
		full:      cfg,
		cfg:       cfg.Providers.Claude,
		profiles:  cfg.PermissionProfiles,
		projects:  cfg.Projects,
		grace:     cfg.Workers.TerminationGrace.D(),
		registry:  registry,
		denyEnv:   cliutil.DenyToken(cfg),
		healthTTL: 30 * time.Second,
	}
}

// Name implements agent.Provider.
func (p *Provider) Name() string { return Name }

// Capabilities implements agent.Provider.
func (p *Provider) Capabilities() agent.Capabilities {
	return agent.Capabilities{Resume: true, ModelSelection: true, BrowserControl: p.cfg.BrowserEnabled, UsageReporting: true}
}

// Health checks that the executable resolves and answers --version.
// Results are cached briefly so /ready stays cheap.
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
		return errors.New("claude executable not found")
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.HealthCheckTimeout.D())
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.Env = p.env()
	if out, err := cmd.Output(); err != nil || len(bytes.TrimSpace(out)) == 0 {
		return errors.New("claude --version failed")
	}
	return nil
}

func (p *Provider) env() []string {
	env := cliutil.Env(p.cfg.ExtraEnv, p.denyEnv)
	if *p.cfg.DisableAutoMemory {
		env = append(env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=1")
	}
	return env
}

// Validate checks a request against this worker's own configuration. The
// worker never trusts paths or policy chosen elsewhere.
func (p *Provider) Validate(req agent.ExecutionRequest) (settings string, code string, err error) {
	return cliutil.CheckRequest(p.full, Name, req)
}

func (p *Provider) argOptions(settings string, tools []string) ArgOptions {
	return OptionsFromConfig(p.cfg, settings, tools)
}

// OptionsFromConfig builds argument options from adapter configuration.
func OptionsFromConfig(cfg config.ClaudeConfig, settings string, tools []string) ArgOptions {
	prompt := DefaultBrowserPrompt
	if cfg.BrowserSystemPrompt != nil {
		prompt = *cfg.BrowserSystemPrompt
	}
	return ArgOptions{
		BrowserPrompt:   prompt,
		Effort:          len(cfg.EffortLevels) > 0,
		PermissionMode:  cfg.PermissionMode,
		SettingsPath:    settings,
		UseNoChromeFlag: *cfg.UseNoChromeFlag,
		SettingSources:  *cfg.SettingSources,
		StrictMCPConfig: *cfg.StrictMCPConfig,
		Bare:            cfg.Bare,
		Tools:           tools,
	}
}

// Execute implements agent.Provider.
func (p *Provider) Execute(ctx context.Context, req agent.ExecutionRequest, obs agent.Observer) (agent.ExecutionResult, error) {
	start := time.Now()
	settings, code, err := p.Validate(req)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: code, ErrorMessage: err.Error()}, nil
	}
	opts := p.argOptions(settings, p.profiles[req.PermissionProfile].Tools)
	args, err := BuildArgs(req, opts)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrInternal, ErrorMessage: err.Error()}, nil
	}
	exe, err := exec.LookPath(p.cfg.Executable)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrProviderUnavailable, ErrorMessage: "claude executable not found"}, nil
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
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
		Env:            p.env(),
		Stdin:          []byte(req.Prompt),
		MaxStdoutBytes: p.cfg.MaxOutputBytes,
		MaxLineBytes:   p.cfg.MaxLineBytes,
		MaxStderrBytes: p.cfg.MaxStderrBytes,
		Grace:          p.grace,
	}
	if p.registry != nil {
		spec.OnStart = p.registry.Add
		spec.OnExit = p.registry.Remove
	}
	res, err := process.Run(ctx, spec, onLine)
	if err != nil {
		return agent.ExecutionResult{ErrorCode: agent.ErrProcessFailed, ErrorMessage: "failed to start claude"}, nil
	}
	out := p.buildResult(ctx, req, &stream, res)
	if out.DurationMS == 0 {
		out.DurationMS = time.Since(start).Milliseconds()
	}
	if req.BrowserEnabled && *p.cfg.BrowserCloseTabs {
		p.closeLeftoverTabs(ctx, exe, req, opts, &stream, &out)
	}
	return out, nil
}

// closeLeftoverTabs runs a short cleanup turn in the same native session when
// the agent left tabs open. It only names tabs the job itself used, so the
// user's other tabs and Chrome itself are never touched. Failures are
// logged and never change the job's outcome.
func (p *Provider) closeLeftoverTabs(ctx context.Context, exe string, req agent.ExecutionRequest, opts ArgOptions, s *Stream, out *agent.ExecutionResult) {
	tabs := s.Tabs.Remaining()
	if len(tabs) == 0 {
		return
	}
	native := s.InitSessionID
	if native == "" {
		return // no confirmed session to resume
	}
	log := slog.With("job_id", req.JobID, "tabs", tabs)
	// Run even after a cancel or timeout, but with a shorter budget then.
	budget := 90 * time.Second
	if ctx.Err() != nil {
		budget = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	creq := req
	creq.Resume = true
	creq.NativeSessionID = native
	creq.MaxTurns = 6
	creq.Effort = "low"
	if !contains(p.cfg.EffortLevels, "low") {
		creq.Effort = ""
	}
	opts.BrowserPrompt = "" // already part of the session
	args, err := BuildArgs(creq, opts)
	if err != nil {
		log.Warn("browser tab cleanup skipped", "err", err)
		return
	}
	var cs Stream
	res, err := process.Run(cctx, process.Spec{
		Path: exe, Args: args, Dir: req.WorkingDirectory, Env: p.env(), Stdin: []byte(cleanupPrompt(tabs)),
		MaxStdoutBytes: p.cfg.MaxOutputBytes, MaxLineBytes: p.cfg.MaxLineBytes, MaxStderrBytes: p.cfg.MaxStderrBytes, Grace: p.grace,
		OnStart: p.registryAdd, OnExit: p.registryRemove,
	}, func(line []byte) error { cs.Feed(line); return nil })
	if err != nil || res.ExitCode != 0 || cs.Final == nil || cs.Final.IsError {
		log.Warn("browser tab cleanup failed", "exit", res.ExitCode, "err", err)
	}
	// Account for the cleanup turn's cost.
	if cs.Final != nil && cs.Final.TotalCostUSD != nil {
		if p.cfg.CostReporting == "cumulative" || out.CostUSD == nil {
			out.CostUSD = cs.Final.TotalCostUSD
		} else {
			c := *out.CostUSD + *cs.Final.TotalCostUSD
			out.CostUSD = &c
		}
	}
	closed := 0
	for _, id := range tabs {
		if cs.Tabs.closed[id] {
			closed++
		}
	}
	log.Info("browser tab cleanup", "closed", closed, "requested", len(tabs))
}

func (p *Provider) registryAdd(pgid int) {
	if p.registry != nil {
		p.registry.Add(pgid)
	}
}

func (p *Provider) registryRemove(pgid int) {
	if p.registry != nil {
		p.registry.Remove(pgid)
	}
}

func (p *Provider) buildResult(ctx context.Context, req agent.ExecutionRequest, s *Stream, res process.Result) agent.ExecutionResult {
	exit := res.ExitCode
	out := agent.ExecutionResult{NativeSessionID: s.InitSessionID, ExitCode: &exit}
	if f := s.Final; f != nil {
		if f.Usage != nil {
			out.InputTokens = f.Usage.InputTokens
			out.OutputTokens = f.Usage.OutputTokens
		}
		out.CostUSD = f.TotalCostUSD
		out.DurationMS = f.DurationMS
	}
	stderr := p.sanitize(res.Stderr, req.WorkingDirectory)
	fail := func(code, msg string) agent.ExecutionResult {
		out.ErrorCode = code
		out.ErrorMessage = truncate(p.sanitize(msg, req.WorkingDirectory), 2000)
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

	f := s.Final
	if f == nil {
		if exit != 0 {
			return fail(classify("", stderr), firstNonEmpty(stderr, fmt.Sprintf("claude exited with status %d", exit)))
		}
		return fail(agent.ErrInvalidProviderOutput, fmt.Sprintf("no final result event (%d lines, %d malformed)", s.Lines, s.Malformed))
	}
	resultText := ""
	if f.Result != nil {
		resultText = *f.Result
	}
	if f.IsError || (f.Subtype != "" && f.Subtype != "success") {
		msg := firstNonEmpty(resultText, strings.Join(f.Errors, "; "), stderr, "claude reported an error ("+f.Subtype+")")
		return fail(classify(f.Subtype, resultText, strings.Join(f.Errors, "\n"), stderr), msg)
	}
	if exit != 0 {
		return fail(classify("", stderr, resultText), firstNonEmpty(stderr, fmt.Sprintf("claude exited with status %d", exit)))
	}
	if f.Result == nil {
		return fail(agent.ErrInvalidProviderOutput, "final result event has no result text")
	}
	if !req.Resume && s.InitSessionID != "" && s.InitSessionID != req.NativeSessionID {
		// Not fatal: the observer already persisted the reported ID.
		out.NativeSessionID = s.InitSessionID
	}
	out.Answer = resultText
	return out
}

func (p *Provider) sanitize(s, workdir string) string { return cliutil.Sanitize(s, workdir) }

func firstNonEmpty(vals ...string) string { return cliutil.FirstNonEmpty(vals...) }

// CheckResult reports the outcome of CheckCLI.
type CheckResult struct {
	Executable      string
	Version         string
	MissingRequired []string
	MissingOptional []string
	// Hidden lists flags passed although --help does not document them.
	Hidden []string
}

// CheckCLI runs `claude --version` and `claude --help` and reports flags the
// adapter uses that the installed CLI does not document. optional lists the
// configuration-dependent flags in use (see FlagsInUse).
func CheckCLI(ctx context.Context, executable string, optional []string) (CheckResult, error) {
	var r CheckResult
	exe, err := exec.LookPath(executable)
	if err != nil {
		return r, fmt.Errorf("claude executable %q not found", executable)
	}
	r.Executable = exe
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	v, err := exec.CommandContext(ctx, exe, "--version").Output()
	if err != nil {
		return r, fmt.Errorf("claude --version failed: %w", err)
	}
	r.Version = strings.TrimSpace(string(v))
	help, err := exec.CommandContext(ctx, exe, "--help").CombinedOutput()
	if err != nil {
		return r, fmt.Errorf("claude --help failed: %w", err)
	}
	h := string(help)
	r.Hidden = HiddenFlags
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
	if !strings.Contains(h, "dontAsk") {
		r.MissingRequired = append(r.MissingRequired, "--permission-mode dontAsk")
	}
	if !strings.Contains(h, "stream-json") {
		r.MissingRequired = append(r.MissingRequired, "--output-format stream-json")
	}
	return r, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
