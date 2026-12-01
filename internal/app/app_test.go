package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/storage"
	"github.com/msabawellis/go-ai-agent/internal/testutil"
	"github.com/msabawellis/go-ai-agent/internal/worker"
)

const token = "test-token-0123456789abcdef0123456789abcdef"

type env struct {
	t   *testing.T
	cfg *config.Config
	api *API
	srv *httptest.Server
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func startEnv(t *testing.T, cfg *config.Config) *env {
	t.Helper()
	a, err := BuildAPI(cfg, token, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler)
	e := &env{t: t, cfg: cfg, api: a, srv: srv}
	t.Cleanup(e.stop)
	return e
}

func (e *env) stop() {
	if e.srv == nil {
		return
	}
	e.srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = e.api.Close(ctx)
	e.srv = nil
}

type resp struct {
	code   int
	body   map[string]any
	header http.Header
}

func (e *env) do(method, path string, body any, hdr map[string]string) resp {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		buf, _ := json.Marshal(b)
		rd = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	out := resp{code: res.StatusCode, header: res.Header}
	_ = json.NewDecoder(res.Body).Decode(&out.body)
	return out
}

func (e *env) create(prompt string, extra map[string]any) resp {
	body := map[string]any{"provider": "claude", "model": "sonnet", "project": "general", "permission_profile": "readonly", "prompt": prompt}
	for k, v := range extra {
		body[k] = v
	}
	return e.do("POST", "/sessions", body, nil)
}

func (e *env) waitStatus(jobID string, want ...string) map[string]any {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last map[string]any
	for time.Now().Before(deadline) {
		r := e.do("GET", "/jobs/"+jobID, nil, nil)
		last = r.body
		for _, w := range want {
			if r.body["status"] == w {
				return r.body
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	e.t.Fatalf("job %s never reached %v; last %v", jobID, want, last)
	return nil
}

func str(v any) string { s, _ := v.(string); return s }

func errCode(r resp) string {
	if m, ok := r.body["error"].(map[string]any); ok {
		return str(m["code"])
	}
	return ""
}

func TestEndToEndSessionAndResume(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	r := e.create("Say hello and remember the code BLUE-472.", nil)
	if r.code != 202 || r.body["status"] != "queued" || r.body["model"] != "sonnet" || r.body["provider"] != "claude" {
		t.Fatalf("create: %d %v", r.code, r.body)
	}
	sid, jid := str(r.body["session_id"]), str(r.body["job_id"])
	j := e.waitStatus(jid, "completed", "failed")
	if j["status"] != "completed" || j["started_at"] == nil || j["finished_at"] == nil {
		t.Fatalf("job: %v", j)
	}
	res := e.do("GET", "/jobs/"+jid+"/result", nil, nil)
	if res.code != 200 || !strings.Contains(str(res.body["answer"]), "BLUE-472") || res.body["error"] != nil {
		t.Fatalf("result: %v", res.body)
	}
	usage := res.body["usage"].(map[string]any)
	if usage["output_tokens"].(float64) != 20 || usage["cost_usd"] == nil {
		t.Fatalf("usage: %v", usage)
	}
	s := e.do("GET", "/sessions/"+sid, nil, nil)
	if s.body["native_session"] != "confirmed" || s.body["blocked"] != false {
		t.Fatalf("session: %v", s.body)
	}
	if strings.Contains(s.body["project"].(string), "/") {
		t.Fatal("filesystem path leaked")
	}

	f := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "What was the code?"}, nil)
	if f.code != 202 || f.body["session_id"] != sid {
		t.Fatalf("follow-up: %d %v", f.code, f.body)
	}
	e.waitStatus(str(f.body["job_id"]), "completed")
	res = e.do("GET", "/jobs/"+str(f.body["job_id"])+"/result", nil, nil)
	if !strings.Contains(str(res.body["answer"]), "BLUE-472") || !strings.Contains(str(res.body["answer"]), "Earlier in this session") {
		t.Fatalf("resume answer: %v", res.body["answer"])
	}
	// The fake CLI reports a running session total (0.0024 after two turns);
	// the job's cost must be its own share.
	if c := res.body["usage"].(map[string]any)["cost_usd"].(float64); c < 0.00119 || c > 0.00121 {
		t.Fatalf("per-job cost on resume = %v", c)
	}
}

func TestValidationAndErrors(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{MaxQueued: 50}))
	cases := []struct {
		name string
		body any
		hdr  map[string]string
		code int
		ec   string
	}{
		{"content type", `{"prompt":"x"}`, map[string]string{"Content-Type": "text/plain"}, 415, "UNSUPPORTED_MEDIA_TYPE"},
		{"unknown field", map[string]any{"prompt": "x", "executable": "/bin/sh"}, nil, 400, "INVALID_REQUEST"},
		{"blank prompt", map[string]any{"prompt": "   "}, nil, 400, "INVALID_PROMPT"},
		{"bad model", map[string]any{"prompt": "x", "model": "gpt-9"}, nil, 400, "UNKNOWN_MODEL"},
		{"bad profile", map[string]any{"prompt": "x", "permission_profile": "root"}, nil, 400, "UNKNOWN_PERMISSION_PROFILE"},
		{"bad project", map[string]any{"prompt": "x", "project": "../etc"}, nil, 400, "UNKNOWN_PROJECT"},
		{"bad provider", map[string]any{"prompt": "x", "provider": "codex"}, nil, 400, "UNKNOWN_PROVIDER"},
		{"browser disabled", map[string]any{"prompt": "x", "permission_profile": "browser"}, nil, 400, "BROWSER_DISABLED"},
		{"timeout too big", map[string]any{"prompt": "x", "timeout_seconds": 999999}, nil, 400, "INVALID_TIMEOUT"},
		{"two objects", `{"prompt":"x"}{"prompt":"y"}`, nil, 400, "INVALID_REQUEST"},
		{"oversized", map[string]any{"prompt": strings.Repeat("a", 2<<20)}, nil, 413, "PAYLOAD_TOO_LARGE"},
	}
	for _, c := range cases {
		r := e.do("POST", "/sessions", c.body, c.hdr)
		if r.code != c.code || errCode(r) != c.ec {
			t.Errorf("%s: %d %v", c.name, r.code, r.body)
		}
	}
	// Defaults apply when fields are omitted (least-privilege profile).
	r := e.do("POST", "/sessions", map[string]any{"prompt": "defaults"}, nil)
	if r.code != 202 {
		t.Fatalf("defaults: %d %v", r.code, r.body)
	}
	s := e.do("GET", "/sessions/"+str(r.body["session_id"]), nil, nil)
	if s.body["permission_profile"] != "readonly" || s.body["project"] != "general" {
		t.Fatalf("defaults: %v", s.body)
	}
	for _, p := range []string{"/jobs/" + uuid.NewString(), "/jobs/not-a-uuid", "/sessions/" + uuid.NewString(), "/nope"} {
		if r := e.do("GET", p, nil, nil); r.code != 404 {
			t.Errorf("%s: %d", p, r.code)
		}
	}
	slow := e.create("FAKE_SLEEP=3s", nil)
	if r := e.do("GET", "/jobs/"+str(slow.body["job_id"])+"/result", nil, nil); r.code != 409 || errCode(r) != "JOB_NOT_FINISHED" {
		t.Fatalf("pending result: %d %v", r.code, r.body)
	}
	if r := e.do("POST", "/sessions/"+uuid.NewString()+"/messages", map[string]any{"prompt": "x"}, nil); r.code != 404 {
		t.Fatalf("message to unknown session: %d", r.code)
	}
}

func TestDiscoveryAndHealth(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	if r := e.do("GET", "/health", nil, map[string]string{"Authorization": ""}); r.code != 200 || r.body["status"] != "ok" {
		t.Fatalf("health without token %d %v", r.code, r.body)
	}
	if r := e.do("GET", "/health", nil, map[string]string{"Authorization": "Bearer wrong"}); r.code != 200 {
		t.Fatalf("health with wrong token %d", r.code)
	}
	if r := e.do("GET", "/ready", nil, map[string]string{"Authorization": ""}); r.code != 401 {
		t.Fatalf("ready without token %d", r.code)
	}
	if r := e.do("GET", "/health", nil, nil); r.code != 200 || r.body["status"] != "ok" {
		t.Fatalf("health %d %v", r.code, r.body)
	}
	if r := e.do("GET", "/ready", nil, nil); r.code != 200 || r.body["status"] != "ready" {
		t.Fatalf("ready %d %v", r.code, r.body)
	}
	r := e.do("GET", "/providers", nil, nil)
	ps := r.body["providers"].([]any)
	if len(ps) != 1 || ps[0].(map[string]any)["name"] != "claude" {
		t.Fatalf("providers %v", r.body)
	}
	r = e.do("GET", "/permission-profiles", nil, nil)
	if len(r.body["permission_profiles"].([]any)) != 3 {
		t.Fatalf("profiles %v", r.body)
	}
}

func TestIdempotentRetries(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	body := map[string]any{"prompt": "once only", "model": "haiku"}
	h := map[string]string{"Idempotency-Key": "retry-1"}
	a := e.do("POST", "/sessions", body, h)
	b := e.do("POST", "/sessions", body, h)
	if a.code != 202 || b.code != 202 || a.body["job_id"] != b.body["job_id"] || b.header.Get("Idempotent-Replayed") != "true" || b.body["model"] != "haiku" {
		t.Fatalf("replay: %v %v", a.body, b.body)
	}
	body["prompt"] = "changed"
	if c := e.do("POST", "/sessions", body, h); c.code != 409 || errCode(c) != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("conflict: %d %v", c.code, c.body)
	}
	sid := str(a.body["session_id"])
	m1 := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "next"}, map[string]string{"Idempotency-Key": "m"})
	m2 := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "next"}, map[string]string{"Idempotency-Key": "m"})
	if m1.body["job_id"] != m2.body["job_id"] {
		t.Fatal("message replay")
	}
}

func TestCancelRunningAndQueued(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	r := e.create("FAKE_SLEEP=30s FAKE_IGNORE_TERM", nil)
	jid, sid := str(r.body["job_id"]), str(r.body["session_id"])
	e.waitStatus(jid, "running")
	q := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "queued behind"}, nil)
	qc := e.do("POST", "/jobs/"+str(q.body["job_id"])+"/cancel", nil, nil)
	if qc.code != 200 || qc.body["status"] != "cancelled" {
		t.Fatalf("queued cancel: %d %v", qc.code, qc.body)
	}
	c := e.do("POST", "/jobs/"+jid+"/cancel", nil, nil)
	if c.code != 202 || c.body["status"] != "cancelling" {
		t.Fatalf("cancel: %d %v", c.code, c.body)
	}
	e.waitStatus(jid, "cancelled")
	res := e.do("GET", "/jobs/"+jid+"/result", nil, nil)
	if errCode(res) != "CANCELLED" {
		t.Fatalf("result %v", res.body)
	}
	if again := e.do("POST", "/jobs/"+jid+"/cancel", nil, nil); again.code != 200 {
		t.Fatalf("idempotent cancel %d", again.code)
	}
	// The session remains usable after a cancel.
	n := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "after cancel"}, nil)
	e.waitStatus(str(n.body["job_id"]), "completed")
}

func TestTimeoutAndOutputLimit(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{MaxLineBytes: 4096}))
	r := e.create("FAKE_SLEEP=30s", map[string]any{"timeout_seconds": 1})
	e.waitStatus(str(r.body["job_id"]), "timed_out")
	res := e.do("GET", "/jobs/"+str(r.body["job_id"])+"/result", nil, nil)
	if errCode(res) != "EXECUTION_TIMEOUT" {
		t.Fatalf("timeout result %v", res.body)
	}
	r = e.create("FAKE_BIGLINE=100000", nil)
	e.waitStatus(str(r.body["job_id"]), "failed")
	res = e.do("GET", "/jobs/"+str(r.body["job_id"])+"/result", nil, nil)
	if errCode(res) != "OUTPUT_LIMIT_EXCEEDED" {
		t.Fatalf("limit result %v", res.body)
	}
}

func TestJobSurvivesClientDisconnect(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/sessions", strings.NewReader(`{"prompt":"FAKE_SLEEP=300ms survive"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.NewDecoder(res.Body).Decode(&body)
	res.Body.Close()
	cancel() // client goes away
	e.waitStatus(str(body["job_id"]), "completed")
}

func TestQueueLimit(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{Concurrency: 1, MaxQueued: 1}))
	a := e.create("FAKE_SLEEP=5s", nil)
	e.waitStatus(str(a.body["job_id"]), "running")
	if b := e.create("second", nil); b.code != 202 {
		t.Fatalf("second %d", b.code)
	}
	if c := e.create("third", nil); c.code != 429 || errCode(c) != "QUEUE_FULL" {
		t.Fatalf("third %d %v", c.code, c.body)
	}
}

func TestUnconfirmedNativeSessionBlocks(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	r := e.create("FAKE_NO_INIT FAKE_NO_RESULT", nil)
	e.waitStatus(str(r.body["job_id"]), "failed")
	sid := str(r.body["session_id"])
	s := e.do("GET", "/sessions/"+sid, nil, nil)
	if s.body["blocked"] != true || s.body["native_session"] != "reserved" {
		t.Fatalf("session %v", s.body)
	}
	if m := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "x"}, nil); m.code != 409 || errCode(m) != "SESSION_BLOCKED" {
		t.Fatalf("message %d %v", m.code, m.body)
	}
}

func TestBrowserJobsSerialized(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{BrowserEnabled: true, Projects: []string{"a", "b"}}))
	a := e.create("FAKE_SLEEP=700ms", map[string]any{"permission_profile": "browser", "project": "a"})
	b := e.create("FAKE_SLEEP=10ms", map[string]any{"permission_profile": "browser", "project": "b"})
	ja := e.waitStatus(str(a.body["job_id"]), "completed")
	jb := e.waitStatus(str(b.body["job_id"]), "completed")
	fa, _ := time.Parse(time.RFC3339Nano, str(ja["finished_at"]))
	sb, _ := time.Parse(time.RFC3339Nano, str(jb["started_at"]))
	if sb.Before(fa) {
		t.Fatalf("browser jobs overlapped: b started %s before a finished %s", sb, fa)
	}
}

func TestSameWorkspaceSerialized(t *testing.T) {
	e := startEnv(t, testutil.Config(t, testutil.Options{}))
	a := e.create("FAKE_SLEEP=500ms", nil)
	b := e.create("quick", nil) // different session, same workspace
	ja := e.waitStatus(str(a.body["job_id"]), "completed")
	jb := e.waitStatus(str(b.body["job_id"]), "completed")
	fa, _ := time.Parse(time.RFC3339Nano, str(ja["finished_at"]))
	sb, _ := time.Parse(time.RFC3339Nano, str(jb["started_at"]))
	if sb.Before(fa) {
		t.Fatal("workspace lock violated")
	}
}

func TestRestartRecovery(t *testing.T) {
	cfg := testutil.Config(t, testutil.Options{})
	// Simulate a crash: a job left "running" in the database.
	st, err := storage.Open(cfg.Database.Path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sess := storage.Session{ID: uuid.NewString(), Provider: "claude", NativeSessionID: uuid.NewString(), Model: "sonnet", Project: "general",
		WorkingDirectory: cfg.Projects["general"], PermissionProfile: "readonly", PolicyVersion: "x"}
	running := storage.Job{ID: uuid.NewString(), Prompt: "side effects", TimeoutSeconds: 60}
	_, _ = st.CreateSessionWithJob(context.Background(), sess, running, nil, 10)
	queued, _ := st.AddJob(context.Background(), sess.ID, storage.Job{ID: uuid.NewString(), Prompt: "next", TimeoutSeconds: 60}, nil, 10)
	if j, _, _ := st.ClaimNext(context.Background(), 1); j == nil {
		t.Fatal("claim")
	}
	_ = st.Close()

	e := startEnv(t, cfg)
	if r := e.do("GET", "/jobs/"+running.ID, nil, nil); r.body["status"] != "interrupted" {
		t.Fatalf("running job after restart: %v", r.body)
	}
	time.Sleep(300 * time.Millisecond)
	if r := e.do("GET", "/jobs/"+queued.JobID, nil, nil); r.body["status"] != "queued" {
		t.Fatalf("dependent job must wait: %v", r.body)
	}
	if r := e.do("GET", "/sessions/"+sess.ID, nil, nil); r.body["blocked"] != true {
		t.Fatalf("session %v", r.body)
	}
	// Operator resolution releases the queued job.
	if err := e.api.Store.ResolveSession(context.Background(), sess.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	e.api.Scheduler.Notify()
	e.waitStatus(queued.JobID, "completed", "failed")
}

func TestGracefulShutdownInterrupts(t *testing.T) {
	cfg := testutil.Config(t, testutil.Options{})
	e := startEnv(t, cfg)
	r := e.create("FAKE_SLEEP=30s", nil)
	jid := str(r.body["job_id"])
	e.waitStatus(jid, "running")
	e.stop()
	st, _ := storage.Open(cfg.Database.Path, time.Second)
	defer st.Close()
	j, _ := st.GetJob(context.Background(), jid)
	if j.Status != storage.StatusInterrupted {
		t.Fatalf("status %s", j.Status)
	}
}

func TestPersistentBansAndSpoofing(t *testing.T) {
	cfg := testutil.Config(t, testutil.Options{})
	e := startEnv(t, cfg)
	// httptest connects from 127.0.0.1, a trusted proxy, so X-Forwarded-For is used.
	bad := map[string]string{"Authorization": "Bearer wrong-token", "X-Forwarded-For": "203.0.113.50"}
	if r := e.do("GET", "/ready", nil, bad); r.code != 401 {
		t.Fatalf("wrong token %d", r.code)
	}
	banned := map[string]string{"X-Forwarded-For": "203.0.113.50"}
	if r := e.do("GET", "/ready", nil, banned); r.code != 403 {
		t.Fatalf("banned ip with valid token %d", r.code)
	}
	// A spoofed left-most value cannot escape the ban: the proxy appends the real address.
	spoof := map[string]string{"X-Forwarded-For": "10.9.9.9, 203.0.113.50"}
	if r := e.do("GET", "/ready", nil, spoof); r.code != 403 {
		t.Fatalf("spoofed header escaped ban %d", r.code)
	}
	if r := e.do("GET", "/ready", nil, map[string]string{"X-Forwarded-For": "198.51.100.1"}); r.code != 200 {
		t.Fatalf("other client %d", r.code)
	}
	// Missing token is not banned by default.
	if r := e.do("GET", "/ready", nil, map[string]string{"Authorization": "", "X-Forwarded-For": "198.51.100.2"}); r.code != 401 {
		t.Fatal("missing token")
	}
	if r := e.do("GET", "/ready", nil, map[string]string{"X-Forwarded-For": "198.51.100.2"}); r.code != 200 {
		t.Fatal("missing token caused a ban")
	}
	e.stop()
	// Bans persist across restarts.
	e2 := startEnv(t, cfg)
	if r := e2.do("GET", "/ready", nil, banned); r.code != 403 {
		t.Fatalf("ban lost after restart: %d", r.code)
	}
}

func TestWorkerIPCMode(t *testing.T) {
	sockDir := testutil.ShortTempDir(t)
	cfg := testutil.Config(t, testutil.Options{Socket: filepath.Join(sockDir, "w.sock")})
	reg, err := NewProviderRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := worker.NewServer(cfg, reg, quietLogger())
	if err := ws.Listen(); err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithCancel(context.Background())
	wdone := make(chan struct{})
	go func() { _ = ws.Serve(wctx); close(wdone) }()

	e := startEnv(t, cfg)
	if r := e.do("GET", "/ready", nil, nil); r.code != 200 {
		t.Fatalf("ready via worker: %d %v", r.code, r.body)
	}
	r := e.create("remember GREEN-9", nil)
	e.waitStatus(str(r.body["job_id"]), "completed")
	sid := str(r.body["session_id"])
	if s := e.do("GET", "/sessions/"+sid, nil, nil); s.body["native_session"] != "confirmed" {
		t.Fatalf("native not confirmed over IPC: %v", s.body)
	}
	f := e.do("POST", "/sessions/"+sid+"/messages", map[string]any{"prompt": "code?"}, nil)
	e.waitStatus(str(f.body["job_id"]), "completed")
	res := e.do("GET", "/jobs/"+str(f.body["job_id"])+"/result", nil, nil)
	if !strings.Contains(str(res.body["answer"]), "GREEN-9") {
		t.Fatalf("resume over IPC: %v", res.body)
	}
	// Cancel through the worker.
	c := e.create("FAKE_SLEEP=30s", nil)
	e.waitStatus(str(c.body["job_id"]), "running")
	e.do("POST", "/jobs/"+str(c.body["job_id"])+"/cancel", nil, nil)
	e.waitStatus(str(c.body["job_id"]), "cancelled")

	// Worker down: readiness and submissions report 503.
	wcancel()
	<-wdone
	time.Sleep(20 * time.Millisecond)
	e2 := startEnv(t, cfg) // fresh client without a cached health result
	if r := e2.do("GET", "/ready", nil, nil); r.code != 503 {
		t.Fatalf("ready without worker: %d", r.code)
	}
	if r := e2.create("x", nil); r.code != 503 || errCode(r) != "PROVIDER_UNAVAILABLE" {
		t.Fatalf("create without worker: %d %v", r.code, r.body)
	}
}

func TestWorkerRejectsUnsafeRequests(t *testing.T) {
	sockDir := testutil.ShortTempDir(t)
	cfg := testutil.Config(t, testutil.Options{Socket: filepath.Join(sockDir, "w.sock")})
	reg, _ := NewProviderRegistry(cfg, nil)
	ws := worker.NewServer(cfg, reg, quietLogger())
	if err := ws.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = ws.Serve(ctx) }()
	cl := worker.NewClient(cfg.Workers.Socket, time.Second)
	base := func() workerReq {
		return workerReq{JobID: uuid.NewString(), SessionID: uuid.NewString(), NativeSessionID: uuid.NewString(), Model: "sonnet",
			Prompt: "hi", Project: "general", WorkingDirectory: cfg.Projects["general"], PermissionProfile: "readonly", MaxTurns: 5, Timeout: 10 * time.Second}
	}
	bad := []func(*workerReq){
		func(r *workerReq) { r.WorkingDirectory = "/" },
		func(r *workerReq) { r.RawOutputPath = "/etc/passwd" },
		func(r *workerReq) { r.MaxTurns = 100000 },
		func(r *workerReq) { r.JobID = "../../x" },
		func(r *workerReq) { r.PermissionProfile = "admin" },
	}
	for i, mut := range bad {
		r := base()
		mut(&r)
		res, err := cl.Execute(context.Background(), "claude", r, nil)
		if err != nil || !res.Failed() {
			t.Errorf("case %d accepted: %+v %v", i, res, err)
		}
	}
	res, err := cl.Execute(context.Background(), "claude", base(), nil)
	if err != nil || res.Failed() {
		t.Fatalf("valid request: %+v %v", res, err)
	}
}
