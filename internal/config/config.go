// Package config loads and validates the typed YAML configuration.
//
// Non-secret settings live in YAML. Secrets (the API token) come from the
// environment or a protected file and are never stored in this struct as
// plain configuration values.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the full service configuration.
type Config struct {
	Server             ServerConfig                 `yaml:"server"`
	Auth               AuthConfig                   `yaml:"auth"`
	Database           DatabaseConfig               `yaml:"database"`
	Workers            WorkersConfig                `yaml:"workers"`
	Providers          ProvidersConfig              `yaml:"providers"`
	Projects           map[string]string            `yaml:"projects"`
	PermissionProfiles map[string]PermissionProfile `yaml:"permission_profiles"`
	Defaults           DefaultsConfig               `yaml:"defaults"`
	Storage            StorageConfig                `yaml:"storage"`

	// path is the file the configuration was loaded from.
	path string
}

// ServerConfig controls the HTTP listener.
type ServerConfig struct {
	Host                string   `yaml:"host"`
	Port                int      `yaml:"port"`
	MaxRequestBodyBytes int64    `yaml:"max_request_body_bytes"`
	ShutdownTimeout     Duration `yaml:"shutdown_timeout"`
}

// AuthConfig controls bearer-token authentication, bans and rate limits.
type AuthConfig struct {
	TokenEnv                 string   `yaml:"token_env"`
	TokenFile                string   `yaml:"token_file"`
	BanDuration              Duration `yaml:"ban_duration"`
	MaxFailedAttempts        int      `yaml:"max_failed_attempts"`
	BanMissingToken          bool     `yaml:"ban_missing_token"`
	RequestsPerMinute        int      `yaml:"requests_per_minute"`
	UnauthenticatedPerMinute int      `yaml:"unauthenticated_requests_per_minute"`
	MaxTrackedClients        int      `yaml:"max_tracked_clients"`
	TrustedProxies           []string `yaml:"trusted_proxies"`
	ClientIPHeader           string   `yaml:"client_ip_header"`
	trustedPrefixes          []netip.Prefix
}

// DatabaseConfig controls SQLite.
type DatabaseConfig struct {
	Path        string   `yaml:"path"`
	BusyTimeout Duration `yaml:"busy_timeout"`
}

// WorkersConfig controls the scheduler and execution worker.
type WorkersConfig struct {
	Concurrency      int      `yaml:"concurrency"`
	MaxQueuedJobs    int      `yaml:"max_queued_jobs"`
	DefaultTimeout   Duration `yaml:"default_timeout"`
	MaximumTimeout   Duration `yaml:"maximum_timeout"`
	MaxBrowserJobs   int      `yaml:"max_browser_jobs"`
	TerminationGrace Duration `yaml:"termination_grace"`
	PollInterval     Duration `yaml:"poll_interval"`
	// Socket is the worker IPC Unix socket. Empty means jobs run inside the
	// API process (single-account local development).
	Socket string `yaml:"socket"`
	// SocketMode is the octal permission of the socket file (default 0660).
	SocketMode uint32 `yaml:"socket_mode"`
	// AllowedPeerUIDs lists UIDs the worker accepts connections from.
	// Empty means only the worker's own UID.
	AllowedPeerUIDs []int `yaml:"allowed_peer_uids"`
	// StateDir holds the worker's process-group registry used to terminate
	// orphaned agent processes after a crash.
	StateDir string `yaml:"state_dir"`
}

// ProvidersConfig holds per-provider settings.
type ProvidersConfig struct {
	Claude   ClaudeConfig   `yaml:"claude"`
	Opencode OpencodeConfig `yaml:"opencode"`
}

// Provider names.
const (
	ProviderClaude   = "claude"
	ProviderOpencode = "opencode"
)

// DefaultEffortLevels are the effort values Claude Code accepts with
// --effort (low, medium, high, xhigh, max). Models support a subset.
var DefaultEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// OpencodeConfig configures the opencode CLI adapter (`opencode run`).
type OpencodeConfig struct {
	Enabled *bool `yaml:"enabled"`
	// Executable is the opencode binary (name in PATH or a path).
	Executable string `yaml:"executable"`
	// DefaultModel and AllowedModels use opencode's provider/model form,
	// for example anthropic/claude-sonnet-5-5.
	DefaultModel  string   `yaml:"default_model"`
	AllowedModels []string `yaml:"allowed_models"`
	// Agent is the opencode agent passed with --agent. Default build.
	// Built-in choices in 2.4.1: build, plan (no edits), general and explore
	// (subagents run directly); see config.example.yaml.
	Agent string `yaml:"agent"`
	// MaxSteps caps the agent's tool-use iterations (agent "steps" option).
	MaxSteps       int   `yaml:"max_steps"`
	MaxOutputBytes int64 `yaml:"max_output_bytes"`
	MaxLineBytes   int64 `yaml:"max_line_bytes"`
	MaxStderrBytes int64 `yaml:"max_stderr_bytes"`
	// BrowserEnabled allows browser profiles. opencode drives a browser
	// through an MCP server (for example Playwright MCP) that the profile's
	// opencode_config defines.
	BrowserEnabled bool     `yaml:"browser_enabled"`
	ExtraEnv       []string `yaml:"extra_env"`
	// HealthCheckTimeout bounds `opencode --version` in readiness checks.
	HealthCheckTimeout Duration `yaml:"health_check_timeout"`
	// EffortLevels are passed as the model variant (--model
	// provider/model#level, provider-specific reasoning effort). Empty
	// disables effort for opencode.
	EffortLevels  []string `yaml:"effort_levels"`
	DefaultEffort string   `yaml:"default_effort"`
	// IsolateUserConfig points XDG_CONFIG_HOME at an empty server-owned
	// directory (opencode-config-home under workers.state_dir, or next to
	// the database) so the account's global opencode config (plugins, MCP
	// servers, permissions) does not apply to server runs. Logins live in
	// the data directory and still work. Default true.
	IsolateUserConfig *bool `yaml:"isolate_user_config"`
	// PromptVia is how the prompt reaches the CLI: stdin (default) or
	// argument (passed after --).
	PromptVia string `yaml:"prompt_via"`
	// Database optionally gives server runs their own opencode session
	// database (set as OPENCODE_DB). opencode 2.4.1 stores logins (for
	// example the Ollama Cloud sign-in) in that database, so a separate one
	// has no logins: use it only when models authenticate through
	// base_config or extra_env API keys. Empty or "shared" (default) uses
	// opencode's normal database.
	Database string `yaml:"database"`
	// BrowserProfileDir is the Chrome profile used by browser profiles whose
	// opencode config contains {agent:browser_profile_dir} (the shipped
	// browser.json passes it to chrome-devtools-mcp as --userDataDir). It
	// keeps cookies and sign-ins between jobs, so jobs using it run one at a
	// time. Default: opencode-chrome-profile under workers.state_dir (or next
	// to the server database).
	BrowserProfileDir string `yaml:"browser_profile_dir"`
	// BaseConfig is a server-owned opencode JSON config merged under every
	// profile's opencode_config, typically "provider" definitions such as
	// Ollama (needed because isolate_user_config hides the global config).
	BaseConfig string `yaml:"base_config"`
}

// ClaudeConfig configures the Claude Code CLI adapter.
type ClaudeConfig struct {
	Enabled        *bool    `yaml:"enabled"`
	Executable     string   `yaml:"executable"`
	DefaultModel   string   `yaml:"default_model"`
	AllowedModels  []string `yaml:"allowed_models"`
	MaxTurns       int      `yaml:"max_turns"`
	MaxOutputBytes int64    `yaml:"max_output_bytes"`
	MaxLineBytes   int64    `yaml:"max_line_bytes"`
	MaxStderrBytes int64    `yaml:"max_stderr_bytes"`
	BrowserEnabled bool     `yaml:"browser_enabled"`
	// PermissionMode is passed as --permission-mode (default dontAsk).
	PermissionMode string `yaml:"permission_mode"`
	// UseNoChromeFlag passes --no-chrome for non-browser profiles.
	UseNoChromeFlag *bool `yaml:"use_no_chrome_flag"`
	// ExtraEnv lists additional environment variable names passed through to
	// the CLI (for example ANTHROPIC_API_KEY when not using a login session).
	ExtraEnv []string `yaml:"extra_env"`
	// HealthCheckTimeout bounds `claude --version` during readiness checks.
	HealthCheckTimeout Duration `yaml:"health_check_timeout"`
	// SettingSources is passed as --setting-sources so server runs do not
	// load the execution account's user-level hooks, plugins and memory.
	// Default "project,local". Set to "" to omit the flag.
	SettingSources *string `yaml:"setting_sources"`
	// StrictMCPConfig passes --strict-mcp-config (no MCP servers from user or
	// project configuration). Default true.
	StrictMCPConfig *bool `yaml:"strict_mcp_config"`
	// Bare passes --bare for a minimal session. Default false. Requires
	// ANTHROPIC_API_KEY in extra_env: bare mode ignores keychain/subscription
	// logins (confirmed on CLI 2.1.325).
	Bare bool `yaml:"bare"`
	// DisableAutoMemory sets CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 for every run
	// so the agent neither reads nor writes ~/.claude memory. Default true.
	DisableAutoMemory *bool `yaml:"disable_auto_memory"`
	// BrowserCloseTabs makes browser jobs close the Chrome tabs they used:
	// the agent is told to, and if tabs remain the server runs a short
	// cleanup turn in the same session. Default true.
	BrowserCloseTabs *bool `yaml:"browser_close_tabs"`
	// BrowserSystemPrompt is appended (--append-system-prompt) to browser
	// jobs. Unset uses the built-in instruction; "" disables it.
	BrowserSystemPrompt *string `yaml:"browser_system_prompt"`
	// EffortLevels are the values clients may pass as effort; each is sent
	// as --effort. Empty disables effort. Default: low, medium, high, xhigh, max.
	EffortLevels []string `yaml:"effort_levels"`
	// DefaultEffort applies when a client omits effort. "" leaves the CLI
	// and model default in place.
	DefaultEffort string `yaml:"default_effort"`
	// CostReporting says how the CLI reports total_cost_usd: "cumulative"
	// (running total for the native session; observed on CLI 2.1.x) or
	// "per_turn". Per-job cost is derived accordingly.
	CostReporting string `yaml:"cost_reporting"`
}

// PermissionProfile maps a safe client-facing name to server-owned policy
// files: a Claude settings file and/or an opencode config fragment. A
// profile is usable only with the providers it has a file for.
type PermissionProfile struct {
	// ClaudeCodeConfig is the Claude Code settings file passed with
	// --settings (allow/deny rules, defaultMode, ...).
	ClaudeCodeConfig string `yaml:"claudecode_config"`
	// LegacySettings catches the old name of claudecode_config so the
	// error can say it was renamed.
	LegacySettings string `yaml:"settings"`
	// OpencodeConfig is a JSON file merged into opencode's configuration
	// for this profile (permission rules, MCP servers such as a browser).
	OpencodeConfig string `yaml:"opencode_config"`
	Browser        bool   `yaml:"browser"`
	// Tools, when set, is passed as --tools to limit the built-in tools the
	// agent can see at all (stronger than allow/deny rules).
	Tools []string `yaml:"tools"`
}

// DefaultsConfig selects values used when a client omits a field.
type DefaultsConfig struct {
	Provider          string `yaml:"provider"`
	Project           string `yaml:"project"`
	PermissionProfile string `yaml:"permission_profile"`
}

// StorageConfig controls raw output capture and retention.
type StorageConfig struct {
	SaveRawOutput        bool     `yaml:"save_raw_output"`
	RawOutputDir         string   `yaml:"raw_output_dir"`
	IdempotencyRetention Duration `yaml:"idempotency_retention"`
}

// Duration is a time.Duration that unmarshals from strings like "30s".
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// UnmarshalYAML parses Go duration strings.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML renders the duration as a string.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// Load reads, defaults, resolves and validates a configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(raw, path)
}

// Parse decodes configuration bytes. Relative paths are resolved against the
// directory of path.
func Parse(raw []byte, path string) (*Config, error) {
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg.path = abs
	cfg.applyDefaults()
	if err := cfg.resolvePaths(filepath.Dir(abs)); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Path returns the file the configuration was loaded from.
func (c *Config) Path() string { return c.path }

func (c *Config) applyDefaults() {
	s := &c.Server
	if s.Host == "" {
		s.Host = "127.0.0.1"
	}
	if s.Port == 0 {
		s.Port = 8080
	}
	if s.MaxRequestBodyBytes == 0 {
		s.MaxRequestBodyBytes = 1 << 20
	}
	if s.ShutdownTimeout == 0 {
		s.ShutdownTimeout = Duration(30 * time.Second)
	}
	a := &c.Auth
	if a.TokenEnv == "" && a.TokenFile == "" {
		a.TokenEnv = "AGENT_API_TOKEN"
	}
	if a.BanDuration == 0 {
		a.BanDuration = Duration(10 * time.Minute)
	}
	if a.MaxFailedAttempts == 0 {
		a.MaxFailedAttempts = 1
	}
	if a.RequestsPerMinute == 0 {
		a.RequestsPerMinute = 120
	}
	if a.UnauthenticatedPerMinute == 0 {
		a.UnauthenticatedPerMinute = 30
	}
	if a.MaxTrackedClients == 0 {
		a.MaxTrackedClients = 10000
	}
	if a.TrustedProxies == nil {
		a.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	}
	if a.ClientIPHeader == "" {
		a.ClientIPHeader = "X-Forwarded-For"
	}
	if c.Database.BusyTimeout == 0 {
		c.Database.BusyTimeout = Duration(5 * time.Second)
	}
	w := &c.Workers
	if w.Concurrency == 0 {
		w.Concurrency = 2
	}
	if w.MaxQueuedJobs == 0 {
		w.MaxQueuedJobs = 100
	}
	if w.DefaultTimeout == 0 {
		w.DefaultTimeout = Duration(2 * time.Hour)
	}
	if w.MaximumTimeout == 0 {
		w.MaximumTimeout = Duration(6 * time.Hour)
	}
	if w.MaxBrowserJobs == 0 {
		w.MaxBrowserJobs = 1
	}
	if w.TerminationGrace == 0 {
		w.TerminationGrace = Duration(10 * time.Second)
	}
	if w.PollInterval == 0 {
		w.PollInterval = Duration(2 * time.Second)
	}
	if w.SocketMode == 0 {
		w.SocketMode = 0o660
	}
	cl := &c.Providers.Claude
	if cl.Enabled == nil {
		t := true
		cl.Enabled = &t
	}
	if cl.Executable == "" {
		cl.Executable = "claude"
	}
	if cl.DefaultModel == "" {
		cl.DefaultModel = "sonnet"
	}
	if cl.AllowedModels == nil {
		cl.AllowedModels = []string{"opus", "sonnet", "haiku"}
	}
	if cl.MaxTurns == 0 {
		cl.MaxTurns = 100
	}
	if cl.MaxOutputBytes == 0 {
		cl.MaxOutputBytes = 10 << 20
	}
	if cl.MaxLineBytes == 0 {
		cl.MaxLineBytes = 4 << 20
	}
	if cl.MaxStderrBytes == 0 {
		cl.MaxStderrBytes = 256 << 10
	}
	if cl.PermissionMode == "" {
		cl.PermissionMode = "dontAsk"
	}
	if cl.UseNoChromeFlag == nil {
		t := true
		cl.UseNoChromeFlag = &t
	}
	if cl.HealthCheckTimeout == 0 {
		cl.HealthCheckTimeout = Duration(15 * time.Second)
	}
	if cl.SettingSources == nil {
		s := "project,local"
		cl.SettingSources = &s
	}
	if cl.StrictMCPConfig == nil {
		t := true
		cl.StrictMCPConfig = &t
	}
	if cl.BrowserCloseTabs == nil {
		t := true
		cl.BrowserCloseTabs = &t
	}
	if cl.DisableAutoMemory == nil {
		t := true
		cl.DisableAutoMemory = &t
	}
	if cl.CostReporting == "" {
		cl.CostReporting = "cumulative"
	}
	if cl.EffortLevels == nil {
		cl.EffortLevels = append([]string{}, DefaultEffortLevels...)
	}
	oc := &c.Providers.Opencode
	if oc.Enabled == nil {
		f := false
		oc.Enabled = &f
	}
	if oc.Executable == "" {
		oc.Executable = "opencode"
	}
	if oc.Agent == "" {
		oc.Agent = "build"
	}
	if oc.MaxSteps == 0 {
		oc.MaxSteps = 100
	}
	if oc.MaxOutputBytes == 0 {
		oc.MaxOutputBytes = 10 << 20
	}
	if oc.MaxLineBytes == 0 {
		oc.MaxLineBytes = 4 << 20
	}
	if oc.MaxStderrBytes == 0 {
		oc.MaxStderrBytes = 256 << 10
	}
	if oc.HealthCheckTimeout == 0 {
		oc.HealthCheckTimeout = Duration(15 * time.Second)
	}
	if oc.EffortLevels == nil {
		oc.EffortLevels = []string{"low", "medium", "high", "max"}
	}
	if oc.IsolateUserConfig == nil {
		t := true
		oc.IsolateUserConfig = &t
	}
	if oc.PromptVia == "" {
		oc.PromptVia = "stdin"
	}
	if c.Defaults.Provider == "" {
		c.Defaults.Provider = "claude"
	}
	if c.Storage.IdempotencyRetention == 0 {
		c.Storage.IdempotencyRetention = Duration(24 * time.Hour)
	}
}

func resolve(base, p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

func (c *Config) resolvePaths(base string) error {
	c.Database.Path = resolve(base, c.Database.Path)
	c.Workers.Socket = resolve(base, c.Workers.Socket)
	c.Workers.StateDir = resolve(base, c.Workers.StateDir)
	c.Storage.RawOutputDir = resolve(base, c.Storage.RawOutputDir)
	c.Auth.TokenFile = resolve(base, c.Auth.TokenFile)
	// The executable may be a bare name looked up in PATH at execution time.
	c.Providers.Opencode.BaseConfig = resolve(base, c.Providers.Opencode.BaseConfig)
	if d := c.Providers.Opencode.BrowserProfileDir; d != "" {
		c.Providers.Opencode.BrowserProfileDir = resolve(base, d)
	}
	if db := c.Providers.Opencode.Database; db != "" && db != "shared" {
		c.Providers.Opencode.Database = resolve(base, db)
	}
	for _, exe := range []*string{&c.Providers.Claude.Executable, &c.Providers.Opencode.Executable} {
		if strings.ContainsRune(*exe, os.PathSeparator) || strings.HasPrefix(*exe, "~/") {
			*exe = resolve(base, *exe)
		}
	}
	for name, p := range c.Projects {
		c.Projects[name] = resolve(base, p)
	}
	for name, prof := range c.PermissionProfiles {
		prof.ClaudeCodeConfig = resolve(base, prof.ClaudeCodeConfig)
		prof.OpencodeConfig = resolve(base, prof.OpencodeConfig)
		c.PermissionProfiles[name] = prof
	}
	return nil
}

// maxSocketPath is the usable sun_path length (macOS 104, Linux 108, minus NUL).
func maxSocketPath() int {
	if runtime.GOOS == "darwin" || strings.HasSuffix(runtime.GOOS, "bsd") {
		return 103
	}
	return 107
}

// Validate checks the configuration. Errors name the offending field.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.Server.Port < 1 || c.Server.Port > 65535 {
		add("server.port must be 1-65535")
	}
	if _, err := netip.ParseAddr(c.Server.Host); err != nil && c.Server.Host != "localhost" {
		add("server.host must be an IP address or localhost")
	}
	if c.Server.MaxRequestBodyBytes < 1024 {
		add("server.max_request_body_bytes must be at least 1024")
	}
	if c.Auth.MaxFailedAttempts < 1 {
		add("auth.max_failed_attempts must be >= 1")
	}
	if c.Auth.RequestsPerMinute < 1 || c.Auth.UnauthenticatedPerMinute < 1 {
		add("auth rate limits must be >= 1")
	}
	c.Auth.trustedPrefixes = nil
	for _, p := range c.Auth.TrustedProxies {
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			add("auth.trusted_proxies: invalid prefix %q", p)
			continue
		}
		c.Auth.trustedPrefixes = append(c.Auth.trustedPrefixes, pfx.Masked())
	}
	if c.Database.Path == "" {
		add("database.path is required")
	}
	w := c.Workers
	if w.Concurrency < 1 {
		add("workers.concurrency must be >= 1")
	}
	if w.MaxQueuedJobs < 1 {
		add("workers.max_queued_jobs must be >= 1")
	}
	if w.MaxBrowserJobs < 1 {
		add("workers.max_browser_jobs must be >= 1")
	}
	if w.DefaultTimeout <= 0 || w.MaximumTimeout < w.DefaultTimeout {
		add("workers.default_timeout must be > 0 and <= workers.maximum_timeout")
	}
	if w.Socket != "" && len(w.Socket) > maxSocketPath() {
		add("workers.socket path is %d bytes; the limit on %s is %d", len(w.Socket), runtime.GOOS, maxSocketPath())
	}
	if w.SocketMode&^0o777 != 0 {
		add("workers.socket_mode must be a permission mode like 0660")
	}

	cl := c.Providers.Claude
	if *cl.Enabled {
		if len(cl.AllowedModels) == 0 {
			add("providers.claude.allowed_models must not be empty")
		}
		if !contains(cl.AllowedModels, cl.DefaultModel) {
			add("providers.claude.default_model %q is not in allowed_models", cl.DefaultModel)
		}
		for _, m := range cl.AllowedModels {
			if !validIdentifier(m) {
				add("providers.claude.allowed_models: %q is not a safe model identifier", m)
			}
		}
		if cl.MaxTurns < 1 {
			add("providers.claude.max_turns must be >= 1")
		}
		if cl.MaxOutputBytes < 4096 || cl.MaxLineBytes < 1024 || cl.MaxLineBytes > cl.MaxOutputBytes {
			add("providers.claude output caps are invalid")
		}
		if !validIdentifier(cl.PermissionMode) {
			add("providers.claude.permission_mode is invalid")
		}
		if s := *cl.SettingSources; s != "" {
			for _, part := range strings.Split(s, ",") {
				switch part {
				case "user", "project", "local":
				default:
					add("providers.claude.setting_sources must be a comma list of user, project, local")
				}
			}
		}
		if cl.Bare && !contains(cl.ExtraEnv, "ANTHROPIC_API_KEY") {
			add("providers.claude.bare requires ANTHROPIC_API_KEY in extra_env (bare mode ignores subscription logins)")
		}
		if cl.CostReporting != "cumulative" && cl.CostReporting != "per_turn" {
			add("providers.claude.cost_reporting must be cumulative or per_turn")
		}
		checkEffort("providers.claude", cl.EffortLevels, cl.DefaultEffort, add)
	}
	oc := c.Providers.Opencode
	if *oc.Enabled {
		if len(oc.AllowedModels) == 0 {
			add("providers.opencode.allowed_models must not be empty")
		}
		if !contains(oc.AllowedModels, oc.DefaultModel) {
			add("providers.opencode.default_model %q is not in allowed_models", oc.DefaultModel)
		}
		for _, m := range oc.AllowedModels {
			if !validModelPath(m) {
				add("providers.opencode.allowed_models: %q is not a safe provider/model identifier", m)
			}
		}
		if !validIdentifier(oc.Agent) {
			add("providers.opencode.agent is invalid")
		}
		if oc.MaxSteps < 1 {
			add("providers.opencode.max_steps must be >= 1")
		}
		if oc.MaxOutputBytes < 4096 || oc.MaxLineBytes < 1024 || oc.MaxLineBytes > oc.MaxOutputBytes {
			add("providers.opencode output caps are invalid")
		}
		if oc.PromptVia != "stdin" && oc.PromptVia != "argument" {
			add("providers.opencode.prompt_via must be stdin or argument")
		}
		checkEffort("providers.opencode", oc.EffortLevels, oc.DefaultEffort, add)
		if oc.BaseConfig != "" {
			if err := checkOpencodeJSON(oc.BaseConfig, false); err != nil {
				add("providers.opencode.base_config: %v", err)
			} else {
				for _, m := range missingModels(oc.BaseConfig, oc.AllowedModels) {
					add("providers.opencode.allowed_models: %q is not defined in base_config", m)
				}
			}
		}
	}
	if !*cl.Enabled && !*oc.Enabled {
		add("at least one provider must be enabled")
	}

	if len(c.Projects) == 0 {
		add("at least one project is required")
	}
	for name, p := range c.Projects {
		if !validIdentifier(name) {
			add("projects: %q is not a valid identifier", name)
			continue
		}
		canon, err := CanonicalDir(p)
		if err != nil {
			add("projects.%s: %v", name, err)
			continue
		}
		c.Projects[name] = canon
	}
	if len(c.PermissionProfiles) == 0 {
		add("at least one permission profile is required")
	}
	for name, prof := range c.PermissionProfiles {
		if !validIdentifier(name) {
			add("permission_profiles: %q is not a valid identifier", name)
			continue
		}
		if prof.LegacySettings != "" {
			add("permission_profiles.%s.settings was renamed to claudecode_config", name)
			continue
		}
		if prof.ClaudeCodeConfig == "" && prof.OpencodeConfig == "" {
			add("permission_profiles.%s needs claudecode_config (Claude Code) or opencode_config (opencode)", name)
			continue
		}
		if prof.ClaudeCodeConfig != "" {
			if st, err := os.Stat(prof.ClaudeCodeConfig); err != nil || !st.Mode().IsRegular() {
				add("permission_profiles.%s.claudecode_config must be an existing file", name)
			}
		}
		if prof.OpencodeConfig != "" {
			if err := checkOpencodeJSON(prof.OpencodeConfig, prof.Browser); err != nil {
				add("permission_profiles.%s.opencode_config: %v", name, err)
			}
		}
		for _, tool := range prof.Tools {
			if !validToolName(tool) {
				add("permission_profiles.%s.tools: %q is not a valid tool name", name, tool)
			}
		}
		// A browser profile may exist while providers.claude.browser_enabled
		// is false; requests for it are then rejected at validation time.
	}
	if c.Defaults.Project != "" {
		if _, ok := c.Projects[c.Defaults.Project]; !ok {
			add("defaults.project %q is not a configured project", c.Defaults.Project)
		}
	}
	if c.Defaults.PermissionProfile != "" {
		if _, ok := c.PermissionProfiles[c.Defaults.PermissionProfile]; !ok {
			add("defaults.permission_profile %q is not a configured profile", c.Defaults.PermissionProfile)
		}
	}
	if !c.ProviderEnabled(c.Defaults.Provider) {
		add("defaults.provider %q is not an enabled provider", c.Defaults.Provider)
	}
	if c.Storage.SaveRawOutput && c.Storage.RawOutputDir == "" {
		add("storage.raw_output_dir is required when save_raw_output is true")
	}
	return errors.Join(errs...)
}

// TrustedProxyPrefixes returns parsed trusted proxy prefixes.
func (a *AuthConfig) TrustedProxyPrefixes() []netip.Prefix { return a.trustedPrefixes }

// CanonicalDir resolves symlinks and verifies that p is an existing directory.
func CanonicalDir(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errors.New("path must be absolute")
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", errors.New("directory does not exist or is not accessible")
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return "", errors.New("not a directory")
	}
	return real, nil
}

func checkEffort(prefix string, levels []string, def string, add func(string, ...any)) {
	for _, l := range levels {
		if !validIdentifier(l) {
			add("%s.effort_levels: %q is not a safe identifier", prefix, l)
		}
	}
	if def != "" && !contains(levels, def) {
		add("%s.default_effort %q is not in effort_levels", prefix, def)
	}
}

// checkOpencodeJSON verifies an opencode config fragment. A browser profile
// must define at least one MCP server: opencode reaches a browser only
// through one (for example chrome-devtools-mcp). MCP commands must never
// expose or reach a browser debugging port off this machine.
func checkOpencodeJSON(path string, browser bool) error {
	m, err := readJSONObject(path)
	if err != nil {
		return err
	}
	mcp, _ := m["mcp"].(map[string]any)
	if browser && len(mcp) == 0 {
		return errors.New("a browser profile must define a browser MCP server under \"mcp\"")
	}
	for name, raw := range mcp {
		srv, _ := raw.(map[string]any)
		cmd, _ := srv["command"].([]any)
		if err := checkDebugPortArgs(cmd); err != nil {
			return fmt.Errorf("mcp.%s: %w", name, err)
		}
	}
	return nil
}

func readJSONObject(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("must be an existing file")
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errors.New("must contain a JSON object")
	}
	return m, nil
}

// checkDebugPortArgs rejects MCP browser arguments that would bind Chrome's
// remote debugging port to a non-loopback address or connect to a browser
// on another host.
func checkDebugPortArgs(cmd []any) error {
	args := make([]string, 0, len(cmd))
	for _, a := range cmd {
		s, _ := a.(string)
		args = append(args, s)
	}
	for i, a := range args {
		flag, val, hasVal := strings.Cut(a, "=")
		next := func() string {
			if hasVal {
				return val
			}
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		switch strings.TrimLeft(flag, "-") {
		case "remote-debugging-address":
			return errors.New("--remote-debugging-address is not allowed; the debugging port must stay on localhost")
		case "chromeArg", "chrome-arg":
			if strings.Contains(next(), "remote-debugging-address") {
				return errors.New("--remote-debugging-address is not allowed; the debugging port must stay on localhost")
			}
		case "browserUrl", "browser-url", "u", "wsEndpoint", "ws-endpoint", "w", "cdp-endpoint", "cdpEndpoint":
			if !loopbackURL(next()) {
				return fmt.Errorf("%s must point at 127.0.0.1, ::1 or localhost", flag)
			}
		}
	}
	return nil
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.IsLoopback()
}

// missingModels returns allowed provider/model IDs whose provider is defined
// in the opencode config file but whose model is not listed there.
func missingModels(path string, allowed []string) []string {
	m, err := readJSONObject(path)
	if err != nil {
		return nil
	}
	providers, _ := m["provider"].(map[string]any)
	var out []string
	for _, id := range allowed {
		prov, model, ok := strings.Cut(id, "/")
		if !ok {
			continue
		}
		p, defined := providers[prov].(map[string]any)
		if !defined {
			continue
		}
		models, _ := p["models"].(map[string]any)
		if _, ok := models[model]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// validModelPath accepts provider/model identifiers: parts of letters,
// digits, ".", "_", "-" and ":" separated by single "/".
func validModelPath(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || part[0] == '-' {
			return false
		}
		for _, r := range part {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-', r == ':':
			default:
				return false
			}
		}
	}
	return true
}

// ProviderView is the provider-neutral view of one provider's settings,
// used by the API and scheduler without importing provider packages.
type ProviderView struct {
	Name          string
	Executable    string
	DefaultModel  string
	Models        []string
	EffortLevels  []string
	DefaultEffort string
	Browser       bool
	MaxTurns      int
	// CumulativeCost reports that the CLI's cost is a running session total.
	CumulativeCost bool
	// PresetSessionID means the server chooses the native session ID up
	// front (Claude --session-id); otherwise the CLI reports it.
	PresetSessionID bool
}

// ProviderEnabled reports whether a provider name is known and enabled.
func (c *Config) ProviderEnabled(name string) bool {
	_, ok := c.Provider(name)
	return ok
}

// Provider returns the view of an enabled provider.
func (c *Config) Provider(name string) (ProviderView, bool) {
	switch name {
	case ProviderClaude:
		cl := c.Providers.Claude
		if cl.Enabled == nil || !*cl.Enabled {
			return ProviderView{}, false
		}
		return ProviderView{Name: name, Executable: cl.Executable, DefaultModel: cl.DefaultModel, Models: cl.AllowedModels,
			EffortLevels: cl.EffortLevels, DefaultEffort: cl.DefaultEffort, Browser: cl.BrowserEnabled, MaxTurns: cl.MaxTurns,
			CumulativeCost: cl.CostReporting == "cumulative", PresetSessionID: true}, true
	case ProviderOpencode:
		oc := c.Providers.Opencode
		if oc.Enabled == nil || !*oc.Enabled {
			return ProviderView{}, false
		}
		return ProviderView{Name: name, Executable: oc.Executable, DefaultModel: oc.DefaultModel, Models: oc.AllowedModels,
			EffortLevels: oc.EffortLevels, DefaultEffort: oc.DefaultEffort, Browser: oc.BrowserEnabled, MaxTurns: oc.MaxSteps}, true
	}
	return ProviderView{}, false
}

// ProviderNames returns enabled provider names in a stable order.
func (c *Config) ProviderNames() []string {
	var out []string
	for _, n := range []string{ProviderClaude, ProviderOpencode} {
		if c.ProviderEnabled(n) {
			out = append(out, n)
		}
	}
	return out
}

// PolicyFile returns the profile's policy file for a provider, or "" when
// the profile is not usable with it.
func (p PermissionProfile) PolicyFile(provider string) string {
	switch provider {
	case ProviderClaude:
		return p.ClaudeCodeConfig
	case ProviderOpencode:
		return p.OpencodeConfig
	}
	return ""
}

// PolicyKey is the profile key holding the policy file for provider:
// "claudecode_config" for claude, "opencode_config" for opencode.
func PolicyKey(provider string) string {
	if provider == ProviderOpencode {
		return "opencode_config"
	}
	return "claudecode_config"
}

// ProfilesMissingPolicy lists, per enabled provider, the permission profiles
// that have no policy file for it and so cannot be used with it.
func (c *Config) ProfilesMissingPolicy() map[string][]string {
	out := map[string][]string{}
	for _, prov := range c.ProviderNames() {
		for _, name := range sortedKeys(c.PermissionProfiles) {
			if c.PermissionProfiles[name].PolicyFile(prov) == "" {
				out[prov] = append(out[prov], name)
			}
		}
	}
	return out
}

// ProjectNames returns sorted project names.
func (c *Config) ProjectNames() []string { return sortedKeys(c.Projects) }

// ProfileNames returns sorted permission profile names.
func (c *Config) ProfileNames() []string { return sortedKeys(c.PermissionProfiles) }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// validIdentifier accepts short names of letters, digits, '.', '_' and '-'
// that cannot be mistaken for a flag.
func validIdentifier(s string) bool {
	if s == "" || len(s) > 64 || s[0] == '-' {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-', r == '[', r == ']':
		default:
			return false
		}
	}
	return true
}

// validToolName accepts tool names like Read or mcp__server__tool.
func validToolName(s string) bool {
	if s == "" || len(s) > 128 || s[0] == '-' {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// ValidIdentifier is exported for request validation.
func ValidIdentifier(s string) bool { return validIdentifier(s) }
