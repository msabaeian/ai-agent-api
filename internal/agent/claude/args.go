// Package claude implements the Claude Code CLI provider.
//
// UNVERIFIED FLAGS: the flags below were written from the plan and the
// public CLI docs, not checked against a real installation. Run
// `agent-server check-cli` on the target machine before relying on them:
//
//	-p, --session-id, --resume, --model, --output-format stream-json,
//	--verbose, --max-turns, --permission-mode dontAsk, --settings,
//	--chrome, --no-chrome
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
}

// RequiredFlags lists flags the adapter may pass. check-cli verifies each
// appears in `claude --help`.
var RequiredFlags = []string{
	"--print", "--session-id", "--resume", "--model", "--output-format",
	"--verbose", "--max-turns", "--permission-mode", "--settings",
}

// OptionalFlags are used only when a profile needs them.
var OptionalFlags = []string{"--chrome", "--no-chrome"}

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
	if req.BrowserEnabled {
		args = append(args, "--chrome")
	} else if opt.UseNoChromeFlag {
		args = append(args, "--no-chrome")
	}
	return args, nil
}

// safeValue rejects empty values and anything that could be read as a flag.
func safeValue(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\n\r")
}
