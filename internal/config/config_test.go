package config

import (
	"bytes"
	"encoding/json"

	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T) (dir string, base string) {
	t.Helper()
	dir = t.TempDir()
	for _, d := range []string{"ws", "perm"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "perm", "ro.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	base = `
database:
  path: data/server.db
projects:
  general: ws
permission_profiles:
  readonly:
    claudecode_config: perm/ro.json
`
	return dir, base
}

func TestDefaultsAndRelativePaths(t *testing.T) {
	dir, base := writeFixture(t)
	cfg, err := Parse([]byte(base), filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if cfg.Projects["general"] != filepath.Join(real, "ws") {
		t.Fatalf("project path %s", cfg.Projects["general"])
	}
	if cfg.Database.Path != filepath.Join(dir, "data", "server.db") {
		t.Fatalf("db path %s", cfg.Database.Path)
	}
	if cfg.Server.Host != "127.0.0.1" || cfg.Workers.Concurrency != 2 || cfg.Auth.BanDuration.D() != 10*time.Minute ||
		cfg.Workers.MaximumTimeout.D() != 6*time.Hour || cfg.Providers.Claude.MaxTurns != 100 || cfg.Auth.BanMissingToken {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if len(cfg.Auth.TrustedProxyPrefixes()) != 2 {
		t.Fatal("trusted proxies")
	}
}

func TestRejectsUnknownFields(t *testing.T) {
	dir, base := writeFixture(t)
	if _, err := Parse([]byte(base+"bogus: 1\n"), filepath.Join(dir, "c.yaml")); err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestValidationErrors(t *testing.T) {
	dir, base := writeFixture(t)
	cases := map[string]string{
		"missing project dir": strings.Replace(base, "general: ws", "general: nope", 1),
		"bad model default":   base + "providers:\n  claude:\n    default_model: gpt\n",
		"flag-like model":     base + "providers:\n  claude:\n    allowed_models: [\"--x\"]\n    default_model: \"--x\"\n",
		"bad timeout order":   base + "workers:\n  default_timeout: 7h\n  maximum_timeout: 6h\n",
		"bad proxy":           base + "auth:\n  trusted_proxies: [nonsense]\n",
		"missing settings":    strings.Replace(base, "perm/ro.json", "perm/none.json", 1),
		"bad default profile": base + "defaults:\n  permission_profile: admin\n",
		"long socket":         base + "workers:\n  socket: /" + strings.Repeat("s", 120) + "\n",
		"public bad host":     base + "server:\n  host: example.com\n",
		"bare without key":    base + "providers:\n  claude:\n    bare: true\n",
		"bad setting source":  base + "providers:\n  claude:\n    setting_sources: global\n",
		"bad tool name":       strings.Replace(base, "claudecode_config: perm/ro.json", "claudecode_config: perm/ro.json\n    tools: [\"Read,Bash\"]", 1),
		"bad default effort":  base + "providers:\n  claude:\n    default_effort: turbo\n",
		"opencode no models":  base + "providers:\n  opencode:\n    enabled: true\n",
		"opencode bad model":  base + "providers:\n  opencode:\n    enabled: true\n    default_model: \"a b\"\n    allowed_models: [\"a b\"]\n",
		"default disabled":    base + "defaults:\n  provider: opencode\n",
		"no provider":         base + "providers:\n  claude:\n    enabled: false\n",
		"bad prompt_via":      base + "providers:\n  opencode:\n    enabled: true\n    default_model: a/b\n    allowed_models: [a/b]\n    prompt_via: file\n",
		"profile no policy":   strings.Replace(base, "    claudecode_config: perm/ro.json\n", "    browser: false\n", 1),
		"old settings key":    strings.Replace(base, "claudecode_config: perm/ro.json", "settings: perm/ro.json", 1),
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y), filepath.Join(dir, "c.yaml")); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestCanonicalDirResolvesSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real")
	_ = os.Mkdir(target, 0o700)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	got, err := CanonicalDir(link)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(target)
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	if _, err := CanonicalDir("relative"); err == nil {
		t.Fatal("relative accepted")
	}
}

func TestValidIdentifier(t *testing.T) {
	for _, ok := range []string{"sonnet", "claude-sonnet-4-5", "opus[1m]", "a.b_c"} {
		if !ValidIdentifier(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "-x", "a b", "a/b", "a;b", strings.Repeat("x", 65)} {
		if ValidIdentifier(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestExampleConfigKeys checks every key in configs/config.example.yaml is
// known (paths in it do not exist here, so only decoding is checked).
func TestExampleConfigKeys(t *testing.T) {
	raw, err := os.ReadFile("../../configs/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	if !c.Providers.Claude.BrowserEnabled || len(c.PermissionProfiles["readonly"].Tools) != 3 {
		t.Fatal("example not decoded as expected")
	}
}

func TestOpencodeConfig(t *testing.T) {
	dir, base := writeFixture(t)
	must := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, "perm", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	must("oc.json", `{"permission":{"edit":"deny"}}`)
	must("oc-browser.json", `{"permission":{"edit":"deny"}}`)
	must("oc-bad.json", `[1,2]`)
	oc := "providers:\n  opencode:\n    enabled: true\n    default_model: anthropic/claude-sonnet-5-5\n    allowed_models: [anthropic/claude-sonnet-5-5, ollama/llama3:8b]\n"
	y := strings.Replace(base, "    claudecode_config: perm/ro.json\n", "    claudecode_config: perm/ro.json\n    opencode_config: perm/oc.json\n", 1) + oc
	cfg, err := Parse([]byte(y), filepath.Join(dir, "c.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	v, ok := cfg.Provider(ProviderOpencode)
	if !ok || v.PresetSessionID || v.CumulativeCost || v.MaxTurns != 100 || len(v.EffortLevels) != 4 {
		t.Fatalf("view: %+v", v)
	}
	if got := cfg.PermissionProfiles["readonly"].PolicyFile(ProviderOpencode); got != filepath.Join(dir, "perm", "oc.json") {
		t.Fatalf("policy file %s", got)
	}
	if names := cfg.ProviderNames(); len(names) != 2 {
		t.Fatalf("names %v", names)
	}
	// A browser profile needs an MCP server in its opencode config.
	browser := strings.Replace(y, "permission_profiles:\n", "permission_profiles:\n  browser:\n    browser: true\n    opencode_config: perm/oc-browser.json\n", 1)
	if _, err := Parse([]byte(browser), filepath.Join(dir, "c.yaml")); err == nil || !strings.Contains(err.Error(), "MCP") {
		t.Fatalf("expected MCP error, got %v", err)
	}
	must("oc-browser.json", `{"mcp":{"playwright":{"type":"local","command":["npx","@playwright/mcp@latest"]}}}`)
	if _, err := Parse([]byte(browser), filepath.Join(dir, "c.yaml")); err != nil {
		t.Fatalf("browser profile with MCP: %v", err)
	}
	bad := strings.Replace(y, "perm/oc.json", "perm/oc-bad.json", 1)
	if _, err := Parse([]byte(bad), filepath.Join(dir, "c.yaml")); err == nil {
		t.Fatal("expected JSON object error")
	}
}

func TestOpencodeDebugPortStaysLocal(t *testing.T) {
	cases := map[string]bool{
		`["npx","chrome-devtools-mcp@latest","--isolated"]`:                                     true,
		`["npx","chrome-devtools-mcp@latest","--autoConnect"]`:                                  true,
		`["npx","chrome-devtools-mcp@latest","--browserUrl","http://127.0.0.1:9222"]`:           true,
		`["npx","chrome-devtools-mcp@latest","--browser-url=http://localhost:9222"]`:            true,
		`["npx","chrome-devtools-mcp@latest","--browserUrl","http://192.168.1.5:9222"]`:         false,
		`["npx","chrome-devtools-mcp@latest","--wsEndpoint=ws://example.com:9222/devtools"]`:    false,
		`["npx","chrome-devtools-mcp@latest","--chromeArg=--remote-debugging-address=0.0.0.0"]`: false,
	}
	for cmd, ok := range cases {
		var args []any
		if err := json.Unmarshal([]byte(cmd), &args); err != nil {
			t.Fatal(err)
		}
		if err := checkDebugPortArgs(args); (err == nil) != ok {
			t.Errorf("%s: err=%v", cmd, err)
		}
	}
}

func TestOpencodeBaseConfigModels(t *testing.T) {
	dir, base := writeFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "perm", "oc.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "perm", "ollama.json"), []byte(`{"provider":{"ollama":{"models":{"glm-5.3:cloud":{}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	y := strings.Replace(base, "    claudecode_config: perm/ro.json\n", "    claudecode_config: perm/ro.json\n    opencode_config: perm/oc.json\n", 1) +
		"providers:\n  opencode:\n    enabled: true\n    base_config: perm/ollama.json\n    default_model: ollama/glm-5.3:cloud\n    allowed_models: [ollama/glm-5.3:cloud, anthropic/claude-sonnet-5-5]\n"
	if _, err := Parse([]byte(y), filepath.Join(dir, "c.yaml")); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(y, "[ollama/glm-5.3:cloud, ", "[ollama/glm-5.3:cloud, ollama/missing:cloud, ", 1)
	if _, err := Parse([]byte(bad), filepath.Join(dir, "c.yaml")); err == nil || !strings.Contains(err.Error(), "missing:cloud") {
		t.Fatalf("expected missing model error, got %v", err)
	}
}
