package opencode

import (
	"strings"

	"github.com/msabawellis/go-ai-agent/internal/agent"
)

// classify maps opencode error names, HTTP status codes and text to a
// normalized error code. Unknown evidence gives PROCESS_FAILED.
func classify(name string, status int, texts ...string) string {
	switch name {
	case "ProviderAuthError", "provider.auth":
		return agent.ErrAuthenticationRequired
	case "ProviderModelNotFoundError", "ModelNotFoundError", "provider.no-route":
		return agent.ErrModelUnavailable
	case "provider.transport":
		return agent.ErrProviderUnavailable
	}
	switch status {
	case 401, 403:
		return agent.ErrAuthenticationRequired
	case 429:
		return agent.ErrRateLimited
	}
	t := strings.ToLower(name + "\n" + strings.Join(texts, "\n"))
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(t, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("session not found", "no session found", "notfounderror: session"):
		return agent.ErrSessionNotFound
	case has("api key", "unauthorized", "not authenticated", "auth login", "authentication"):
		return agent.ErrAuthenticationRequired
	case has("rate limit", "rate_limit", "too many requests", "usage limit", "quota"):
		return agent.ErrRateLimited
	case has("model unavailable") || has("model") && has("not found", "not available", "unknown model", "does not exist"):
		return agent.ErrModelUnavailable
	case has("permission") && has("denied", "rejected", "not allowed"):
		return agent.ErrPermissionDenied
	}
	return agent.ErrProcessFailed
}
