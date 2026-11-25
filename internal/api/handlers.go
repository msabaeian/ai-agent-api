package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/msabawellis/go-ai-agent/internal/config"
	"github.com/msabawellis/go-ai-agent/internal/httpx"
	"github.com/msabawellis/go-ai-agent/internal/job"
	"github.com/msabawellis/go-ai-agent/internal/storage"
)

// CreateSessionRequest is the body of POST /sessions.
type CreateSessionRequest struct {
	Provider          string `json:"provider"`
	Model             string `json:"model"`
	Project           string `json:"project"`
	PermissionProfile string `json:"permission_profile"`
	// Effort is the reasoning effort level (see GET /providers for the
	// values each provider accepts). Empty uses the provider default.
	Effort         string `json:"effort,omitempty"`
	Prompt         string `json:"prompt"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
}

// MessageRequest is the body of POST /sessions/{id}/messages.
type MessageRequest struct {
	Prompt         string `json:"prompt"`
	TimeoutSeconds *int   `json:"timeout_seconds"`
}

// JobEnvelope is returned when work is accepted.
type JobEnvelope struct {
	SessionID string `json:"session_id"`
	JobID     string `json:"job_id"`
	Status    string `json:"status"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
}

// SessionResponse describes a session.
type SessionResponse struct {
	SessionID         string    `json:"session_id"`
	Provider          string    `json:"provider"`
	Model             string    `json:"model"`
	Project           string    `json:"project"`
	PermissionProfile string    `json:"permission_profile"`
	BrowserEnabled    bool      `json:"browser_enabled"`
	Effort            *string   `json:"effort"`
	NativeSession     string    `json:"native_session"`
	Blocked           bool      `json:"blocked"`
	BlockedReason     *string   `json:"blocked_reason"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// JobResponse describes job state for polling.
type JobResponse struct {
	JobID      string     `json:"job_id"`
	SessionID  string     `json:"session_id"`
	Sequence   int        `json:"sequence"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// Usage reports token and cost metrics; null when unavailable.
type Usage struct {
	InputTokens  *int64   `json:"input_tokens"`
	OutputTokens *int64   `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd"`
}

// ResultError is the job-level error, if any.
type ResultError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ResultResponse is the final job outcome.
type ResultResponse struct {
	JobID      string       `json:"job_id"`
	SessionID  string       `json:"session_id"`
	Status     string       `json:"status"`
	Answer     *string      `json:"answer"`
	Error      *ResultError `json:"error"`
	Usage      Usage        `json:"usage"`
	DurationMS *int64       `json:"duration_ms"`
	FinishedAt *time.Time   `json:"finished_at"`
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var req CreateSessionRequest
	if e := s.decodeJSON(w, r, &req); e != nil {
		writeErr(w, e)
		return
	}
	key, e := idempotencyKey(r)
	if e != nil {
		writeErr(w, e)
		return
	}
	// Apply defaults, then validate known identifiers only.
	if req.Provider == "" {
		req.Provider = s.cfg.Defaults.Provider
	}
	view, ok := s.cfg.Provider(req.Provider)
	if !ok {
		writeErr(w, badRequest("UNKNOWN_PROVIDER", "unknown or disabled provider"))
		return
	}
	if req.Model == "" {
		req.Model = view.DefaultModel
	}
	if req.Effort == "" {
		req.Effort = view.DefaultEffort
	}
	if req.Project == "" {
		req.Project = s.cfg.Defaults.Project
		if req.Project == "" && len(s.cfg.Projects) == 1 {
			req.Project = s.cfg.ProjectNames()[0]
		}
	}
	if req.PermissionProfile == "" {
		req.PermissionProfile = s.defaultProfile()
	}
	timeout, e := s.timeoutSeconds(req.TimeoutSeconds)
	if e != nil {
		writeErr(w, e)
		return
	}
	req.TimeoutSeconds = &timeout
	if e := validatePrompt(req.Prompt); e != nil {
		writeErr(w, e)
		return
	}
	if !contains(view.Models, req.Model) {
		writeErr(w, badRequest("UNKNOWN_MODEL", "model is not allowed for this provider"))
		return
	}
	if req.Effort != "" && !contains(view.EffortLevels, req.Effort) {
		writeErr(w, badRequest("UNKNOWN_EFFORT", "effort level is not allowed for this provider"))
		return
	}
	workdir, ok := s.cfg.Projects[req.Project]
	if !ok {
		writeErr(w, badRequest("UNKNOWN_PROJECT", "unknown or missing project"))
		return
	}
	prof, ok := s.cfg.PermissionProfiles[req.PermissionProfile]
	if !ok {
		writeErr(w, badRequest("UNKNOWN_PERMISSION_PROFILE", "unknown or missing permission profile"))
		return
	}
	if prof.PolicyFile(req.Provider) == "" {
		writeErr(w, badRequest("PROFILE_NOT_SUPPORTED", fmt.Sprintf(
			"permission profile %q has no %s, so it cannot run with provider %s; add permission_profiles.%s.%s to the server config",
			req.PermissionProfile, config.PolicyKey(req.Provider), req.Provider, req.PermissionProfile, config.PolicyKey(req.Provider))))
		return
	}
	if prof.Browser && !view.Browser {
		writeErr(w, badRequest("BROWSER_DISABLED", "browser execution is disabled on this server"))
		return
	}
	if e := s.providerAvailable(r.Context(), req.Provider); e != nil {
		writeErr(w, e)
		return
	}

	// Claude takes a server-chosen native ID; opencode reports its own.
	nativeID := ""
	if view.PresetSessionID {
		nativeID = uuid.NewString()
	}
	sess := storage.Session{
		ID:                uuid.NewString(),
		Provider:          req.Provider,
		NativeSessionID:   nativeID,
		Model:             req.Model,
		Project:           req.Project,
		WorkingDirectory:  workdir,
		PermissionProfile: req.PermissionProfile,
		PolicyVersion:     job.PolicyVersion(s.cfg, req.Provider, req.PermissionProfile),
		BrowserEnabled:    prof.Browser,
		Effort:            req.Effort,
	}
	j := storage.Job{ID: uuid.NewString(), Prompt: req.Prompt, TimeoutSeconds: timeout}
	var idem *storage.Idempotency
	if key != "" {
		idem = &storage.Idempotency{Key: key, Scope: "POST /sessions", RequestHash: hashRequest(req), Retention: s.cfg.Storage.IdempotencyRetention.D()}
	}
	acc, err := s.store.CreateSessionWithJob(r.Context(), sess, j, idem, s.cfg.Workers.MaxQueuedJobs)
	if err != nil {
		if se := storeErr(err); se.status == http.StatusInternalServerError {
			s.log.Error("create session", "err", err)
		}
		writeErr(w, storeErr(err))
		return
	}
	if acc.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
		existing, err := s.store.GetSession(r.Context(), acc.SessionID)
		if err == nil {
			req.Model = existing.Model
			req.Provider = existing.Provider
		}
	} else {
		s.sched.Notify()
	}
	httpx.WriteJSON(w, http.StatusAccepted, JobEnvelope{SessionID: acc.SessionID, JobID: acc.JobID, Status: acc.Status, Provider: req.Provider, Model: req.Model})
}

// defaultProfile returns the configured default or the least-privileged
// built-in name if present.
func (s *Server) defaultProfile() string {
	if s.cfg.Defaults.PermissionProfile != "" {
		return s.cfg.Defaults.PermissionProfile
	}
	if _, ok := s.cfg.PermissionProfiles["readonly"]; ok {
		return "readonly"
	}
	return ""
}

func (s *Server) addMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, storeErr(storage.ErrNotFound))
		return
	}
	var req MessageRequest
	if e := s.decodeJSON(w, r, &req); e != nil {
		writeErr(w, e)
		return
	}
	key, e := idempotencyKey(r)
	if e != nil {
		writeErr(w, e)
		return
	}
	timeout, e := s.timeoutSeconds(req.TimeoutSeconds)
	if e != nil {
		writeErr(w, e)
		return
	}
	req.TimeoutSeconds = &timeout
	if e := validatePrompt(req.Prompt); e != nil {
		writeErr(w, e)
		return
	}
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeErr(w, storeErr(err))
		return
	}
	if _, ok := s.cfg.PermissionProfiles[sess.PermissionProfile]; !ok {
		writeErr(w, &apiError{http.StatusConflict, "PROFILE_REVOKED", "the session's permission profile is no longer available"})
		return
	}
	if e := s.providerAvailable(r.Context(), sess.Provider); e != nil {
		writeErr(w, e)
		return
	}
	j := storage.Job{ID: uuid.NewString(), Prompt: req.Prompt, TimeoutSeconds: timeout}
	var idem *storage.Idempotency
	if key != "" {
		idem = &storage.Idempotency{Key: key, Scope: "POST /sessions/" + id + "/messages", RequestHash: hashRequest(req), Retention: s.cfg.Storage.IdempotencyRetention.D()}
	}
	acc, err := s.store.AddJob(r.Context(), id, j, idem, s.cfg.Workers.MaxQueuedJobs)
	if err != nil {
		if se := storeErr(err); se.status == http.StatusInternalServerError {
			s.log.Error("add message", "err", err)
		}
		writeErr(w, storeErr(err))
		return
	}
	if acc.Replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	} else {
		s.sched.Notify()
	}
	httpx.WriteJSON(w, http.StatusAccepted, JobEnvelope{SessionID: acc.SessionID, JobID: acc.JobID, Status: acc.Status, Provider: sess.Provider, Model: sess.Model})
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, storeErr(storage.ErrNotFound))
		return
	}
	se, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		writeErr(w, storeErr(err))
		return
	}
	resp := SessionResponse{
		SessionID: se.ID, Provider: se.Provider, Model: se.Model, Project: se.Project,
		PermissionProfile: se.PermissionProfile, BrowserEnabled: se.BrowserEnabled,
		NativeSession: se.NativeState, Blocked: se.Blocked, CreatedAt: se.CreatedAt, UpdatedAt: se.UpdatedAt,
	}
	if se.Blocked {
		reason := se.BlockedReason
		resp.BlockedReason = &reason
	}
	if se.Effort != "" {
		effort := se.Effort
		resp.Effort = &effort
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) loadJob(w http.ResponseWriter, r *http.Request) (*storage.Job, bool) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, storeErr(storage.ErrNotFound))
		return nil, false
	}
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		writeErr(w, storeErr(err))
		return nil, false
	}
	return j, true
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.loadJob(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, JobResponse{JobID: j.ID, SessionID: j.SessionID, Sequence: j.Sequence, Status: j.Status,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt})
}

func (s *Server) getResult(w http.ResponseWriter, r *http.Request) {
	j, ok := s.loadJob(w, r)
	if !ok {
		return
	}
	if !storage.IsTerminal(j.Status) {
		httpx.WriteError(w, http.StatusConflict, "JOB_NOT_FINISHED", "job is "+j.Status+"; poll GET /jobs/{id} until it finishes")
		return
	}
	resp := ResultResponse{JobID: j.ID, SessionID: j.SessionID, Status: j.Status, DurationMS: j.DurationMS, FinishedAt: j.FinishedAt,
		Usage: Usage{InputTokens: j.InputTokens, OutputTokens: j.OutputTokens, CostUSD: j.CostUSD}}
	if j.Status == storage.StatusCompleted || j.Result != "" {
		a := j.Result
		resp.Answer = &a
	}
	if j.ErrorCode != "" {
		resp.Error = &ResultError{Code: j.ErrorCode, Message: j.ErrorMessage}
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, storeErr(storage.ErrNotFound))
		return
	}
	out, err := s.store.RequestCancel(r.Context(), id)
	if err != nil {
		writeErr(w, storeErr(err))
		return
	}
	if out.Signal {
		s.sched.Cancel(id)
	}
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		writeErr(w, storeErr(err))
		return
	}
	status := http.StatusAccepted
	if storage.IsTerminal(j.Status) {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, JobResponse{JobID: j.ID, SessionID: j.SessionID, Sequence: j.Sequence, Status: j.Status,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt})
}

// ProviderInfo is one entry of GET /providers.
type ProviderInfo struct {
	Name          string   `json:"name"`
	DefaultModel  string   `json:"default_model"`
	Models        []string `json:"models"`
	EffortLevels  []string `json:"effort_levels"`
	DefaultEffort *string  `json:"default_effort"`
	Capabilities  struct {
		Resume         bool `json:"resume"`
		ModelSelection bool `json:"model_selection"`
		BrowserControl bool `json:"browser_control"`
		UsageReporting bool `json:"usage_reporting"`
		Effort         bool `json:"effort"`
	} `json:"capabilities"`
}

func (s *Server) providers(w http.ResponseWriter, _ *http.Request) {
	out := []ProviderInfo{}
	for _, name := range s.cfg.ProviderNames() {
		v, _ := s.cfg.Provider(name)
		p := ProviderInfo{Name: name, DefaultModel: v.DefaultModel, Models: v.Models, EffortLevels: v.EffortLevels}
		if p.EffortLevels == nil {
			p.EffortLevels = []string{}
		}
		if v.DefaultEffort != "" {
			d := v.DefaultEffort
			p.DefaultEffort = &d
		}
		p.Capabilities.Resume = true
		p.Capabilities.ModelSelection = true
		p.Capabilities.BrowserControl = v.Browser
		p.Capabilities.UsageReporting = true
		p.Capabilities.Effort = len(v.EffortLevels) > 0
		out = append(out, p)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"providers": out})
}

// ProfileInfo is one entry of GET /permission-profiles.
type ProfileInfo struct {
	Name      string `json:"name"`
	Browser   bool   `json:"browser"`
	Available bool   `json:"available"`
	Default   bool   `json:"default"`
	// Providers lists the enabled providers this profile can run with.
	Providers []string `json:"providers"`
}

func (s *Server) profiles(w http.ResponseWriter, _ *http.Request) {
	def := s.defaultProfile()
	out := []ProfileInfo{}
	for _, name := range s.cfg.ProfileNames() {
		p := s.cfg.PermissionProfiles[name]
		info := ProfileInfo{Name: name, Browser: p.Browser, Default: name == def, Providers: []string{}}
		for _, prov := range s.cfg.ProviderNames() {
			v, _ := s.cfg.Provider(prov)
			if p.PolicyFile(prov) != "" && (!p.Browser || v.Browser) {
				info.Providers = append(info.Providers, prov)
			}
		}
		info.Available = len(info.Providers) > 0
		out = append(out, info)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"permission_profiles": out, "projects": s.cfg.ProjectNames()})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	checks := map[string]string{"database": "ok"}
	ok := true
	if err := s.store.Ping(ctx); err != nil {
		checks["database"] = "unavailable"
		ok = false
	}
	for _, name := range s.cfg.ProviderNames() {
		checks["provider."+name] = "ok"
		if err := s.exec.Health(ctx, name); err != nil {
			checks["provider."+name] = "unavailable"
			ok = false
		}
	}
	status := http.StatusOK
	state := "ready"
	if !ok {
		status = http.StatusServiceUnavailable
		state = "not_ready"
	}
	httpx.WriteJSON(w, status, map[string]any{"status": state, "checks": checks})
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
