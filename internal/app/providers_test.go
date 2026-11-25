package app

import (
	"strings"
	"testing"

	"github.com/msabawellis/go-ai-agent/internal/testutil"
)

func TestEffortOnClaudeSession(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	r := e.create("hi", map[string]any{"effort": "high"})
	if r.code != 202 {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	sid, jid := str(r.body["session_id"]), str(r.body["job_id"])
	e.waitStatus(jid, "completed")
	res := e.do("GET", "/jobs/"+jid+"/result", nil, nil)
	if !strings.Contains(str(res.body["answer"]), "effort=high") {
		t.Fatalf("answer: %v", res.body["answer"])
	}
	if s := e.do("GET", "/sessions/"+sid, nil, nil); s.body["effort"] != "high" {
		t.Fatalf("session effort: %v", s.body)
	}
	// Follow-ups keep the session's effort.
	f := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "again"}, nil)
	e.waitStatus(str(f.body["job_id"]), "completed")
	if res := e.do("GET", "/jobs/"+str(f.body["job_id"])+"/result", nil, nil); !strings.Contains(str(res.body["answer"]), "effort=high") {
		t.Fatalf("follow-up answer: %v", res.body["answer"])
	}
	// No effort: nothing passed.
	r = e.create("plain", nil)
	e.waitStatus(str(r.body["job_id"]), "completed")
	if res := e.do("GET", "/jobs/"+str(r.body["job_id"])+"/result", nil, nil); strings.Contains(str(res.body["answer"]), "effort=") {
		t.Fatalf("unexpected effort: %v", res.body["answer"])
	}
	if s := e.do("GET", "/sessions/"+str(r.body["session_id"]), nil, nil); s.body["effort"] != nil {
		t.Fatalf("effort should be null: %v", s.body["effort"])
	}
	if r := e.create("hi", map[string]any{"effort": "turbo"}); r.code != 400 || errCode(r) != "UNKNOWN_EFFORT" {
		t.Fatalf("bad effort: %d %v", r.code, r.body)
	}
}

func TestDefaultEffortFromConfig(t *testing.T) {
	cfg := testutil.Config(t, testutil.Options{})
	cfg.Providers.Claude.DefaultEffort = "low"
	e := startEnv(t, cfg)
	r := e.create("hi", nil)
	e.waitStatus(str(r.body["job_id"]), "completed")
	if res := e.do("GET", "/jobs/"+str(r.body["job_id"])+"/result", nil, nil); !strings.Contains(str(res.body["answer"]), "effort=low") {
		t.Fatalf("answer: %v", res.body["answer"])
	}
}

func (e *env) createOpencode(prompt string, extra map[string]any) resp {
	body := map[string]any{"provider": "opencode", "project": "general", "permission_profile": "readonly", "prompt": prompt}
	for k, v := range extra {
		body[k] = v
	}
	return e.do("POST", "/sessions", body, nil)
}

func TestOpencodeSessionAndResume(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{Opencode: true}))
	r := e.createOpencode("remember GREEN-19", map[string]any{"effort": "high"})
	if r.code != 202 || r.body["provider"] != "opencode" || r.body["model"] != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	sid, jid := str(r.body["session_id"]), str(r.body["job_id"])
	e.waitStatus(jid, "completed", "failed")
	res := e.do("GET", "/jobs/"+jid+"/result", nil, nil)
	ans := str(res.body["answer"])
	if res.body["status"] != "completed" || !strings.Contains(ans, "GREEN-19") || !strings.Contains(ans, "variant=high") {
		t.Fatalf("result: %v", res.body)
	}
	usage := res.body["usage"].(map[string]any)
	if usage["output_tokens"].(float64) != 40 || usage["cost_usd"].(float64) < 0.00099 || usage["cost_usd"].(float64) > 0.00101 {
		t.Fatalf("usage: %v", usage)
	}
	if s := e.do("GET", "/sessions/"+sid, nil, nil); s.body["native_session"] != "confirmed" {
		t.Fatalf("session: %v", s.body)
	}
	f := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "what was it?"}, nil)
	e.waitStatus(str(f.body["job_id"]), "completed")
	res = e.do("GET", "/jobs/"+str(f.body["job_id"])+"/result", nil, nil)
	if !strings.Contains(str(res.body["answer"]), "Earlier in this session: remember GREEN-19") {
		t.Fatalf("resume: %v", res.body["answer"])
	}
	// Per-run cost (not cumulative) stays per job.
	if c := res.body["usage"].(map[string]any)["cost_usd"].(float64); c > 0.00101 {
		t.Fatalf("cost %v", c)
	}
	// A second opencode session gets its own native ID (no NULL clash).
	r2 := e.createOpencode("second", nil)
	e.waitStatus(str(r2.body["job_id"]), "completed")
}

func TestOpencodeValidation(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{Opencode: true}))
	if r := e.createOpencode("x", map[string]any{"model": "sonnet"}); r.code != 400 || errCode(r) != "UNKNOWN_MODEL" {
		t.Fatalf("model: %d %v", r.code, r.body)
	}
	if r := e.createOpencode("x", map[string]any{"effort": "xhigh"}); r.code != 400 || errCode(r) != "UNKNOWN_EFFORT" {
		t.Fatalf("effort: %d %v", r.code, r.body)
	}
	if r := e.createOpencode("x", map[string]any{"permission_profile": "browser"}); r.code != 400 || errCode(r) != "BROWSER_DISABLED" {
		t.Fatalf("browser: %d %v", r.code, r.body)
	}
	if r := e.create("x", map[string]any{"provider": "codex"}); r.code != 400 || errCode(r) != "UNKNOWN_PROVIDER" {
		t.Fatalf("provider: %d %v", r.code, r.body)
	}
	p := e.do("GET", "/providers", nil, nil)
	list := p.body["providers"].([]any)
	if len(list) != 2 {
		t.Fatalf("providers: %v", p.body)
	}
	oc := list[1].(map[string]any)
	if oc["name"] != "opencode" || len(oc["effort_levels"].([]any)) != 4 || oc["capabilities"].(map[string]any)["effort"] != true {
		t.Fatalf("opencode info: %v", oc)
	}
	profs := e.do("GET", "/permission-profiles", nil, nil).body["permission_profiles"].([]any)
	for _, raw := range profs {
		pr := raw.(map[string]any)
		n := len(pr["providers"].([]any))
		if pr["name"] == "readonly" && n != 2 || pr["name"] == "browser" && n != 0 {
			t.Fatalf("profile providers: %v", pr)
		}
	}
	ready := e.do("GET", "/ready", nil, nil)
	if ready.code != 200 || ready.body["checks"].(map[string]any)["provider.opencode"] != "ok" {
		t.Fatalf("ready: %d %v", ready.code, ready.body)
	}
}

func TestOpencodeProfileWithoutPolicyRejected(t *testing.T) {
	cfg := testutil.Config(t, testutil.Options{Opencode: true})
	prof := cfg.PermissionProfiles["development"]
	prof.OpencodeConfig = ""
	cfg.PermissionProfiles["development"] = prof
	if got := cfg.ProfilesMissingPolicy()["opencode"]; len(got) != 1 || got[0] != "development" {
		t.Fatalf("missing policy: %v", got)
	}
	e := startEnv(t, cfg)
	r := e.createOpencode("x", map[string]any{"permission_profile": "development"})
	if r.code != 400 || errCode(r) != "PROFILE_NOT_SUPPORTED" {
		t.Fatalf("%d %v", r.code, r.body)
	}
	if msg := str(r.body["error"].(map[string]any)["message"]); !strings.Contains(msg, "permission_profiles.development.opencode_config") {
		t.Fatalf("message does not name the missing key: %s", msg)
	}
}

func TestOpencodeFailureBlocksWithoutSession(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{Opencode: true}))
	r := e.createOpencode("FAKE_NO_SESSION", nil)
	j := e.waitStatus(str(r.body["job_id"]), "failed", "completed")
	res := e.do("GET", "/jobs/"+str(r.body["job_id"])+"/result", nil, nil)
	if j["status"] != "failed" || res.body["error"].(map[string]any)["code"] != "INVALID_PROVIDER_OUTPUT" {
		t.Fatalf("%v %v", j, res.body)
	}
	if s := e.do("GET", "/sessions/"+str(r.body["session_id"]), nil, nil); s.body["blocked"] != true {
		t.Fatalf("session should be blocked: %v", s.body)
	}
}
