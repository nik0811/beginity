package media

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Janitor reclaims abandoned uploads. It runs inside media-worker replicas but
// only one instance acts at a time (PostgreSQL advisory lock).
type Janitor struct {
	DB        *pgxpool.Pool
	Store     ObjectStore
	Log       *slog.Logger
	Metrics   *Metrics
	OrphanAge time.Duration // multipart uploads with no DB row older than this are aborted
}

const janitorLock = 0x6d65646961 // "media"

func (j *Janitor) RunOnce(ctx context.Context) (expired, orphans int, err error) {
	conn, err := j.DB.Acquire(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, janitorLock).Scan(&got); err != nil || !got {
		return 0, 0, err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, janitorLock)

	// 1. Expired sessions: abort storage first, then mark expired.
	rows, err := j.DB.Query(ctx, `SELECT id, object_key, s3_upload_id FROM media.uploads
		WHERE status = 'uploading' AND expires_at < now() ORDER BY expires_at LIMIT 500`)
	if err != nil {
		return 0, 0, err
	}
	type up struct{ id, key, s3 string }
	var list []up
	for rows.Next() {
		var u up
		if err := rows.Scan(&u.id, &u.key, &u.s3); err != nil {
			rows.Close()
			return 0, 0, err
		}
		list = append(list, u)
	}
	rows.Close()
	for _, u := range list {
		if err := j.Store.AbortMultipart(ctx, u.key, u.s3); err != nil {
			j.Log.Warn("janitor abort failed", "upload_id", u.id)
			continue
		}
		if _, err := j.DB.Exec(ctx, `UPDATE media.uploads SET status = 'expired', updated_at = now() WHERE id = $1 AND status = 'uploading'`, u.id); err == nil {
			expired++
		}
	}

	// 2. Orphans: multipart uploads in storage with no live session (e.g. the
	// API crashed between CreateMultipartUpload and the DB insert).
	pending, err := j.Store.ListMultipart(ctx, "src/")
	if err != nil {
		return expired, 0, err
	}
	for _, p := range pending {
		if time.Since(p.Initiated) < j.OrphanAge {
			continue
		}
		var live bool
		if err := j.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media.uploads WHERE s3_upload_id = $1 AND status = 'uploading')`, p.UploadID).Scan(&live); err != nil {
			return expired, orphans, err
		}
		if live {
			continue
		}
		if err := j.Store.AbortMultipart(ctx, p.Key, p.UploadID); err == nil {
			orphans++
		}
	}
	j.Metrics.Add("media_janitor_expired_total", int64(expired))
	j.Metrics.Add("media_janitor_orphans_total", int64(orphans))
	return expired, orphans, nil
}

func (j *Janitor) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if e, o, err := j.RunOnce(ctx); err != nil {
			j.Log.Warn("janitor run failed", "error", err)
		} else if e+o > 0 {
			j.Log.Info("janitor reclaimed uploads", "expired", e, "orphans", o)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
