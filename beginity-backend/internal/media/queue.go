package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PermanentError marks failures that retrying cannot fix (wrong format,
// integrity mismatch, too long). They go straight to the dead-letter state.
type PermanentError struct{ Code, Msg string }

func (e *PermanentError) Error() string { return e.Code + ": " + e.Msg }

func permanent(code, format string, a ...any) error {
	return &PermanentError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// WaitError means nothing is wrong with the upload: something it needs (the vision model)
// is not answering yet. The job goes back in the queue to be tried again after After,
// without using up one of its attempts, and the asset stays "processing".
type WaitError struct {
	After  time.Duration
	Reason string
}

func (e *WaitError) Error() string { return "waiting: " + e.Reason }

type Job struct {
	ID          int64
	AssetID     uuid.UUID
	Attempts    int
	MaxAttempts int
}

type Queue struct {
	db    *pgxpool.Pool
	lease time.Duration
}

func NewQueue(db *pgxpool.Pool, lease time.Duration) *Queue { return &Queue{db: db, lease: lease} }

// Claim takes one runnable job with SKIP LOCKED so any number of workers can
// poll concurrently. Jobs whose lease expired (worker crashed or was
// preempted) are returned to the queue first.
func (q *Queue) Claim(ctx context.Context, workerID string) (*Job, error) {
	if _, err := q.db.Exec(ctx, `UPDATE media.jobs SET status = 'queued', lease_until = NULL, updated_at = now(), last_error = 'lease expired'
		WHERE status = 'running' AND lease_until < now()`); err != nil {
		return nil, err
	}
	var j Job
	err := q.db.QueryRow(ctx, `
		UPDATE media.jobs SET status = 'running', attempts = attempts + 1, lease_until = now() + $2::interval,
		       worker_id = $1, updated_at = now()
		WHERE id = (SELECT id FROM media.jobs WHERE status = 'queued' AND run_after <= now()
		            ORDER BY run_after, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, asset_id, attempts, max_attempts`, workerID, q.lease.String()).
		Scan(&j.ID, &j.AssetID, &j.Attempts, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &j, err
}

func (q *Queue) Extend(ctx context.Context, j *Job, workerID string) error {
	tag, err := q.db.Exec(ctx, `UPDATE media.jobs SET lease_until = now() + $3::interval, updated_at = now()
		WHERE id = $1 AND worker_id = $2 AND status = 'running'`, j.ID, workerID, q.lease.String())
	if err == nil && tag.RowsAffected() == 0 {
		return errors.New("lease lost")
	}
	return err
}

// Defer puts a job back in the queue to run again after a delay. Waiting is not failing,
// so the attempt that was just claimed is handed back.
func (q *Queue) Defer(ctx context.Context, j *Job, after time.Duration, reason string) error {
	_, err := q.db.Exec(ctx, `UPDATE media.jobs SET status = 'queued', attempts = GREATEST(attempts - 1, 0), lease_until = NULL,
		last_error = $2, run_after = now() + $3::interval, updated_at = now() WHERE id = $1`, j.ID, truncate(reason, 500), after.String())
	return err
}

func (q *Queue) Succeed(ctx context.Context, j *Job) error {
	_, err := q.db.Exec(ctx, `UPDATE media.jobs SET status = 'succeeded', lease_until = NULL, last_error = NULL, updated_at = now() WHERE id = $1`, j.ID)
	return err
}

// Fail either schedules a retry with exponential backoff and full jitter, or
// moves the job to the dead-letter state and marks the asset failed/rejected.
func (q *Queue) Fail(ctx context.Context, j *Job, cause error) (dead bool, err error) {
	var perm *PermanentError
	isPerm := errors.As(cause, &perm)
	msg := truncate(cause.Error(), 500)
	if isPerm || j.Attempts >= j.MaxAttempts {
		code, status := "processing_failed", "failed"
		if isPerm {
			code, status = perm.Code, "rejected"
		}
		tx, err := q.db.Begin(ctx)
		if err != nil {
			return true, err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE media.jobs SET status = 'dead', lease_until = NULL, last_error = $2, updated_at = now() WHERE id = $1`, j.ID, msg); err != nil {
			return true, err
		}
		if _, err := tx.Exec(ctx, `UPDATE media.assets SET status = $2, failure_code = $3, updated_at = now() WHERE id = $1`, j.AssetID, status, code); err != nil {
			return true, err
		}
		return true, tx.Commit(ctx)
	}
	_, err = q.db.Exec(ctx, `UPDATE media.jobs SET status = 'queued', lease_until = NULL, last_error = $2,
		run_after = now() + $3::interval, updated_at = now() WHERE id = $1`, j.ID, msg, Backoff(j.Attempts).String())
	return false, err
}

// Backoff: base 10s doubling, capped at 30 min, full jitter.
func Backoff(attempt int) time.Duration {
	d := 10 * time.Second << min(attempt-1, 8)
	if d > 30*time.Minute {
		d = 30 * time.Minute
	}
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func (q *Queue) Depth(ctx context.Context) (queued, running, dead int64) {
	_ = q.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='queued'), count(*) FILTER (WHERE status='running'), count(*) FILTER (WHERE status='dead') FROM media.jobs`).Scan(&queued, &running, &dead)
	return
}

// Requeue moves a dead job back to the queue (operator action after a fix).
func (q *Queue) Requeue(ctx context.Context, assetID uuid.UUID) error {
	tx, err := q.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE media.jobs SET status = 'queued', attempts = 0, run_after = now(), updated_at = now() WHERE asset_id = $1 AND status = 'dead'`, assetID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media.assets SET status = 'processing', failure_code = NULL, updated_at = now() WHERE id = $1 AND status IN ('failed','rejected')`, assetID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Worker runs a claim → process → ack loop with lease renewal.
type Worker struct {
	ID        string
	Queue     *Queue
	Processor *Processor
	Log       *slog.Logger
	Metrics   *Metrics
	Poll      time.Duration
}

func (w *Worker) Run(ctx context.Context, wake <-chan struct{}) {
	for ctx.Err() == nil {
		job, err := w.Queue.Claim(ctx, w.ID)
		if err != nil {
			w.Log.Error("claim failed", "error", err)
		}
		if job == nil {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-time.After(w.Poll):
			}
			continue
		}
		w.handle(ctx, job)
	}
}

func (w *Worker) handle(ctx context.Context, job *Job) {
	start := time.Now()
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(w.Queue.lease / 3)
		defer t.Stop()
		for {
			select {
			case <-jobCtx.Done():
				return
			case <-t.C:
				if err := w.Queue.Extend(ctx, job, w.ID); err != nil {
					w.Log.Warn("lease extension failed; abandoning job", "job_id", job.ID)
					cancel()
					return
				}
			}
		}
	}()
	err := w.Processor.Process(jobCtx, job.AssetID)
	// Use a fresh context for bookkeeping so shutdown does not lose results.
	ack, ackCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ackCancel()
	if err == nil {
		_ = w.Queue.Succeed(ack, job)
		w.Metrics.Inc("media_jobs_total", "outcome", "succeeded")
		w.Metrics.Observe("media_processing_seconds", time.Since(start).Seconds())
		w.Log.Info("asset processed", "asset_id", job.AssetID, "seconds", time.Since(start).Seconds())
		return
	}
	if ctx.Err() != nil { // shutting down: release the job for another worker
		_, _ = w.Queue.db.Exec(ack, `UPDATE media.jobs SET status='queued', attempts = GREATEST(attempts-1,0), lease_until=NULL WHERE id=$1 AND worker_id=$2`, job.ID, w.ID)
		return
	}
	var wait *WaitError
	if errors.As(err, &wait) {
		if derr := w.Queue.Defer(ack, job, wait.After, wait.Reason); derr != nil {
			w.Log.Warn("could not put a waiting job back in the queue", "asset_id", job.AssetID, "error", derr)
		}
		w.Metrics.Inc("media_jobs_total", "outcome", "waiting")
		w.Log.Info("asset waiting", "asset_id", job.AssetID, "for", wait.Reason, "retry_in_seconds", wait.After.Seconds())
		return
	}
	dead, ferr := w.Queue.Fail(ack, job, err)
	outcome := "retry"
	if dead {
		outcome = "dead"
	}
	w.Metrics.Inc("media_jobs_total", "outcome", outcome)
	w.Log.Warn("asset processing failed", "asset_id", job.AssetID, "attempt", job.Attempts, "outcome", outcome, "error", truncate(err.Error(), 300), "ack_error", ferr)
}
