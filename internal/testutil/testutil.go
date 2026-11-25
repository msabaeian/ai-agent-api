// Package testutil provides helpers shared by tests: building the fake
// Claude CLI and writing a temporary configuration.
package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/msabawellis/go-ai-agent/internal/config"
)

var (
	fakeOnce sync.Once
	fakePath string
	fakeErr  error
)

// FakeClaude builds tests/fixtures/fakeclaude once per test binary and
// returns its path.
func FakeClaude(t testing.TB) string {
	t.Helper()
	fakeOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakeclaude-")
		if err != nil {
			fakeErr = err
			return
		}
		fakePath = filepath.Join(dir, "fakeclaude")
		gobin, err := exec.LookPath("go")
		if err != nil {
			fakeErr = fmt.Errorf("go toolchain not found in PATH: %w", err)
			return
		}
		cmd := exec.Command(gobin, "build", "-o", fakePath, "github.com/msabawellis/go-ai-agent/tests/fixtures/fakeclaude")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeErr = fmt.Errorf("build fake claude: %w\n%s", err, out)
		}
	})
	if fakeErr != nil {
		t.Fatal(fakeErr)
	}
	return fakePath
}

// Options adjust the generated configuration.
type Options struct {
	Socket         string
	Concurrency    int
	MaxQueued      int
	BrowserEnabled bool
	MaxOutputBytes int64
	MaxLineBytes   int64
	Extra          string // appended YAML (top-level keys not otherwise set)
	Projects       []string
	AuthYAML       string
}

// Config writes a configuration using the fake CLI under a temp dir and
// loads it. HOME is pointed at the temp dir so fake session state is
// isolated.
func Config(t testing.TB, o Options) *config.Config {
	t.Helper()
	dir := ShortTempDir(t)
	t.Setenv("HOME", dir)
	t.Setenv("FAKE_CLAUDE_STATE", "")
	fake := FakeClaude(t)
	perm := filepath.Join(dir, "perm")
	must(t, os.MkdirAll(perm, 0o700))
	for _, n := range []string{"readonly", "development", "browser"} {
		must(t, os.WriteFile(filepath.Join(perm, n+".json"), []byte(`{"permissions":{"defaultMode":"dontAsk","allow":["Read"]}}`), 0o600))
	}
	if len(o.Projects) == 0 {
		o.Projects = []string{"general"}
	}
	var projects strings.Builder
	for _, p := range o.Projects {
		pd := filepath.Join(dir, "ws", p)
		must(t, os.MkdirAll(pd, 0o700))
		fmt.Fprintf(&projects, "  %s: %s\n", p, pd)
	}
	if o.Concurrency == 0 {
		o.Concurrency = 2
	}
	if o.MaxQueued == 0 {
		o.MaxQueued = 100
	}
	if o.MaxOutputBytes == 0 {
		o.MaxOutputBytes = 1 << 20
	}
	if o.MaxLineBytes == 0 {
		o.MaxLineBytes = 256 << 10
	}
	if o.AuthYAML == "" {
		o.AuthYAML = "  token_env: AGENT_API_TOKEN\n  requests_per_minute: 10000\n  unauthenticated_requests_per_minute: 10000\n"
	}
	y := fmt.Sprintf(`server:
  host: 127.0.0.1
  port: 18080
auth:
%sdatabase:
  path: %s
workers:
  concurrency: %d
  max_queued_jobs: %d
  default_timeout: 60s
  maximum_timeout: 120s
  termination_grace: 1s
  poll_interval: 50ms
  socket: %q
  socket_mode: 0600
  state_dir: %s
providers:
  claude:
    executable: %s
    allowed_models: [opus, sonnet, haiku]
    max_output_bytes: %d
    max_line_bytes: %d
    browser_enabled: %t
projects:
%spermission_profiles:
  readonly:
    settings: %s
    browser: false
  development:
    settings: %s
    browser: false
  browser:
    settings: %s
    browser: true
defaults:
  project: %s
  permission_profile: readonly
storage:
  raw_output_dir: %s
%s`, o.AuthYAML, filepath.Join(dir, "db", "server.db"), o.Concurrency, o.MaxQueued, o.Socket, filepath.Join(dir, "state"), fake,
		o.MaxOutputBytes, o.MaxLineBytes, o.BrowserEnabled, projects.String(),
		filepath.Join(perm, "readonly.json"), filepath.Join(perm, "development.json"), filepath.Join(perm, "browser.json"),
		o.Projects[0], filepath.Join(dir, "raw"), o.Extra)
	path := filepath.Join(dir, "config.yaml")
	must(t, os.WriteFile(path, []byte(y), 0o600))
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load test config: %v\n%s", err, y)
	}
	return cfg
}

// ShortTempDir returns a temp dir with a short path (Unix socket limits on
// macOS are 104 bytes; t.TempDir paths can exceed that).
func ShortTempDir(t testing.TB) string {
	t.Helper()
	base := os.TempDir()
	if runtime.GOOS == "darwin" {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "as-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	real, err := filepath.EvalSymlinks(dir)
	must(t, err)
	return real
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
