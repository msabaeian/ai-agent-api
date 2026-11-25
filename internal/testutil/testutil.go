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

type fakeBuild struct {
	once sync.Once
	path string
	err  error
}

var fakes sync.Map // package name -> *fakeBuild

// buildFake builds tests/fixtures/<name> once per test binary.
func buildFake(t testing.TB, name string) string {
	t.Helper()
	v, _ := fakes.LoadOrStore(name, &fakeBuild{})
	fb := v.(*fakeBuild)
	fb.once.Do(func() {
		dir, err := os.MkdirTemp("", name+"-")
		if err != nil {
			fb.err = err
			return
		}
		fb.path = filepath.Join(dir, name)
		gobin, err := exec.LookPath("go")
		if err != nil {
			fb.err = fmt.Errorf("go toolchain not found in PATH: %w", err)
			return
		}
		cmd := exec.Command(gobin, "build", "-o", fb.path, "github.com/msabawellis/go-ai-agent/tests/fixtures/"+name)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			fb.err = fmt.Errorf("build %s: %w\n%s", name, err, out)
		}
	})
	if fb.err != nil {
		t.Fatal(fb.err)
	}
	return fb.path
}

// FakeClaude builds tests/fixtures/fakeclaude and returns its path.
func FakeClaude(t testing.TB) string { return buildFake(t, "fakeclaude") }

// FakeOpencode builds tests/fixtures/fakeopencode and returns its path.
func FakeOpencode(t testing.TB) string { return buildFake(t, "fakeopencode") }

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
	// Opencode enables the opencode provider (fake CLI) with an
	// opencode_config for every profile.
	Opencode bool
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
    claudecode_config: %s
    browser: false
  development:
    claudecode_config: %s
    browser: false
  browser:
    claudecode_config: %s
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
	if o.Opencode {
		y = addOpencode(t, y, dir, perm, o)
	}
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

func addOpencode(t testing.TB, y, dir, perm string, o Options) string {
	t.Helper()
	fake := FakeOpencode(t)
	files := map[string]string{
		"readonly":    `{"permission":{"edit":"deny","bash":"deny","webfetch":"deny"}}`,
		"development": `{"permission":{"edit":"allow","bash":{"*":"deny","go test *":"allow"}}}`,
		"browser":     `{"mcp":{"browser":{"type":"local","command":["fake-browser-mcp"],"enabled":true}},"permission":{"edit":"deny","bash":"deny"}}`,
	}
	for name, body := range files {
		p := filepath.Join(perm, "oc-"+name+".json")
		must(t, os.WriteFile(p, []byte(body), 0o600))
		line := "    claudecode_config: " + filepath.Join(perm, name+".json") + "\n"
		y = strings.Replace(y, line, line+"    opencode_config: "+p+"\n", 1)
	}
	block := fmt.Sprintf(`  opencode:
    enabled: true
    executable: %s
    default_model: anthropic/claude-sonnet-5-5
    allowed_models: [anthropic/claude-sonnet-5-5, openai/gpt-5]
    max_steps: 20
    max_output_bytes: %d
    max_line_bytes: %d
    browser_enabled: %t
`, fake, o.MaxOutputBytes, o.MaxLineBytes, o.BrowserEnabled)
	return strings.Replace(y, "projects:\n", block+"projects:\n", 1)
}
