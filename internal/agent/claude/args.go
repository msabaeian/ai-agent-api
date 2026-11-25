// Package claude implements the Claude Code CLI provider.
//
// Flag status, checked on macOS with Claude Code 2.1.325 (real runs):
//
//	confirmed: -p, --session-id, --resume, --model, --output-format
//	stream-json, --verbose, --max-turns (works but is not listed in --help),
//	--permission-mode dontAsk, --settings, --no-chrome
//	--setting-sources, --strict-mcp-config, --tools, --chrome
//	documented (code.claude.com CLI reference), not yet exercised by the
//	adapter on a real install: --append-system-prompt, --effort
//	(low|medium|high|xhigh|max); --bare needs ANTHROPIC_API_KEY
//
// Run `agent-server check-cli` after every CLI update.
package claude

import (
	"errors"
	"strconv"
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
)

// ArgOptions are adapter-level settings that shape the argument list.
type ArgOptions struct {
	PermissionMode  string
	SettingsPath    string
	UseNoChromeFlag bool
	SettingSources  string
	StrictMCPConfig bool
	Bare            bool
	Tools           []string
	// BrowserPrompt is appended to the system prompt of browser jobs.
	BrowserPrompt string
	// Effort reports that effort levels are configured, so --effort may be
	// passed (the value comes from the request).
	Effort bool
}

// RequiredFlags lists flags every run passes. check-cli verifies each
// appears in `claude --help`.
var RequiredFlags = []string{
	"--print", "--session-id", "--resume", "--model", "--output-format",
	"--verbose", "--permission-mode", "--settings",
}

// HiddenFlags are passed but not listed in `claude --help` (confirmed to
// work on CLI 2.1.325), so check-cli does not require them in the help text.
var HiddenFlags = []string{"--max-turns"}

// FlagsInUse returns the optional flags the given options would pass.
func FlagsInUse(opt ArgOptions, browserProfiles bool) []string {
	var f []string
	if browserProfiles {
		f = append(f, "--chrome")
		if opt.BrowserPrompt != "" {
			f = append(f, "--append-system-prompt")
		}
	}
	if opt.UseNoChromeFlag {
		f = append(f, "--no-chrome")
	}
	if opt.SettingSources != "" {
		f = append(f, "--setting-sources")
	}
	if opt.StrictMCPConfig {
		f = append(f, "--strict-mcp-config")
	}
	if opt.Bare {
		f = append(f, "--bare")
	}
	if len(opt.Tools) > 0 {
		f = append(f, "--tools")
	}
	if opt.Effort {
		f = append(f, "--effort")
	}
	return f
}

// BuildArgs returns the argument slice (without the executable). The prompt
// is not included: it is written to stdin.
func BuildArgs(req agent.ExecutionRequest, opt ArgOptions) ([]string, error) {
	if req.NativeSessionID == "" {
		return nil, errors.New("native session ID is required")
	}
	if !safeValue(req.NativeSessionID) || !safeValue(req.Model) || !safeValue(opt.PermissionMode) {
		return nil, errors.New("unsafe argument value")
	}
	if opt.SettingsPath == "" {
		return nil, errors.New("settings path is required")
	}
	if req.MaxTurns < 1 {
		return nil, errors.New("max turns must be positive")
	}
	args := []string{"-p"}
	if req.Resume {
		args = append(args, "--resume", req.NativeSessionID)
	} else {
		args = append(args, "--session-id", req.NativeSessionID)
	}
	args = append(args,
		"--model", req.Model,
		"--output-format", "stream-json",
		"--verbose",
		"--max-turns", strconv.Itoa(req.MaxTurns),
		"--permission-mode", opt.PermissionMode,
		"--settings", opt.SettingsPath,
	)
	if req.Effort != "" {
		if !safeValue(req.Effort) || strings.ContainsAny(req.Effort, " ,") {
			return nil, errors.New("unsafe effort value")
		}
		args = append(args, "--effort", req.Effort)
	}
	if opt.SettingSources != "" {
		args = append(args, "--setting-sources", opt.SettingSources)
	}
	if opt.StrictMCPConfig {
		args = append(args, "--strict-mcp-config")
	}
	if opt.Bare {
		args = append(args, "--bare")
	}
	if len(opt.Tools) > 0 {
		for _, t := range opt.Tools {
			if !safeValue(t) || strings.ContainsAny(t, ", ") {
				return nil, errors.New("unsafe tool name")
			}
		}
		args = append(args, "--tools", strings.Join(opt.Tools, ","))
	}
	if req.BrowserEnabled {
		args = append(args, "--chrome")
		if opt.BrowserPrompt != "" {
			args = append(args, "--append-system-prompt", opt.BrowserPrompt)
		}
	} else if opt.UseNoChromeFlag {
		args = append(args, "--no-chrome")
	}
	return args, nil
}

// safeValue rejects empty values and anything that could be read as a flag.
func safeValue(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\n\r")
}
