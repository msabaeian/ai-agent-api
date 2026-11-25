package opencode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/testutil"
)

func TestBuildArgs(t *testing.T) {
	req := agent.ExecutionRequest{Model: "anthropic/claude-sonnet-5-5", Prompt: "hi", Effort: "high"}
	opt := ArgOptions{Agent: "build"}
	args, err := BuildArgs(req, opt)
	if err != nil {
		t.Fatal(err)
	}
	want := "run --standalone --format json --model anthropic/claude-sonnet-5-5#high --agent build"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("args:\n got %s\nwant %s", got, want)
	}
	req.Resume, req.NativeSessionID = true, "ses_abc"
	opt.PromptAsArgument = true
	args, _ = BuildArgs(req, opt)
	if got := strings.Join(args, " "); !strings.Contains(got, "--session ses_abc") || !strings.HasSuffix(got, "-- hi") {
		t.Fatalf("resume args: %s", got)
	}
	for _, bad := range []agent.ExecutionRequest{
		{Model: "--x"}, {Model: "a/b", Effort: "-v"}, {Model: "a/b", Effort: "x#y"}, {Model: "a/b#c"}, {Model: "a/b", Resume: true},
	} {
		if _, err := BuildArgs(bad, ArgOptions{}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if fl := FlagsInUse(ArgOptions{Agent: "build"}, true); len(fl) != 2 {
		t.Fatalf("flags %v", fl)
	}
}

func TestConfigContentForcesServerKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "p.json")
	_ = os.WriteFile(p, []byte(`{"share":"auto","autoupdate":true,"agent":{"build":{"steps":999,"temperature":0.1}},"permission":{"edit":"deny"}}`), 0o600)
	base := filepath.Join(t.TempDir(), "b.json")
	_ = os.WriteFile(base, []byte(`{"provider":{"ollama":{"options":{"baseURL":"http://localhost:11434/v1"}}},"agent":{"build":{"temperature":0.9,"top_p":0.5}}}`), 0o600)
	s, err := ConfigContent(base, p, "build", 7)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(s), &m)
	b := m["agent"].(map[string]any)["build"].(map[string]any)
	if m["share"] != "disabled" || m["autoupdate"] != false || b["steps"].(float64) != 7 || b["temperature"].(float64) != 0.1 ||
		m["permission"].(map[string]any)["edit"] != "deny" || b["top_p"].(float64) != 0.5 || m["provider"] == nil {
		t.Fatalf("content: %s", s)
	}
}

func TestStreamParsing(t *testing.T) {
	var s Stream
	lines := []string{
		`{"type":"step_start","sessionID":"ses_1","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_1","part":{"type":"text","text":"Let me look."}}`,
		`{"type":"tool_use","sessionID":"ses_1","part":{"type":"tool","tool":"read","state":{"status":"completed"}}}`,
		`{"type":"step_finish","sessionID":"ses_1","part":{"type":"step-finish","reason":"tool-calls","cost":0.25,"tokens":{"input":5,"output":6,"reasoning":1}}}`,
		`not json`,
		`{"type":"step_start","sessionID":"ses_1","part":{"type":"step-start"}}`,
		`{"type":"text","sessionID":"ses_1","part":{"type":"text","text":"Final answer."}}`,
		`{"type":"step_finish","sessionID":"ses_1","part":{"type":"step-finish","reason":"stop","cost":0.5,"tokens":{"input":1,"output":2,"reasoning":0}}}`,
	}
	var ids []string
	for _, l := range lines {
		if id := s.Feed([]byte(l)); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 || ids[0] != "ses_1" || s.Answer() != "Final answer." || *s.CostUSD != 0.75 ||
		*s.InputTokens != 6 || *s.OutputTokens != 9 || s.Steps != 2 || s.LastReason != "stop" || s.Malformed != 1 {
		t.Fatalf("stream: %+v answer=%q", s, s.Answer())
	}
	s.Feed([]byte(`{"type":"error","sessionID":"ses_1","error":{"name":"APIError","data":{"message":"slow down","statusCode":429}}}`))
	if s.ErrName != "APIError" || classify(s.ErrName, s.ErrStatus, s.ErrMessage) != agent.ErrRateLimited {
		t.Fatalf("error: %+v", s)
	}
	// Shape observed on opencode 2.4.1.
	var s2 Stream
	s2.Feed([]byte(`{"type":"retry","sessionID":"ses_2","attempt":2,"error":{"type":"provider.transport","message":"ECONNREFUSED"}}`))
	s2.Feed([]byte(`{"type":"error","timestamp":1,"sessionID":"ses_2","error":{"type":"provider.no-route","message":"Model unavailable: ollama/glm-5.3:cloud"}}`))
	if s2.Retries != 1 || s2.ErrName != "provider.no-route" || classify(s2.ErrName, 0, s2.ErrMessage) != agent.ErrModelUnavailable {
		t.Fatalf("2.4.1 error: %+v", s2)
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]string{
		"ProviderAuthError":          agent.ErrAuthenticationRequired,
		"ProviderModelNotFoundError": agent.ErrModelUnavailable,
	}
	for name, want := range cases {
		if got := classify(name, 0); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := classify("", 0, "Error: Session not found: ses_x"); got != agent.ErrSessionNotFound {
		t.Errorf("session: %s", got)
	}
	if got := classify("", 0, "something odd"); got != agent.ErrProcessFailed {
		t.Errorf("default: %s", got)
	}
}

func newProvider(t *testing.T, o testutil.Options) (*Provider, *config.Config) {
	o.Opencode = true
	cfg := testutil.Config(t, o)
	return New(cfg, nil), cfg
}

func request(cfg *config.Config, prompt string) agent.ExecutionRequest {
	return agent.ExecutionRequest{
		JobID: uuid.NewString(), SessionID: uuid.NewString(), Model: "anthropic/claude-sonnet-5-5", Prompt: prompt,
		Project: "general", WorkingDirectory: cfg.Projects["general"], PermissionProfile: "readonly",
		MaxTurns: 20, Timeout: 30 * time.Second,
	}
}

func stateFile(id, ext string) string {
	return filepath.Join(os.Getenv("HOME"), ".fake-opencode", id+ext)
}

func TestExecuteNewAndResume(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	t.Setenv("AGENT_API_TOKEN", "secret")
	req := request(cfg, "remember RED-5 FAKE_ENV=AGENT_API_TOKEN")
	req.Effort = "max"
	var observed string
	res, err := p.Execute(context.Background(), req, agent.ObserverFunc(func(id string) error { observed = id; return nil }))
	if err != nil || res.Failed() {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	if !strings.HasPrefix(observed, "ses_") || res.NativeSessionID != observed {
		t.Fatalf("observed %q res %q", observed, res.NativeSessionID)
	}
	for _, want := range []string{"RED-5", "variant=max", "agent=build", "standalone=on", "AGENT_API_TOKEN=unset", "(model anthropic/claude-sonnet-5-5)"} {
		if !strings.Contains(res.Answer, want) {
			t.Errorf("answer missing %q: %s", want, res.Answer)
		}
	}
	// The isolated config home and forced config reached the CLI.
	conf, _ := os.ReadFile(stateFile(observed, ".config"))
	if !strings.Contains(string(conf), `"share":"disabled"`) || !strings.Contains(string(conf), `"steps":20`) || !strings.Contains(string(conf), `"edit":"deny"`) {
		t.Fatalf("config content: %s", conf)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workers.StateDir, "opencode-config-home")); err != nil {
		t.Fatalf("config home: %v", err)
	}
	req2 := request(cfg, "what was it?")
	req2.Resume, req2.NativeSessionID = true, observed
	res, _ = p.Execute(context.Background(), req2, nil)
	if res.Failed() || !strings.Contains(res.Answer, "Earlier in this session: remember RED-5") {
		t.Fatalf("resume: %+v", res)
	}
}

func TestExecuteFailures(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	cases := map[string]string{
		"FAKE_OLDERROR=ProviderAuthError":        agent.ErrAuthenticationRequired,
		"FAKE_OLDERROR=APIError FAKE_STATUS=429": agent.ErrRateLimited,
		"FAKE_ERROR=provider.no-route":           agent.ErrModelUnavailable,
		"FAKE_ERROR=provider.transport":          agent.ErrProviderUnavailable,
		"FAKE_MAX_STEPS":                         agent.ErrMaxTurns,
		"FAKE_NO_SESSION":                        agent.ErrInvalidProviderOutput,
		"FAKE_EXIT=3":                            agent.ErrProcessFailed,
	}
	for prompt, want := range cases {
		res, _ := p.Execute(context.Background(), request(cfg, prompt), nil)
		if res.ErrorCode != want {
			t.Errorf("%s: got %s (%s)", prompt, res.ErrorCode, res.ErrorMessage)
		}
	}
	req := request(cfg, "FAKE_TOOLS_ONLY")
	req.MaxTurns = 1
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrMaxTurns {
		t.Errorf("tools only: %s", res.ErrorCode)
	}
	// opencode 2.4.1 creates an unknown ses_ session instead of failing.
	req = request(cfg, "hello")
	req.Resume, req.NativeSessionID = true, "ses_missing"
	if res, _ := p.Execute(context.Background(), req, nil); res.Failed() || res.NativeSessionID != "ses_missing" {
		t.Errorf("unknown session: %+v", res)
	}
	req = request(cfg, "x")
	req.Model = "sonnet"
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrModelUnavailable {
		t.Errorf("model: %s", res.ErrorCode)
	}
	req = request(cfg, "x")
	req.Effort = "xhigh"
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrModelUnavailable {
		t.Errorf("effort: %s", res.ErrorCode)
	}
}

func TestExecuteTimeoutAndCancel(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	req := request(cfg, "FAKE_SLEEP=20s")
	req.Timeout = 300 * time.Millisecond
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrExecutionTimeout {
		t.Fatalf("timeout: %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if res, _ := p.Execute(ctx, request(cfg, "FAKE_SLEEP=20s"), nil); res.ErrorCode != agent.ErrCancelled {
		t.Fatalf("cancel: %+v", res)
	}
}

func TestPromptAsArgument(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	p.cfg.PromptVia = "argument"
	res, _ := p.Execute(context.Background(), request(cfg, "via argv"), nil)
	if res.Failed() || !strings.Contains(res.Answer, "You said: via argv") {
		t.Fatalf("%+v", res)
	}
}

func TestCheckCLI(t *testing.T) {
	_, cfg := newProvider(t, testutil.Options{})
	oc := cfg.Providers.Opencode
	r, err := CheckCLI(context.Background(), oc.Executable, FlagsInUse(OptionsFromConfig(oc), true))
	if err != nil || len(r.MissingRequired)+len(r.MissingOptional) != 0 || r.Version == "" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestIsolationEnv(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	for _, name := range []string{"OPENCODE_DISABLE_CLAUDE_CODE", "OPENCODE_DISABLE_AUTOUPDATE", "XDG_CONFIG_HOME"} {
		res, _ := p.Execute(context.Background(), request(cfg, "check FAKE_ENV="+name), nil)
		if res.Failed() || !strings.Contains(res.Answer, name+"=set") {
			t.Errorf("%s not set: %+v", name, res)
		}
	}
	// Logins live in opencode's database, so the shared one is the default.
	if res, _ := p.Execute(context.Background(), request(cfg, "FAKE_ENV=OPENCODE_DB"), nil); !strings.Contains(res.Answer, "OPENCODE_DB=unset") {
		t.Fatalf("database set by default: %s", res.Answer)
	}
	p.database = filepath.Join(cfg.Workers.StateDir, "oc", "opencode.db")
	if res, _ := p.Execute(context.Background(), request(cfg, "FAKE_ENV=OPENCODE_DB"), nil); !strings.Contains(res.Answer, "OPENCODE_DB=set") {
		t.Fatalf("configured database not set: %s", res.Answer)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workers.StateDir, "oc")); err != nil {
		t.Fatalf("database dir: %v", err)
	}
}

func TestBrowserProfileDirAndSerialization(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	if want := filepath.Join(cfg.Workers.StateDir, "opencode-chrome-profile"); p.browserProfile != want {
		t.Fatalf("default profile dir %q, want %q", p.browserProfile, want)
	}
	p.browserProfile = filepath.Join(t.TempDir(), `chrome "profile"`)
	pol := filepath.Join(t.TempDir(), "visible.json")
	if err := os.WriteFile(pol, []byte(`{"mcp":{"b":{"type":"local","command":["mcp","--userDataDir={agent:browser_profile_dir}"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prof := cfg.PermissionProfiles["readonly"]
	prof.OpencodeConfig = pol
	cfg.PermissionProfiles["readonly"] = prof

	type run struct {
		start, end time.Time
		res        agent.ExecutionResult
		id         string
	}
	runs := make([]run, 2)
	done := make(chan int)
	for i := range runs {
		go func(i int) {
			req := request(cfg, "FAKE_SLEEP=400ms browse")
			runs[i].id = req.SessionID
			runs[i].start = time.Now()
			runs[i].res, _ = p.Execute(context.Background(), req, nil)
			runs[i].end = time.Now()
			done <- i
		}(i)
	}
	<-done
	<-done
	for _, r := range runs {
		if r.res.Failed() {
			t.Fatalf("job failed: %+v", r.res)
		}
	}
	first, second := runs[0], runs[1]
	if second.end.Before(first.end) {
		first, second = second, first
	}
	if second.end.Sub(first.start) < 800*time.Millisecond {
		t.Fatalf("browser jobs overlapped: %v", second.end.Sub(first.start))
	}
	b, err := os.ReadFile(stateFile(first.res.NativeSessionID, ".config"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		MCP map[string]struct{ Command []string } `json:"mcp"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("config not JSON after substitution: %v", err)
	}
	if got := c.MCP["b"].Command[1]; got != "--userDataDir="+p.browserProfile {
		t.Fatalf("userDataDir arg %q", got)
	}
	if st, err := os.Stat(p.browserProfile); err != nil || !st.IsDir() {
		t.Fatalf("profile dir not created: %v", err)
	}

	// A wait that outlives the job's timeout fails as a timeout.
	unlock, err := lockFile(context.Background(), p.browserProfile+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	req := request(cfg, "browse")
	req.Timeout = 300 * time.Millisecond
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrExecutionTimeout {
		t.Fatalf("locked profile: %+v", res)
	}

	if _, _, err := WithBrowserProfile(`{"x":"{agent:browser_profile_dir}"}`, ""); err == nil {
		t.Fatal("token without a directory accepted")
	}
}
