package identity

import (
	"context"
	"time"
)

const (
	// RevokedSessionRetention is how long a rotated or signed-out session row is kept.
	// The row is only needed to recognise an old refresh token being replayed (which ends
	// the whole device family). After this long it goes, and a replay simply fails as unknown.
	RevokedSessionRetention = 7 * 24 * time.Hour
	// ChallengeRetention keeps used and expired sign-in codes for a day, for support questions.
	ChallengeRetention = 24 * time.Hour

	reapLock  = 0x62676e72656170 // "bgnreap": one replica cleans at a time
	reapBatch = 5000
)

// Reap deletes rows that can no longer do anything: sessions whose refresh token has
// expired or that were rotated or revoked more than RevokedSessionRetention ago, and
// one-time codes and biometric challenges that expired more than ChallengeRetention ago.
//
// Every refresh (about every 15 minutes per signed-in device) leaves one retired session
// row behind, so without this the sessions table grows without limit. Safe to call from
// every API replica: an advisory lock lets one run and the others skip.
func (s *Service) Reap(ctx context.Context) (int64, error) {
	conn, err := s.DB.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, int64(reapLock)).Scan(&got); err != nil || !got {
		return 0, err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, int64(reapLock))

	now := s.now()
	jobs := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM sessions WHERE id IN (
			SELECT id FROM sessions WHERE refresh_expires_at < $1 OR revoked_at < $2 LIMIT $3)`,
			[]any{now, now.Add(-RevokedSessionRetention), reapBatch}},
		{`DELETE FROM auth_challenges WHERE id IN (
			SELECT id FROM auth_challenges WHERE expires_at < $1 LIMIT $2)`,
			[]any{now.Add(-ChallengeRetention), reapBatch}},
		{`DELETE FROM biometric_challenges WHERE id IN (
			SELECT id FROM biometric_challenges WHERE expires_at < $1 LIMIT $2)`,
			[]any{now.Add(-ChallengeRetention), reapBatch}},
	}
	var total int64
	for _, job := range jobs {
		// Small batches keep each delete short, so sign-ins never wait behind the cleanup.
		for {
			tag, err := conn.Exec(ctx, job.query, job.args...)
			if err != nil {
				return total, err
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < reapBatch {
				break
			}
		}
	}
	return total, nil
}
