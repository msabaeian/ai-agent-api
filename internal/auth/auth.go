// Package auth implements bearer-token authentication, persistent IP bans,
// rate limiting and trusted-proxy client IP resolution.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/httpx"
)

// MinTokenLength is the minimum accepted token length (openssl rand -hex 32
// produces 64 characters).
const MinTokenLength = 32

// LoadToken reads the API token from the configured file or environment
// variable. The token value is never logged.
func LoadToken(cfg config.AuthConfig) (string, error) {
	var tok string
	switch {
	case cfg.TokenFile != "":
		st, err := os.Stat(cfg.TokenFile)
		if err != nil {
			return "", fmt.Errorf("token file: %w", err)
		}
		if st.Mode().Perm()&0o077 != 0 {
			return "", errors.New("token file must not be readable by group or others (chmod 600)")
		}
		b, err := os.ReadFile(cfg.TokenFile)
		if err != nil {
			return "", fmt.Errorf("token file: %w", err)
		}
		tok = strings.TrimSpace(string(b))
	default:
		tok = strings.TrimSpace(os.Getenv(cfg.TokenEnv))
		if tok == "" {
			return "", fmt.Errorf("environment variable %s is not set", cfg.TokenEnv)
		}
	}
	if len(tok) < MinTokenLength {
		return "", fmt.Errorf("API token must be at least %d characters", MinTokenLength)
	}
	return tok, nil
}

// Verifier compares presented tokens in constant time using fixed-length
// SHA-256 digests.
type Verifier struct{ sum [32]byte }

// NewVerifier hashes the expected token.
func NewVerifier(token string) *Verifier { return &Verifier{sum: sha256.Sum256([]byte(token))} }

// Check reports whether presented matches.
func (v *Verifier) Check(presented string) bool {
	got := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(got[:], v.sum[:]) == 1
}

// BanStore is the persistence the middleware needs.
type BanStore interface {
	IsBanned(ctx context.Context, ip string) (bool, error)
	RecordFailure(ctx context.Context, ip string, maxAttempts int, duration time.Duration, reason string) (bool, error)
}

// Middleware enforces bans, rate limits and bearer authentication.
type Middleware struct {
	cfg      config.AuthConfig
	verifier *Verifier
	bans     BanStore
	unauth   *KeyedLimiter
	authed   *KeyedLimiter
	log      *slog.Logger
	// Public lists exact paths served without authentication (liveness).
	Public map[string]bool
}

// NewMiddleware builds the middleware.
func NewMiddleware(cfg config.AuthConfig, verifier *Verifier, bans BanStore, log *slog.Logger) *Middleware {
	if log == nil {
		log = slog.Default()
	}
	return &Middleware{
		cfg:      cfg,
		verifier: verifier,
		bans:     bans,
		unauth:   NewKeyedLimiter(perMinute(cfg.UnauthenticatedPerMinute), cfg.UnauthenticatedPerMinute, cfg.MaxTrackedClients),
		authed:   NewKeyedLimiter(perMinute(cfg.RequestsPerMinute), cfg.RequestsPerMinute, cfg.MaxTrackedClients),
		log:      log,
		Public:   map[string]bool{"/health": true},
	}
}

type ctxKey struct{}

// ClientIPFrom returns the client IP resolved by the middleware.
func ClientIPFrom(ctx context.Context) netip.Addr {
	ip, _ := ctx.Value(ctxKey{}).(netip.Addr)
	return ip
}

// Wrap returns the protected handler.
func (m *Middleware) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip, err := ClientIP(r, m.cfg.TrustedProxyPrefixes(), m.cfg.ClientIPHeader)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "INVALID_CLIENT_ADDRESS", "could not determine client address")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, ip))
		ipKey := ip.String()

		if m.Public[r.URL.Path] {
			if !m.unauth.Allow(ipKey) {
				tooMany(w)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		banned, err := m.bans.IsBanned(r.Context(), ipKey)
		if err != nil {
			m.log.Error("ban lookup failed", "err", err)
			httpx.WriteError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "service temporarily unavailable")
			return
		}
		if banned {
			httpx.WriteError(w, http.StatusForbidden, "FORBIDDEN", "access from this address is blocked")
			return
		}

		token, present := bearer(r)
		if !present || !m.verifier.Check(token) {
			// Unauthenticated traffic has its own, stricter limiter.
			if !m.unauth.Allow(ipKey) {
				tooMany(w)
				return
			}
			if present || m.cfg.BanMissingToken {
				reason := "invalid token"
				if !present {
					reason = "missing token"
				}
				nowBanned, err := m.bans.RecordFailure(r.Context(), ipKey, m.cfg.MaxFailedAttempts, m.cfg.BanDuration.D(), reason)
				if err != nil {
					m.log.Error("record auth failure", "err", err)
				} else if nowBanned {
					m.log.Warn("client address banned", "ip", ipKey, "reason", reason, "duration", m.cfg.BanDuration.D())
				}
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="agent-server"`)
			httpx.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing or invalid bearer token")
			return
		}
		if !m.authed.Allow(ipKey) {
			tooMany(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	httpx.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests")
}

// bearer extracts the token. present is true if an Authorization header with
// a Bearer scheme was sent, even if the token is empty.
func bearer(r *http.Request) (token string, present bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimSpace(tok), true
}
