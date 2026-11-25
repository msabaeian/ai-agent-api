package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Ban is one row of ip_bans.
type Ban struct {
	IP             string
	FailedAttempts int
	BannedAt       *time.Time
	ExpiresAt      *time.Time
	Reason         string
}

// Active reports whether the ban is in force at now.
func (b Ban) Active(now time.Time) bool {
	return b.ExpiresAt != nil && b.ExpiresAt.After(now)
}

// IsBanned reports whether ip has an unexpired ban.
func (s *Store) IsBanned(ctx context.Context, ip string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ip_bans WHERE ip_address = ? AND expires_at IS NOT NULL AND expires_at > ?`, ip, s.ts()).Scan(&n)
	return n > 0, err
}

// RecordFailure counts a failed authentication and bans ip once maxAttempts
// is reached. Expired bans restart the count. It returns true when the ip is
// now banned.
func (s *Store) RecordFailure(ctx context.Context, ip string, maxAttempts int, duration time.Duration, reason string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now()
	nowS := now.Format(TimeFormat)
	var attempts int
	var expires sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT failed_attempts, expires_at FROM ip_bans WHERE ip_address = ?`, ip).Scan(&attempts, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		attempts = 0
	case err != nil:
		return false, err
	case expires.Valid && expires.String <= nowS:
		attempts = 0 // previous ban expired
	}
	attempts++
	banned := attempts >= maxAttempts
	var bannedAt, expiresAt any
	if banned {
		bannedAt = nowS
		expiresAt = now.Add(duration).Format(TimeFormat)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ip_bans (ip_address, failed_attempts, banned_at, expires_at, reason) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (ip_address) DO UPDATE SET failed_attempts = excluded.failed_attempts, banned_at = excluded.banned_at, expires_at = excluded.expires_at, reason = excluded.reason`,
		ip, attempts, bannedAt, expiresAt, reason); err != nil {
		return false, err
	}
	return banned, tx.Commit()
}

// ListBans returns all ban rows, newest first.
func (s *Store) ListBans(ctx context.Context) ([]Ban, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ip_address, failed_attempts, banned_at, expires_at, COALESCE(reason, '') FROM ip_bans ORDER BY banned_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Ban
	for rows.Next() {
		var b Ban
		var at, exp sql.NullString
		if err := rows.Scan(&b.IP, &b.FailedAttempts, &at, &exp, &b.Reason); err != nil {
			return nil, err
		}
		b.BannedAt = parseTime(at)
		b.ExpiresAt = parseTime(exp)
		out = append(out, b)
	}
	return out, rows.Err()
}

// RemoveBan deletes the ban for ip.
func (s *Store) RemoveBan(ctx context.Context, ip string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ip_bans WHERE ip_address = ?`, ip)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClearBans deletes all bans.
func (s *Store) ClearBans(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ip_bans`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PurgeExpiredBans removes expired bans.
func (s *Store) PurgeExpiredBans(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ip_bans WHERE expires_at IS NOT NULL AND expires_at <= ?`, s.ts())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
