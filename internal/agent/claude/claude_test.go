package claude

import (
	"context"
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
	if fl := FlagsInUse(opt, true); len(fl) != 5 { // no BrowserPrompt set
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

func TestEffortFlag(t *testing.T) {
	req := agent.ExecutionRequest{NativeSessionID: "abc", Model: "sonnet", MaxTurns: 5, Effort: "xhigh"}
	opt := ArgOptions{PermissionMode: "dontAsk", SettingsPath: "/s.json"}
	args, _ := BuildArgs(req, opt)
	if got := strings.Join(args, " "); !strings.Contains(got, "--effort xhigh") {
		t.Fatalf("args: %s", got)
	}
	req.Effort = "--bad"
	if _, err := BuildArgs(req, opt); err == nil {
		t.Fatal("flag-like effort accepted")
	}
	p, cfg := newProvider(t, testutil.Options{})
	r := request(cfg, "hi")
	r.Effort = "max"
	if res, _ := p.Execute(context.Background(), r, nil); res.Failed() || !strings.Contains(res.Answer, "effort=max") {
		t.Fatalf("%+v", res)
	}
	r.Effort = "ultra"
	if res, _ := p.Execute(context.Background(), r, nil); res.ErrorCode != agent.ErrModelUnavailable {
		t.Fatalf("unknown effort: %+v", res)
	}
}

func TestBrowserPromptOnlyForBrowserJobs(t *testing.T) {
	req := agent.ExecutionRequest{NativeSessionID: "abc", Model: "sonnet", MaxTurns: 5}
	opt := ArgOptions{PermissionMode: "dontAsk", SettingsPath: "/s.json", UseNoChromeFlag: true, BrowserPrompt: "close tabs"}
	args, _ := BuildArgs(req, opt)
	if strings.Contains(strings.Join(args, " "), "--append-system-prompt") {
		t.Fatalf("non-browser job got the browser prompt: %v", args)
	}
	req.BrowserEnabled = true
	args, _ = BuildArgs(req, opt)
	if got := strings.Join(args, " "); !strings.Contains(got, "--append-system-prompt close tabs") {
		t.Fatalf("browser job args: %s", got)
	}
}

func TestTabTracker(t *testing.T) {
	var s Stream
	lines := []string{
		// tabs_context_mcp result lists tabs but using none of them does not count.
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"mcp__claude-in-chrome__tabs_context_mcp","input":{"createIfEmpty":true}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"{\"availableTabs\":[{\"tabId\":999}]}"}]}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"mcp__claude-in-chrome__navigate","input":{"url":"https://example.com","tabId":876178100}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
		// A created tab is ours even if never used.
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t3","name":"mcp__claude-in-chrome__tabs_create_mcp","input":{}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t3","content":[{"type":"text","text":"Created new tab. Tab ID: 555"}]}]}}`,
		// A failed close does not count; a non-Chrome tool is ignored.
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t4","name":"mcp__claude-in-chrome__tabs_close_mcp","input":{"tabId":555}},{"type":"tool_use","id":"t5","name":"Read","input":{"tabId":7}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t4","is_error":true,"content":"no"},{"type":"tool_result","tool_use_id":"t5","content":"x"}]}}`,
	}
	for _, l := range lines {
		s.Feed([]byte(l))
	}
	if got := s.Tabs.Remaining(); len(got) != 2 || got[0] != 555 || got[1] != 876178100 {
		t.Fatalf("remaining after errors: %v", got)
	}
	s.Feed([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t6","name":"mcp__claude-in-chrome__tabs_close_mcp","input":{"tabId":876178100}}]}}`))
	s.Feed([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t6","content":"closed"}]}}`))
	if got := s.Tabs.Remaining(); len(got) != 1 || got[0] != 555 {
		t.Fatalf("remaining after close: %v", got)
	}
	if p := cleanupPrompt([]int64{555, 7}); !strings.Contains(p, "tabId 555, 7.") {
		t.Fatalf("prompt: %s", p)
	}
}

func browserRequest(cfg *config.Config, prompt string) agent.ExecutionRequest {
	req := request(cfg, prompt)
	req.PermissionProfile, req.BrowserEnabled = "browser", true
	return req
}

func closedFile(req agent.ExecutionRequest) string {
	return filepath.Join(os.Getenv("HOME"), ".fake-claude", req.NativeSessionID+".closed")
}

func TestLeftoverTabsClosedByCleanupTurn(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{BrowserEnabled: true})
	req := browserRequest(cfg, "read the page FAKE_TAB=876178100")
	res, _ := p.Execute(context.Background(), req, nil)
	if res.Failed() || !strings.Contains(res.Answer, "sysprompt=on") {
		t.Fatalf("%+v", res)
	}
	// The job's answer is kept, not replaced by the cleanup turn's DONE.
	if !strings.Contains(res.Answer, "read the page") {
		t.Fatalf("answer replaced: %q", res.Answer)
	}
	b, err := os.ReadFile(closedFile(req))
	if err != nil || string(b) != "876178100" {
		t.Fatalf("closed=%q err=%v", b, err)
	}
	// Cumulative cost covers both turns (0.0012 each in the fake).
	if res.CostUSD == nil || *res.CostUSD < 0.0023 {
		t.Fatalf("cost %v", res.CostUSD)
	}
}

func TestNoCleanupWhenAgentClosedTabs(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{BrowserEnabled: true})
	req := browserRequest(cfg, "read FAKE_TAB=42 FAKE_TAB_CLOSE")
	if res, _ := p.Execute(context.Background(), req, nil); res.Failed() {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(closedFile(req)); !os.IsNotExist(err) {
		t.Fatalf("cleanup turn ran: %v", err)
	}
}

func TestNoCleanupWhenDisabled(t *testing.T) {
	p, cfg := newProvider(t, testutil.Options{BrowserEnabled: true})
	off := false
	p.cfg.BrowserCloseTabs = &off
	req := browserRequest(cfg, "read FAKE_TAB=42")
	if res, _ := p.Execute(context.Background(), req, nil); res.Failed() {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(closedFile(req)); !os.IsNotExist(err) {
		t.Fatalf("cleanup turn ran: %v", err)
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
