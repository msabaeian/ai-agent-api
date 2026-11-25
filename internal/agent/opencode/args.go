// Package opencode implements the opencode CLI provider (`opencode run`).
//
// Checked on macOS with opencode 2.4.1 (real runs against Ollama Cloud):
//
//   - `opencode run --format json` prints one JSON event per line: step_start,
//     text, tool_use, step_finish, retry and error, each with a top-level
//     sessionID (ses_...). Errors are {"type":"error","error":{"type",
//     "message"}} on stdout with exit status 1; stderr stays empty.
//   - Plain `opencode run` talks to a shared background service that ignores
//     the client's OPENCODE_CONFIG_CONTENT, so permission rules would not
//     apply. The adapter therefore always passes --standalone (a private
//     server that ends with the process), where the env config, permissions
//     and the step limit are honoured.
//   - Effort is a model variant: --model provider/model#variant (there is no
//     --variant flag).
//   - --session <ses_...> resumes; an unknown ses_ ID silently creates a new
//     session, so a lost native session cannot be detected.
//   - A prompt piped on stdin is read when no message argument is given.
//   - Denied tools are removed from the toolset (nothing waits for approval).
package opencode

import (
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
)

// RequiredFlags must appear in `opencode run --help` or `opencode --help`.
// --standalone is required: without it permission rules are not enforced.
var RequiredFlags = []string{"--format", "--session", "--model", "--standalone"}

// ArgOptions are adapter-level settings that shape the argument list.
type ArgOptions struct {
	Agent string
	// PromptAsArgument passes the prompt after -- instead of on stdin.
	PromptAsArgument bool
}

// OptionsFromConfig builds argument options from adapter configuration.
func OptionsFromConfig(cfg config.OpencodeConfig) ArgOptions {
	return ArgOptions{Agent: cfg.Agent, PromptAsArgument: cfg.PromptVia == "argument"}
}

// FlagsInUse returns the optional flags the given options would pass.
func FlagsInUse(opt ArgOptions, effort bool) []string {
	var f []string
	if opt.Agent != "" {
		f = append(f, "--agent")
	}
	if effort {
		f = append(f, "#variant")
	}
	return f
}

// BuildArgs returns the argument slice (without the executable). With stdin
// prompts the prompt is not included.
func BuildArgs(req agent.ExecutionRequest, opt ArgOptions) ([]string, error) {
	if !safeValue(req.Model) || strings.Contains(req.Model, "#") {
		return nil, errors.New("unsafe model value")
	}
	model := req.Model
	if req.Effort != "" {
		if !safeValue(req.Effort) || strings.ContainsAny(req.Effort, " ,#/") {
			return nil, errors.New("unsafe effort value")
		}
		model += "#" + req.Effort
	}
	args := []string{"run", "--standalone", "--format", "json", "--model", model}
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
	if opt.PromptAsArgument {
		args = append(args, "--", req.Prompt)
	}
	return args, nil
}

// ConfigContent builds the OPENCODE_CONFIG_CONTENT value: the server's
// base config (for example provider definitions), the profile's config on
// top of it, and server-controlled keys forced last. Sharing and
// auto-update are always off, and the agent's step limit is set.
// BrowserProfileToken in a profile's opencode config (typically the browser
// MCP server's --userDataDir argument) is replaced with the server's
// dedicated browser profile directory (providers.opencode.browser_profile_dir).
const BrowserProfileToken = "{agent:browser_profile_dir}"

func ConfigContent(baseFile, profileFile, agentName string, maxSteps int) (string, error) {
	cfg := map[string]any{}
	for _, f := range []string{baseFile, profileFile} {
		if f == "" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return "", errors.New("opencode config file is unreadable")
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return "", errors.New("opencode config file is not a JSON object")
		}
		merge(cfg, m)
	}
	cfg["share"] = "disabled"
	cfg["autoupdate"] = false
	merge(cfg, map[string]any{"agent": map[string]any{agentName: map[string]any{"steps": maxSteps}}})
	b, err := json.Marshal(cfg)
	return string(b), err
}

// merge copies src into dst, merging nested objects key by key.
func merge(dst, src map[string]any) {
	for k, v := range src {
		if sv, ok := v.(map[string]any); ok {
			if dv, ok := dst[k].(map[string]any); ok {
				merge(dv, sv)
				continue
			}
		}
		dst[k] = v
	}
}

// safeValue rejects empty values and anything that could be read as a flag.
func safeValue(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\n\r")
}

// WithBrowserProfile replaces BrowserProfileToken in content (JSON) with dir.
// It reports whether the token was present, so the caller can serialize
// jobs that share the profile.
func WithBrowserProfile(content, dir string) (string, bool, error) {
	if !strings.Contains(content, BrowserProfileToken) {
		return content, false, nil
	}
	if dir == "" {
		return "", true, errors.New("opencode config uses " + BrowserProfileToken + " but no browser profile directory is configured")
	}
	quoted, err := json.Marshal(dir)
	if err != nil {
		return "", true, err
	}
	return strings.ReplaceAll(content, BrowserProfileToken, string(quoted[1:len(quoted)-1])), true, nil
}
