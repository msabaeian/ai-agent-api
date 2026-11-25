package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/msabawellis/go-ai-agent/internal/config"
)

func prefixes(ss ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func TestClientIPSpoofing(t *testing.T) {
	trusted := prefixes("127.0.0.1/32", "::1/128")
	cases := []struct {
		remote, xff, want string
	}{
		{"203.0.113.9:1234", "1.2.3.4", "203.0.113.9"},                // untrusted peer: header ignored
		{"127.0.0.1:1234", "198.51.100.7", "198.51.100.7"},            // trusted proxy
		{"127.0.0.1:1234", "6.6.6.6, 198.51.100.7", "198.51.100.7"},   // spoofed prefix ignored
		{"127.0.0.1:1234", "198.51.100.7, 127.0.0.1", "198.51.100.7"}, // trusted hops skipped
		{"127.0.0.1:1234", "", "127.0.0.1"},                           // no header
		{"127.0.0.1:1234", "garbage", "127.0.0.1"},                    // malformed
		{"[::ffff:192.0.2.1]:80", "", "192.0.2.1"},                    // unmapped
		{"[fe80::1%eth0]:80", "", "fe80::1"},                          // zone stripped
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		got, err := ClientIP(r, trusted, "X-Forwarded-For")
		if err != nil || got.String() != c.want {
			t.Errorf("%s / %q: got %s err %v, want %s", c.remote, c.xff, got, err, c.want)
		}
	}
}

func TestVerifier(t *testing.T) {
	v := NewVerifier("a-very-long-token-value-0123456789abcdef")
	if !v.Check("a-very-long-token-value-0123456789abcdef") || v.Check("a-very-long-token-value-0123456789abcdeX") || v.Check("") {
		t.Fatal("verifier")
	}
}

func TestLimiterBoundedCardinality(t *testing.T) {
	l := NewKeyedLimiter(perMinute(60), 2, 3)
	for i := 0; i < 10; i++ {
		l.Allow(netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}).String())
	}
	if l.Len() != 3 {
		t.Fatalf("len %d", l.Len())
	}
	first, second, third := l.Allow("x"), l.Allow("x"), l.Allow("x")
	if !first || !second || third {
		t.Fatal("burst not enforced")
	}
}

func TestLoadTokenFilePermissions(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/token"
	if err := writeFile(path, "0123456789abcdef0123456789abcdef0123", 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(config.AuthConfig{TokenFile: path}); err == nil {
		t.Fatal("world-readable token accepted")
	}
	if err := chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(config.AuthConfig{TokenFile: path}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOK", "short")
	if _, err := LoadToken(config.AuthConfig{TokenEnv: "TOK"}); err == nil {
		t.Fatal("short token accepted")
	}
}

type memBans struct {
	mu     sync.Mutex
	fails  map[string]int
	banned map[string]bool
}

func (m *memBans) IsBanned(_ context.Context, ip string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.banned[ip], nil
}

func (m *memBans) RecordFailure(_ context.Context, ip string, max int, _ time.Duration, _ string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fails[ip]++
	if m.fails[ip] >= max {
		m.banned[ip] = true
	}
	return m.banned[ip], nil
}

func TestMiddleware(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	bans := &memBans{fails: map[string]int{}, banned: map[string]bool{}}
	cfg := config.AuthConfig{MaxFailedAttempts: 1, BanDuration: config.Duration(time.Hour), RequestsPerMinute: 1000, UnauthenticatedPerMinute: 1000, MaxTrackedClients: 100}
	mw := NewMiddleware(cfg, NewVerifier(token), bans, nil)
	h := mw.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	do := func(ip, path, auth string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = ip + ":5555"
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("192.0.2.1", "/health", ""); c != 401 {
		t.Fatalf("health without token %d", c)
	}
	if c := do("192.0.2.1", "/health", "Bearer "+token); c != 204 {
		t.Fatalf("health with token %d", c)
	}
	if c := do("192.0.2.1", "/ready", ""); c != 401 {
		t.Fatalf("missing token %d", c)
	}
	if bans.banned["192.0.2.1"] {
		t.Fatal("missing token banned by default")
	}
	if c := do("192.0.2.1", "/ready", "Bearer "+token); c != 204 {
		t.Fatalf("valid %d", c)
	}
	if c := do("192.0.2.2", "/ready", "Bearer wrong"); c != 401 {
		t.Fatalf("wrong %d", c)
	}
	if c := do("192.0.2.2", "/ready", "Bearer "+token); c != 403 {
		t.Fatalf("banned with valid token: %d", c)
	}
	if c := do("192.0.2.3", "/ready", "Basic abc"); c != 401 || !bans.banned["192.0.2.3"] {
		t.Fatalf("non-bearer scheme %d", c)
	}
}
