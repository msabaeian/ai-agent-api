// Package opencode implements the opencode CLI provider (`opencode run`).
//
// UNVERIFIED: written from the opencode CLI and config documentation
// (opencode.ai/docs, v1 and v2 pages) and tested only against the fake CLI
// in tests/fixtures/fakeopencode. Run `agent-server check-cli` and a real
// job on the target machine before relying on it. Assumptions to confirm:
//
//   - `opencode run --format json` prints one JSON event per line with
//     types step_start, text, tool_use, step_finish and error, each with a
//     top-level sessionID (ses_...).
//   - --session <id> resumes, --model provider/model, --agent, --variant
//     (provider-specific reasoning effort), and --standalone (2.x private
//     server that ends with the process).
//   - A prompt piped on stdin is read when stdin is not a terminal
//     (prompt_via: argument passes it after -- instead).
//   - OPENCODE_CONFIG_CONTENT is merged on top of the other config files,
//     and the agent "steps" option caps tool-use iterations.
//   - In `opencode run`, permission rules set to "ask" are rejected because
//     nobody can answer; the shipped profiles use only allow and deny.
package opencode

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
)

// RequiredFlags must appear in `opencode run --help`.
var RequiredFlags = []string{"--format", "--session", "--model"}

// ArgOptions are adapter-level settings that shape the argument list.
type ArgOptions struct {
	Agent      string
	Standalone bool
	// PromptAsArgument passes the prompt after -- instead of on stdin.
	PromptAsArgument bool
}

// OptionsFromConfig builds argument options from adapter configuration.
func OptionsFromConfig(cfg config.OpencodeConfig) ArgOptions {
	return ArgOptions{Agent: cfg.Agent, Standalone: *cfg.Standalone, PromptAsArgument: cfg.PromptVia == "argument"}
}

// FlagsInUse returns the optional flags the given options would pass.
func FlagsInUse(opt ArgOptions, effort bool) []string {
	var f []string
	if opt.Agent != "" {
		f = append(f, "--agent")
	}
	if effort {
		f = append(f, "--variant")
	}
	if opt.Standalone {
		f = append(f, "--standalone")
	}
	return f
}

// BuildArgs returns the argument slice (without the executable). With stdin
// prompts the prompt is not included.
func BuildArgs(req agent.ExecutionRequest, opt ArgOptions) ([]string, error) {
	if !safeValue(req.Model) {
		return nil, errors.New("unsafe model value")
	}
	args := []string{"run"}
	if opt.Standalone {
		args = append(args, "--standalone")
	}
	args = append(args, "--format", "json", "--model", req.Model)
	if req.Resume {
		if !safeValue(req.NativeSessionID) {
			return nil, errors.New("native session ID is required to resume")
		}
		args = append(args, "--session", req.NativeSessionID)
	}
	if opt.Agent != "" {
		if !safeValue(opt.Agent) {
			return nil, errors.New("unsafe agent value")
		}
		args = append(args, "--agent", opt.Agent)
	}
	if req.Effort != "" {
		if !safeValue(req.Effort) || strings.ContainsAny(req.Effort, " ,") {
			return nil, errors.New("unsafe effort value")
		}
		args = append(args, "--variant", req.Effort)
	}
	if opt.PromptAsArgument {
		args = append(args, "--", req.Prompt)
	}
	return args, nil
}

// ConfigContent builds the OPENCODE_CONFIG_CONTENT value: the profile's
// config file with server-controlled keys forced on top. Sharing and
// auto-update are always off, and the agent's step limit is set.
func ConfigContent(profileFile, agentName string, maxSteps int) (string, error) {
	cfg := map[string]any{}
	if profileFile != "" {
		b, err := os.ReadFile(profileFile)
		if err != nil {
			return "", errors.New("opencode profile config is unreadable")
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return "", errors.New("opencode profile config is not a JSON object")
		}
	}
	cfg["share"] = "disabled"
	cfg["autoupdate"] = false
	agents, _ := cfg["agent"].(map[string]any)
	if agents == nil {
		agents = map[string]any{}
	}
	a, _ := agents[agentName].(map[string]any)
	if a == nil {
		a = map[string]any{}
	}
	a["steps"] = maxSteps
	agents[agentName] = a
	cfg["agent"] = agents
	b, err := json.Marshal(cfg)
	return string(b), err
}

// safeValue rejects empty values and anything that could be read as a flag.
func safeValue(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\n\r")
}
