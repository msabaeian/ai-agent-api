// Package cliutil holds helpers shared by the CLI provider adapters:
// environment allowlisting, request checks, raw output capture and
// diagnostics clean-up.
package cliutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
)

// BaseEnv lists variables passed through to agent CLIs. Desktop variables
// are needed for browser integrations on Linux; macOS needs few of them.
var BaseEnv = []string{
	"HOME", "PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM",
	"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES",
	"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR",
	"XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP", "XDG_CONFIG_HOME",
	"XDG_DATA_HOME", "XDG_CACHE_HOME", "DBUS_SESSION_BUS_ADDRESS",
	"__CF_USER_TEXT_ENCODING",
}

// Env builds an allowlisted environment from the current process: BaseEnv
// plus extra names, minus deny (for example the API token variable).
func Env(extra []string, deny map[string]bool) []string {
	names := append(append([]string{}, BaseEnv...), extra...)
	seen := map[string]bool{}
	var env []string
	for _, n := range names {
		if seen[n] || deny[n] {
			continue
		}
		seen[n] = true
		if v, ok := os.LookupEnv(n); ok {
			env = append(env, n+"="+v)
		}
	}
	return env
}

// SetEnv replaces or appends NAME=value in env.
func SetEnv(env []string, name, value string) []string {
	prefix := name + "="
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

// DenyToken returns the deny set for the configured API token variable.
func DenyToken(cfg *config.Config) map[string]bool {
	deny := map[string]bool{}
	if cfg.Auth.TokenEnv != "" {
		deny[cfg.Auth.TokenEnv] = true
	}
	return deny
}

// CheckRequest re-validates the parts of a request every provider must
// check against its own configuration: model, profile, browser flag,
// effort, project directory and prompt. It returns the profile's policy
// file for provider, or an error code and error.
func CheckRequest(cfg *config.Config, provider string, req agent.ExecutionRequest) (policy string, code string, err error) {
	view, ok := cfg.Provider(provider)
	if !ok {
		return "", agent.ErrProviderUnavailable, errors.New("provider is disabled")
	}
	if !contains(view.Models, req.Model) {
		return "", agent.ErrModelUnavailable, errors.New("model " + quote(req.Model) + " is not allowed")
	}
	if req.Effort != "" && !contains(view.EffortLevels, req.Effort) {
		return "", agent.ErrModelUnavailable, errors.New("effort " + quote(req.Effort) + " is not allowed")
	}
	prof, ok := cfg.PermissionProfiles[req.PermissionProfile]
	if !ok {
		return "", agent.ErrProfileRevoked, errors.New("permission profile is no longer configured")
	}
	policy = prof.PolicyFile(provider)
	if policy == "" {
		return "", agent.ErrProfileRevoked, errors.New("permission profile has no policy for this provider")
	}
	if prof.Browser != req.BrowserEnabled {
		return "", agent.ErrProfileRevoked, errors.New("permission profile browser setting changed since the session was created")
	}
	if req.BrowserEnabled && !view.Browser {
		return "", agent.ErrBrowserUnavailable, errors.New("browser execution is disabled")
	}
	dir, ok := cfg.Projects[req.Project]
	if !ok {
		return "", agent.ErrPermissionDenied, errors.New("project is no longer configured")
	}
	canon, err := config.CanonicalDir(req.WorkingDirectory)
	if err != nil || canon != dir {
		return "", agent.ErrPermissionDenied, errors.New("working directory does not match the configured project")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return "", agent.ErrInternal, errors.New("empty prompt")
	}
	return policy, "", nil
}

// OpenRaw opens the raw output file for a job (owner-only, never
// overwriting). It returns nil when path is empty or cannot be created.
func OpenRaw(path string) *os.File {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil
	}
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	return f
}

// Sanitize removes the workspace path and home directory from diagnostics.
func Sanitize(s, workdir string) string {
	if workdir != "" {
		s = strings.ReplaceAll(s, workdir, "<workspace>")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		s = strings.ReplaceAll(s, home, "~")
	}
	return s
}

// Truncate bounds diagnostic text stored with a failed job.
func Truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// FirstNonEmpty returns the first value that is not blank.
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func quote(s string) string { return "\"" + s + "\"" }
