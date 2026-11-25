-- 002_session_cost: remember the CLI's running cost total per native session
-- so per-job cost can be derived when the CLI reports cumulative totals.
ALTER TABLE sessions ADD COLUMN reported_cost_usd REAL;
