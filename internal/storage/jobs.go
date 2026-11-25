package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Job statuses.
const (
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusCancelling  = "cancelling"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusCancelled   = "cancelled"
	StatusTimedOut    = "timed_out"
	StatusInterrupted = "interrupted"
)

// IsTerminal reports whether a status can no longer change.
func IsTerminal(status string) bool {
	switch status {
	case StatusCompleted, StatusFailed, StatusCancelled, StatusTimedOut, StatusInterrupted:
		return true
	}
	return false
}

// Native session states.
const (
	NativeReserved  = "reserved"
	NativeConfirmed = "confirmed"
)

// Session is a conversation bound to one provider-native session.
type Session struct {
	ID                string
	Provider          string
	NativeSessionID   string
	NativeState       string
	Model             string
	Project           string
	WorkingDirectory  string
	PermissionProfile string
	PolicyVersion     string
	BrowserEnabled    bool
	// Effort is the reasoning effort level, or "" for the CLI default.
	Effort        string
	Blocked       bool
	BlockedReason string
	// ReportedCostUSD is the last cost total the CLI reported for the native
	// session (used when the CLI reports cumulative cost).
	ReportedCostUSD *float64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Job is one prompt executed within a session.
type Job struct {
	ID              string
	SessionID       string
	Sequence        int
	Prompt          string
	Status          string
	Result          string
	ErrorCode       string
	ErrorMessage    string
	RawOutputPath   string
	ExitCode        *int
	InputTokens     *int64
	OutputTokens    *int64
	CostUSD         *float64
	DurationMS      *int64
	TimeoutSeconds  int
	CancelRequested bool
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

// Idempotency identifies a client retry key within an operation scope.
type Idempotency struct {
	Key         string
	Scope       string
	RequestHash string
	Retention   time.Duration
}

// Accepted is the envelope returned for queued work.
type Accepted struct {
	SessionID string
	JobID     string
	Status    string
	// Replayed is true when an idempotent retry returned the original job.
	Replayed bool
}

// checkIdempotency returns a replayed envelope, a conflict, or nil to proceed.
func (s *Store) checkIdempotency(ctx context.Context, tx *sql.Tx, idem *Idempotency) (*Accepted, error) {
	if idem == nil || idem.Key == "" {
		return nil, nil
	}
	var hash, sid, jid, exp string
	err := tx.QueryRowContext(ctx, `SELECT request_hash, session_id, job_id, expires_at FROM idempotency_keys WHERE key = ? AND scope = ?`,
		idem.Key, idem.Scope).Scan(&hash, &sid, &jid, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if exp <= s.ts() {
		if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE key = ? AND scope = ?`, idem.Key, idem.Scope); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if hash != idem.RequestHash {
		return nil, ErrIdempotencyConflict
	}
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, jid).Scan(&status); err != nil {
		return nil, err
	}
	return &Accepted{SessionID: sid, JobID: jid, Status: status, Replayed: true}, nil
}

func (s *Store) storeIdempotency(ctx context.Context, tx *sql.Tx, idem *Idempotency, sid, jid string) error {
	if idem == nil || idem.Key == "" {
		return nil
	}
	now := s.now()
	_, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys (key, scope, request_hash, session_id, job_id, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		idem.Key, idem.Scope, idem.RequestHash, sid, jid, now.Format(TimeFormat), now.Add(idem.Retention).Format(TimeFormat))
	return err
}

func (s *Store) checkQueue(ctx context.Context, tx *sql.Tx, maxQueued int) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status = 'queued'`).Scan(&n); err != nil {
		return err
	}
	if n >= maxQueued {
		return ErrQueueFull
	}
	return nil
}

func (s *Store) insertJob(ctx context.Context, tx *sql.Tx, j *Job) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO jobs (id, session_id, sequence, prompt, status, timeout_seconds, created_at) VALUES (?, ?, ?, ?, 'queued', ?, ?)`,
		j.ID, j.SessionID, j.Sequence, j.Prompt, j.TimeoutSeconds, s.ts())
	return err
}

// CreateSessionWithJob inserts a session and its first job atomically.
func (s *Store) CreateSessionWithJob(ctx context.Context, sess Session, job Job, idem *Idempotency, maxQueued int) (Accepted, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Accepted{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if rep, err := s.checkIdempotency(ctx, tx, idem); err != nil || rep != nil {
		if rep != nil {
			return *rep, tx.Commit()
		}
		return Accepted{}, err
	}
	if err := s.checkQueue(ctx, tx, maxQueued); err != nil {
		return Accepted{}, err
	}
	now := s.ts()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, provider, native_session_id, native_state, model, project, working_directory, permission_profile, policy_version, browser_enabled, effort, created_at, updated_at)
		VALUES (?, ?, ?, 'reserved', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.Provider, nullString(sess.NativeSessionID), sess.Model, sess.Project, sess.WorkingDirectory, sess.PermissionProfile, sess.PolicyVersion, boolInt(sess.BrowserEnabled), nullString(sess.Effort), now, now); err != nil {
		return Accepted{}, err
	}
	job.SessionID = sess.ID
	job.Sequence = 1
	if err := s.insertJob(ctx, tx, &job); err != nil {
		return Accepted{}, err
	}
	if err := s.storeIdempotency(ctx, tx, idem, sess.ID, job.ID); err != nil {
		return Accepted{}, err
	}
	if err := tx.Commit(); err != nil {
		return Accepted{}, err
	}
	return Accepted{SessionID: sess.ID, JobID: job.ID, Status: StatusQueued}, nil
}

// AddJob queues a follow-up prompt for an existing session.
func (s *Store) AddJob(ctx context.Context, sessionID string, job Job, idem *Idempotency, maxQueued int) (Accepted, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Accepted{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var blocked int
	if err := tx.QueryRowContext(ctx, `SELECT blocked FROM sessions WHERE id = ?`, sessionID).Scan(&blocked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Accepted{}, ErrNotFound
		}
		return Accepted{}, err
	}
	if rep, err := s.checkIdempotency(ctx, tx, idem); err != nil || rep != nil {
		if rep != nil {
			if rep.SessionID != sessionID {
				return Accepted{}, ErrIdempotencyConflict
			}
			return *rep, tx.Commit()
		}
		return Accepted{}, err
	}
	if blocked != 0 {
		return Accepted{}, ErrSessionBlocked
	}
	if err := s.checkQueue(ctx, tx, maxQueued); err != nil {
		return Accepted{}, err
	}
	var seq int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), 0) + 1 FROM jobs WHERE session_id = ?`, sessionID).Scan(&seq); err != nil {
		return Accepted{}, err
	}
	job.SessionID = sessionID
	job.Sequence = seq
	if err := s.insertJob(ctx, tx, &job); err != nil {
		return Accepted{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, s.ts(), sessionID); err != nil {
		return Accepted{}, err
	}
	if err := s.storeIdempotency(ctx, tx, idem, sessionID, job.ID); err != nil {
		return Accepted{}, err
	}
	if err := tx.Commit(); err != nil {
		return Accepted{}, err
	}
	return Accepted{SessionID: sessionID, JobID: job.ID, Status: StatusQueued}, nil
}

const sessionCols = `id, provider, COALESCE(native_session_id, ''), native_state, model, project, working_directory, permission_profile, policy_version, browser_enabled, COALESCE(effort, ''), blocked, COALESCE(blocked_reason, ''), reported_cost_usd, created_at, updated_at`

type scanner interface{ Scan(dest ...any) error }

func scanSession(r scanner) (*Session, error) {
	var se Session
	var browser, blocked int
	var created, updated string
	var cost sql.NullFloat64
	err := r.Scan(&se.ID, &se.Provider, &se.NativeSessionID, &se.NativeState, &se.Model, &se.Project, &se.WorkingDirectory,
		&se.PermissionProfile, &se.PolicyVersion, &browser, &se.Effort, &blocked, &se.BlockedReason, &cost, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cost.Valid {
		se.ReportedCostUSD = &cost.Float64
	}
	se.BrowserEnabled = browser != 0
	se.Blocked = blocked != 0
	se.CreatedAt = mustTime(created)
	se.UpdatedAt = mustTime(updated)
	return &se, nil
}

// GetSession loads a session by ID.
func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	return scanSession(s.db.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, id))
}

const jobCols = `id, session_id, sequence, prompt, status, COALESCE(result, ''), COALESCE(error_code, ''), COALESCE(error_message, ''), COALESCE(raw_output_path, ''),
	exit_code, input_tokens, output_tokens, cost_usd, duration_ms, timeout_seconds, cancel_requested, created_at, started_at, finished_at`

func scanJob(r scanner) (*Job, error) {
	var j Job
	var exit, in, out, dur sql.NullInt64
	var cost sql.NullFloat64
	var cancel int
	var created string
	var started, finished sql.NullString
	err := r.Scan(&j.ID, &j.SessionID, &j.Sequence, &j.Prompt, &j.Status, &j.Result, &j.ErrorCode, &j.ErrorMessage, &j.RawOutputPath,
		&exit, &in, &out, &cost, &dur, &j.TimeoutSeconds, &cancel, &created, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if exit.Valid {
		v := int(exit.Int64)
		j.ExitCode = &v
	}
	if in.Valid {
		j.InputTokens = &in.Int64
	}
	if out.Valid {
		j.OutputTokens = &out.Int64
	}
	if dur.Valid {
		j.DurationMS = &dur.Int64
	}
	if cost.Valid {
		j.CostUSD = &cost.Float64
	}
	j.CancelRequested = cancel != 0
	j.CreatedAt = mustTime(created)
	j.StartedAt = parseTime(started)
	j.FinishedAt = parseTime(finished)
	return &j, nil
}

// GetJob loads a job by ID.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
}

// ClaimNext atomically selects the oldest eligible queued job and marks it
// running. A job is eligible when its session is not blocked, it is the
// earliest unfinished job of its session (FIFO, one active job per
// session), no active job uses the same workspace, and browser capacity is
// available when the session needs the browser. Blocked resource groups are
// skipped rather than holding a worker.
func (s *Store) ClaimNext(ctx context.Context, maxBrowserJobs int) (*Job, *Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	err = tx.QueryRowContext(ctx, `
SELECT j.id FROM jobs j JOIN sessions s ON s.id = j.session_id
WHERE j.status = 'queued' AND s.blocked = 0
  AND j.sequence = (SELECT MIN(j2.sequence) FROM jobs j2 WHERE j2.session_id = j.session_id AND j2.status IN ('queued', 'running', 'cancelling'))
  AND NOT EXISTS (
        SELECT 1 FROM jobs j3 JOIN sessions s3 ON s3.id = j3.session_id
        WHERE j3.status IN ('running', 'cancelling') AND s3.working_directory = s.working_directory)
  AND (s.browser_enabled = 0 OR (
        SELECT COUNT(*) FROM jobs j4 JOIN sessions s4 ON s4.id = j4.session_id
        WHERE j4.status IN ('running', 'cancelling') AND s4.browser_enabled = 1) < ?)
ORDER BY j.created_at, j.rowid
LIMIT 1`, maxBrowserJobs).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'running', started_at = ? WHERE id = ? AND status = 'queued'`, s.ts(), id)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, nil, nil
	}
	job, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
	if err != nil {
		return nil, nil, err
	}
	sess, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE id = ?`, job.SessionID))
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return job, sess, nil
}

// SetRawOutputPath records where raw output for a job is stored.
func (s *Store) SetRawOutputPath(ctx context.Context, jobID, path string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET raw_output_path = ? WHERE id = ?`, path, jobID)
	return err
}

// ConfirmNativeSession records the provider-reported native session ID. It
// is called as soon as the ID is observed.
func (s *Store) ConfirmNativeSession(ctx context.Context, sessionID, nativeID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET native_session_id = ?, native_state = 'confirmed', updated_at = ? WHERE id = ?`,
		nativeID, s.ts(), sessionID)
	return err
}

// Finish describes a terminal job outcome.
type Finish struct {
	Status       string
	Answer       string
	ErrorCode    string
	ErrorMessage string
	ExitCode     *int
	InputTokens  *int64
	OutputTokens *int64
	CostUSD      *float64
	DurationMS   *int64
	// BlockReason, when set, blocks the session in the same transaction.
	BlockReason string
	// SessionReportedCostUSD, when set, updates the session's running cost.
	SessionReportedCostUSD *float64
}

// FinishJob writes a terminal state if the job is still active. The first
// committed terminal state wins; it returns false if the job was already
// terminal.
func (s *Store) FinishJob(ctx context.Context, jobID string, f Finish) (bool, error) {
	if !IsTerminal(f.Status) {
		return false, errors.New("finish requires a terminal status")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.ts()
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status = ?, result = ?, error_code = NULLIF(?, ''), error_message = NULLIF(?, ''),
		exit_code = ?, input_tokens = ?, output_tokens = ?, cost_usd = ?, duration_ms = ?, finished_at = ?
		WHERE id = ? AND status IN ('running', 'cancelling')`,
		f.Status, nullString(f.Answer), f.ErrorCode, f.ErrorMessage, f.ExitCode, f.InputTokens, f.OutputTokens, f.CostUSD, f.DurationMS, now, jobID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if f.SessionReportedCostUSD != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET reported_cost_usd = ? WHERE id = (SELECT session_id FROM jobs WHERE id = ?)`,
			*f.SessionReportedCostUSD, jobID); err != nil {
			return false, err
		}
	}
	if f.BlockReason != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET blocked = 1, blocked_reason = ?, updated_at = ? WHERE id = (SELECT session_id FROM jobs WHERE id = ?)`,
			f.BlockReason, now, jobID); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CancelOutcome reports what RequestCancel did.
type CancelOutcome struct {
	Status string
	// Signal is true when a running job must be signalled.
	Signal bool
}

// RequestCancel cancels a queued job immediately or marks a running job as
// cancelling. Terminal jobs are returned unchanged.
func (s *Store) RequestCancel(ctx context.Context, jobID string) (CancelOutcome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CancelOutcome{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, jobID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CancelOutcome{}, ErrNotFound
		}
		return CancelOutcome{}, err
	}
	now := s.ts()
	out := CancelOutcome{Status: status}
	switch status {
	case StatusQueued:
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'cancelled', cancel_requested = 1, error_code = 'CANCELLED', error_message = 'cancelled before start', finished_at = ? WHERE id = ?`, now, jobID); err != nil {
			return CancelOutcome{}, err
		}
		out.Status = StatusCancelled
	case StatusRunning:
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'cancelling', cancel_requested = 1 WHERE id = ?`, jobID); err != nil {
			return CancelOutcome{}, err
		}
		out.Status = StatusCancelling
		out.Signal = true
	case StatusCancelling:
		out.Signal = true
	}
	return out, tx.Commit()
}

// RecoverInterrupted marks running/cancelling jobs from a previous process
// as interrupted and blocks their sessions, so dependent queued jobs wait
// for an operator. Interrupted work is never retried automatically.
func (s *Store) RecoverInterrupted(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.ts()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET blocked = 1, blocked_reason = 'a job was interrupted by a server restart; side effects are unknown', updated_at = ?
		WHERE id IN (SELECT session_id FROM jobs WHERE status IN ('running', 'cancelling'))`, now); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'interrupted', error_code = 'INTERRUPTED', error_message = 'server restarted while the job was running', finished_at = ?
		WHERE status IN ('running', 'cancelling')`, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), tx.Commit()
}

// ResolveSession unblocks a session. With resetNative the session forgets its
// native ID and starts a fresh native session on the next job: newNativeID is
// the reserved ID, or "" when the provider assigns one itself.
func (s *Store) ResolveSession(ctx context.Context, id string, resetNative bool, newNativeID string) error {
	var res sql.Result
	var err error
	if resetNative {
		res, err = s.db.ExecContext(ctx, `UPDATE sessions SET blocked = 0, blocked_reason = NULL, native_session_id = ?, native_state = 'reserved', reported_cost_usd = NULL, updated_at = ? WHERE id = ?`, nullString(newNativeID), s.ts(), id)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE sessions SET blocked = 0, blocked_reason = NULL, updated_at = ? WHERE id = ?`, s.ts(), id)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListBlockedSessions returns sessions awaiting operator resolution.
func (s *Store) ListBlockedSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionCols+` FROM sessions WHERE blocked = 1 ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Session
	for rows.Next() {
		se, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *se)
	}
	return out, rows.Err()
}

// QueuedCount returns the number of queued jobs.
func (s *Store) QueuedCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status = 'queued'`).Scan(&n)
	return n, err
}

// PurgeIdempotency deletes expired idempotency keys.
func (s *Store) PurgeIdempotency(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE expires_at <= ?`, s.ts())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
