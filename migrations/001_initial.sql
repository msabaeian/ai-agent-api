-- 001_initial: sessions, jobs, bans and idempotency keys.
-- All timestamps are UTC RFC 3339 strings with nanoseconds.

CREATE TABLE sessions (
    id                 TEXT PRIMARY KEY,
    provider           TEXT NOT NULL,
    native_session_id  TEXT,
    -- reserved: ID allocated but never confirmed by the CLI.
    -- confirmed: the CLI reported this ID, so --resume is safe.
    native_state       TEXT NOT NULL DEFAULT 'reserved' CHECK (native_state IN ('reserved', 'confirmed')),
    model              TEXT NOT NULL,
    project            TEXT NOT NULL,
    working_directory  TEXT NOT NULL,
    permission_profile TEXT NOT NULL,
    policy_version     TEXT NOT NULL,
    browser_enabled    INTEGER NOT NULL DEFAULT 0,
    -- blocked sessions do not run queued jobs until an operator resolves them.
    blocked            INTEGER NOT NULL DEFAULT 0,
    blocked_reason     TEXT,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
);
CREATE UNIQUE INDEX sessions_provider_native ON sessions (provider, native_session_id) WHERE native_session_id IS NOT NULL;

CREATE TABLE jobs (
    id               TEXT PRIMARY KEY,
    session_id       TEXT NOT NULL REFERENCES sessions (id),
    sequence         INTEGER NOT NULL,
    prompt           TEXT NOT NULL,
    status           TEXT NOT NULL CHECK (status IN ('queued', 'running', 'cancelling', 'completed', 'failed', 'cancelled', 'timed_out', 'interrupted')),
    result           TEXT,
    error_code       TEXT,
    error_message    TEXT,
    raw_output_path  TEXT,
    exit_code        INTEGER,
    input_tokens     INTEGER,
    output_tokens    INTEGER,
    cost_usd         REAL,
    duration_ms      INTEGER,
    timeout_seconds  INTEGER NOT NULL,
    cancel_requested INTEGER NOT NULL DEFAULT 0,
    created_at       TEXT NOT NULL,
    started_at       TEXT,
    finished_at      TEXT
);
CREATE UNIQUE INDEX jobs_session_sequence ON jobs (session_id, sequence);
CREATE INDEX jobs_status_created ON jobs (status, created_at);

CREATE TABLE ip_bans (
    ip_address      TEXT PRIMARY KEY,
    failed_attempts INTEGER NOT NULL DEFAULT 0,
    banned_at       TEXT,
    expires_at      TEXT,
    reason          TEXT
);
CREATE INDEX ip_bans_expires ON ip_bans (expires_at);

CREATE TABLE idempotency_keys (
    key          TEXT NOT NULL,
    scope        TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    session_id   TEXT NOT NULL,
    job_id       TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL,
    PRIMARY KEY (key, scope)
);
CREATE INDEX idempotency_expires ON idempotency_keys (expires_at);
