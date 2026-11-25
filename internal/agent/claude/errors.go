package claude

import (
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
)

// classify maps CLI evidence to a normalized error code. It only returns a
// specific code when the text supports it; otherwise PROCESS_FAILED.
func classify(subtype string, texts ...string) string {
	switch subtype {
	case "error_max_turns":
		return agent.ErrMaxTurns
	}
	t := strings.ToLower(strings.Join(texts, "\n"))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(t, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("no conversation found", "session not found", "no session found"):
		return agent.ErrSessionNotFound
	case has("not logged in", "please run /login", "invalid api key", "authentication_error", "oauth token has expired", "login required"):
		return agent.ErrAuthenticationRequired
	case has("rate limit", "rate_limit", "usage limit", "429 too many"):
		return agent.ErrRateLimited
	case has("model") && has("not found", "not available", "invalid model", "does not exist", "unknown model"):
		return agent.ErrModelUnavailable
	case has("captcha", "approve in the browser", "waiting for user", "requires your approval", "user action required"):
		return agent.ErrUserActionRequired
	case has("chrome") && has("not connected", "not available", "unavailable", "extension not", "could not connect", "not installed"):
		return agent.ErrBrowserUnavailable
	case has("permission denied", "not allowed", "permission to use"):
		return agent.ErrPermissionDenied
	}
	return agent.ErrProcessFailed
}

// truncate bounds diagnostic text stored with a failed job.
func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
