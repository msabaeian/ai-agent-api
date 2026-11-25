package claude

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/agent"
	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/testutil"
)

func TestBuildArgsNewAndResume(t *testing.T) {
	req := agent.ExecutionRequest{NativeSessionID: "11111111-1111-1111-1111-111111111111", Model: "sonnet", MaxTurns: 100}
	opt := ArgOptions{PermissionMode: "dontAsk", SettingsPath: "/etc/p/readonly.json", UseNoChromeFlag: true}
	args, err := BuildArgs(req, opt)
	if err != nil {
		t.Fatal(err)
	}
	want := "-p --session-id 11111111-1111-1111-1111-111111111111 --model sonnet --output-format stream-json --verbose --max-turns 100 --permission-mode dontAsk --settings /etc/p/readonly.json --no-chrome"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("args:\n got %s\nwant %s", got, want)
	}
	req.Resume = true
	req.BrowserEnabled = true
	args, _ = BuildArgs(req, opt)
	got := strings.Join(args, " ")
	if !strings.Contains(got, "--resume 1111") || strings.Contains(got, "--session-id") || !strings.HasSuffix(got, "--chrome") {
		t.Fatalf("resume args: %s", got)
	}
	if strings.Contains(got, "--continue") || strings.Contains(got, "dangerously") {
		t.Fatal("forbidden flag")
	}
}

func TestBuildArgsIsolationFlags(t *testing.T) {
	req := agent.ExecutionRequest{NativeSessionID: "abc", Model: "sonnet", MaxTurns: 5}
	opt := ArgOptions{PermissionMode: "dontAsk", SettingsPath: "/s.json", SettingSources: "project,local", StrictMCPConfig: true, Bare: true, Tools: []string{"Read", "Grep"}}
	args, err := BuildArgs(req, opt)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(args, " ")
	for _, want := range []string{"--setting-sources project,local", "--strict-mcp-config", "--bare", "--tools Read,Grep"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	opt.Tools = []string{"Read,Bash"}
	if _, err := BuildArgs(req, opt); err == nil {
		t.Fatal("comma in tool name accepted")
	}
	if fl := FlagsInUse(opt, true); len(fl) != 5 {
		t.Fatalf("flags in use: %v", fl)
	}
}

func TestParserInitAfterHookEvents(t *testing.T) {
	var s Stream
	s.Feed([]byte(`{"type":"system","subtype":"hook_started"}`))
	s.Feed([]byte(`{"type":"system","subtype":"hook_response"}`))
	if id := s.Feed([]byte(`{"type":"system","subtype":"init","session_id":"later"}`)); id != "later" {
		t.Fatalf("init after hooks: %q", id)
	}
}

func TestBuildArgsRejectsFlagInjection(t *testing.T) {
	opt := ArgOptions{PermissionMode: "dontAsk", SettingsPath: "/x.json"}
	for _, req := range []agent.ExecutionRequest{
		{NativeSessionID: "--dangerously-skip-permissions", Model: "sonnet", MaxTurns: 1},
		{NativeSessionID: "abc", Model: "-x", MaxTurns: 1},
		{NativeSessionID: "", Model: "sonnet", MaxTurns: 1},
		{NativeSessionID: "abc", Model: "sonnet", MaxTurns: 0},
	} {
		if _, err := BuildArgs(req, opt); err == nil {
			t.Fatalf("expected rejection for %+v", req)
		}
	}
}

func TestParserToleratesUnknownAndMalformed(t *testing.T) {
	var s Stream
	lines := []string{
		`{"type":"system","subtype":"init","session_id":"abc"}`,
		`not json`,
		`{"type":"brand_new_event","x":1}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done","total_cost_usd":0.5,"usage":{"input_tokens":3,"output_tokens":4},"duration_ms":9}`,
	}
	var got string
	for _, l := range lines {
		if id := s.Feed([]byte(l)); id != "" {
			got = id
		}
	}
	if got != "abc" || s.Malformed != 1 || s.Final == nil || *s.Final.Result != "done" || *s.Final.Usage.OutputTokens != 4 {
		t.Fatalf("stream = %+v", s)
	}
	if s.LastAssistantText() != "hi" {
		t.Fatal("assistant text")
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]string{
		"No conversation found with session ID: x": agent.ErrSessionNotFound,
		"Invalid API key · Please run /login":      agent.ErrAuthenticationRequired,
		"API Error: 429 Too Many requests":         agent.ErrRateLimited,
		"model: claude-x not found":                agent.ErrModelUnavailable,
		"Chrome extension not connected":           agent.ErrBrowserUnavailable,
		"something odd":                            agent.ErrProcessFailed,
	}
	for text, want := range cases {
		if got := classify("", text); got != want {
			t.Errorf("classify(%q) = %s, want %s", text, got, want)
		}
	}
	if classify("error_max_turns") != agent.ErrMaxTurns {
		t.Fatal("max turns")
	}
}

func newProvider(t *testing.T, o testutil.Options) (*Provider, *config.Config) {
	cfg := testutil.Config(t, o)
	return New(cfg, nil), cfg
}

func request(cfg *config.Config, prompt string) agent.ExecutionRequest {
	return agent.ExecutionRequest{
		JobID: uuid.NewString(), SessionID: uuid.NewString(), NativeSessionID: uuid.NewString(),
		Model: "sonnet", Prompt: prompt, Project: "general", WorkingDirectory: cfg.Projects["general"],
		PermissionProfile: "readonly", MaxTurns: 10, Timeout: 30 * time.Second,
	}
}

func TestExecuteWithFakeCLI(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	req := request(cfg, "Say hello and remember BLUE-472")
	var observed string
	res, err := p.Execute(context.Background(), req, agent.ObserverFunc(func(id string) error { observed = id; return nil }))
	if err != nil || res.Failed() {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	if observed != req.NativeSessionID || !strings.Contains(res.Answer, "BLUE-472") || *res.OutputTokens != 20 || *res.CostUSD == 0 {
		t.Fatalf("res=%+v observed=%s", res, observed)
	}
	// Resume recalls history.
	req2 := req
	req2.Resume = true
	req2.Prompt = "What was the code?"
	res, _ = p.Execute(context.Background(), req2, nil)
	if res.Failed() || !strings.Contains(res.Answer, "BLUE-472") {
		t.Fatalf("resume: %+v", res)
	}
}

func TestExecuteFailures(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{MaxLineBytes: 4096, MaxOutputBytes: 64 << 10})
	cases := []struct {
		prompt string
		resume bool
		code   string
	}{
		{"FAKE_NO_RESULT", false, agent.ErrInvalidProviderOutput},
		{"FAKE_EXIT=3", false, agent.ErrProcessFailed},
		{"FAKE_ERROR=Invalid_API_key_please_run_/login", false, agent.ErrAuthenticationRequired},
		{"FAKE_MAX_TURNS", false, agent.ErrMaxTurns},
		{"FAKE_BIGLINE=10000", false, agent.ErrOutputLimitExceeded},
		{"FAKE_SPAM=200", false, agent.ErrOutputLimitExceeded},
		{"hello", true, agent.ErrSessionNotFound},
	}
	for _, c := range cases {
		req := request(cfg, c.prompt)
		req.Resume = c.resume
		res, err := p.Execute(context.Background(), req, nil)
		if err != nil || res.ErrorCode != c.code {
			t.Errorf("%s: code=%s msg=%q err=%v", c.prompt, res.ErrorCode, res.ErrorMessage, err)
		}
	}
	// Malformed lines are tolerated when a valid result follows.
	res, _ := p.Execute(context.Background(), request(cfg, "FAKE_MALFORMED"), nil)
	if res.Failed() {
		t.Fatalf("malformed: %+v", res)
	}
}

func TestExecuteTimeoutAndCancel(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	req := request(cfg, "FAKE_SLEEP=20s")
	req.Timeout = 300 * time.Millisecond
	start := time.Now()
	res, _ := p.Execute(context.Background(), req, nil)
	if res.ErrorCode != agent.ErrExecutionTimeout || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %+v after %s", res, time.Since(start))
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	res, _ = p.Execute(ctx, request(cfg, "FAKE_SLEEP=20s FAKE_IGNORE_TERM"), nil)
	if res.ErrorCode != agent.ErrCancelled {
		t.Fatalf("cancel: %+v", res)
	}
}

func TestEnvAllowlistExcludesToken(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	t.Setenv("AGENT_API_TOKEN", "secret-secret-secret-secret-secret")
	t.Setenv("RANDOM_SECRET", "x")
	res, _ := p.Execute(context.Background(), request(cfg, "FAKE_ENV=AGENT_API_TOKEN"), nil)
	if !strings.Contains(res.Answer, "AGENT_API_TOKEN=unset") {
		t.Fatalf("token leaked: %s", res.Answer)
	}
	res, _ = p.Execute(context.Background(), request(cfg, "FAKE_ENV=CLAUDE_CODE_DISABLE_AUTO_MEMORY"), nil)
	if !strings.Contains(res.Answer, "CLAUDE_CODE_DISABLE_AUTO_MEMORY=set") {
		t.Fatalf("auto memory not disabled: %s", res.Answer)
	}
	res, _ = p.Execute(context.Background(), request(cfg, "FAKE_ENV=RANDOM_SECRET"), nil)
	if !strings.Contains(res.Answer, "RANDOM_SECRET=unset") {
		t.Fatalf("env leaked: %s", res.Answer)
	}
}

func TestValidateFailsClosed(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	req := request(cfg, "hi")
	req.PermissionProfile = "gone"
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrProfileRevoked {
		t.Fatalf("revoked: %+v", res)
	}
	req = request(cfg, "hi")
	req.WorkingDirectory = "/"
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrPermissionDenied {
		t.Fatalf("workdir: %+v", res)
	}
	req = request(cfg, "hi")
	req.PermissionProfile, req.BrowserEnabled = "browser", true
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrBrowserUnavailable {
		t.Fatalf("browser disabled: %+v", res)
	}
	req.Model = "gpt"
	if res, _ := p.Execute(context.Background(), req, nil); res.ErrorCode != agent.ErrModelUnavailable {
		t.Fatalf("model: %+v", res)
	}
}

func TestProfileToolsAndSettingSourcesPassed(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	prof := cfg.PermissionProfiles["readonly"]
	prof.Tools = []string{"Read", "Glob", "Grep"}
	cfg.PermissionProfiles["readonly"] = prof
	res, _ := p.Execute(context.Background(), request(cfg, "hi"), nil)
	if res.Failed() || !strings.Contains(res.Answer, "tools=Read,Glob,Grep") || !strings.Contains(res.Answer, "sources=project,local") {
		t.Fatalf("%+v", res)
	}
}

func TestBrowserProfilePassesChrome(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{BrowserEnabled: true})
	req := request(cfg, "open the page")
	req.PermissionProfile, req.BrowserEnabled = "browser", true
	res, _ := p.Execute(context.Background(), req, nil)
	if res.Failed() || !strings.Contains(res.Answer, "chrome=on") {
		t.Fatalf("%+v", res)
	}
}

func TestHealthAndCheckCLI(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{})
	if err := p.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	opt := OptionsFromConfig(cfg.Providers.Claude, "x", []string{"Read"})
	opt.Bare = true
	r, err := CheckCLI(context.Background(), cfg.Providers.Claude.Executable, FlagsInUse(opt, true))
	if err != nil || len(r.MissingRequired) != 0 || len(r.MissingOptional) != 0 || len(r.Hidden) != 1 {
		t.Fatalf("check: %+v %v", r, err)
	}
}
