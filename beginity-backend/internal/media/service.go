package media

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/beginity/backend/internal/grant"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	UploadTTL         time.Duration // how long a resumable session stays valid
	PartURLTTL        time.Duration // presigned part URL lifetime
	DailyBytesPerUser int64
	DailyUploads      int
	MaxActiveUploads  int
	SessionKey        []byte // HMAC key deriving upload session tokens (32+ bytes)
	PlaybackKey       []byte // HMAC key for playlist/segment tokens (shared with CDN edge)
	DeliveryMode      string // "presigned" (direct S3) or "cdn"
	PublicBaseURL     string // media-api public URL, e.g. https://media.beginity.com
	CDNBaseURL        string // e.g. https://cdn.beginity.com (cdn mode)
	SignPerMinute     int
	CreatePerHour     int
}

func (c *Config) setDefaults() error {
	if c.UploadTTL == 0 {
		c.UploadTTL = 24 * time.Hour
	}
	if c.PartURLTTL == 0 {
		c.PartURLTTL = 15 * time.Minute
	}
	if c.DailyBytesPerUser == 0 {
		c.DailyBytesPerUser = 20 * GiB
	}
	if c.DailyUploads == 0 {
		c.DailyUploads = 200
	}
	if c.MaxActiveUploads == 0 {
		c.MaxActiveUploads = 5
	}
	if c.SignPerMinute == 0 {
		c.SignPerMinute = 600
	}
	if c.CreatePerHour == 0 {
		c.CreatePerHour = 60
	}
	if c.DeliveryMode == "" {
		c.DeliveryMode = "presigned"
	}
	if len(c.SessionKey) < 32 || len(c.PlaybackKey) < 32 {
		return errors.New("media session and playback keys must be at least 32 bytes")
	}
	if c.DeliveryMode == "cdn" && c.CDNBaseURL == "" {
		return errors.New("cdn delivery requires CDNBaseURL")
	}
	if c.PublicBaseURL == "" {
		return errors.New("PublicBaseURL is required")
	}
	return nil
}

type Service struct {
	db       *pgxpool.Pool
	store    ObjectStore
	grants   *grant.Verifier
	limiter  Limiter
	cfg      Config
	metrics  *Metrics
	log      *slog.Logger
	now      func() time.Time
	playlist *playlistCache
	receipts *grant.Signer
}

// WithReceipts enables ownership receipts (media → core) for processed assets.
func (s *Service) WithReceipts(r *grant.Signer) *Service { s.receipts = r; return s }

func NewService(db *pgxpool.Pool, store ObjectStore, grants *grant.Verifier, limiter Limiter, cfg Config, metrics *Metrics, log *slog.Logger) (*Service, error) {
	if err := cfg.setDefaults(); err != nil {
		return nil, err
	}
	return &Service{db: db, store: store, grants: grants, limiter: limiter, cfg: cfg, metrics: metrics, log: log, now: time.Now, playlist: newPlaylistCache(512)}, nil
}

// ---------- create ----------

type CreateUploadRequest struct {
	Kind        string `json:"kind"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	FileName    string `json:"fileName"`
}

type UploadSession struct {
	UploadID     string    `json:"uploadId"`
	SessionToken string    `json:"sessionToken"`
	ExpiresAt    time.Time `json:"expiresAt"`
	MinPartSize  int64     `json:"minPartSize"`
	MaxPartSize  int64     `json:"maxPartSize"`
	MaxParts     int       `json:"maxParts"`
	Status       string    `json:"status"`
}

func (s *Service) CreateUpload(ctx context.Context, grantToken string, req CreateUploadRequest) (UploadSession, error) {
	claims, err := s.grants.Verify(grantToken)
	if err != nil || claims.Scope != grant.ScopeUpload {
		s.metrics.Inc("media_grant_rejections_total", "scope", "upload")
		return UploadSession{}, errUnauthorized
	}
	policy, ok := PolicyFor(req.Kind)
	if !ok {
		return UploadSession{}, errValidation("kind", "This media type is not supported.")
	}
	if claims.Kind != req.Kind {
		s.audit(ctx, claims.Subject, "upload.create", "", "denied", "grant kind mismatch")
		return UploadSession{}, &Error{Kind: "forbidden", Message: "This upload is not allowed."}
	}
	limit := policy.MaxBytes
	if claims.MaxBytes < limit {
		limit = claims.MaxBytes
	}
	if req.Size <= 0 || req.Size > limit {
		return UploadSession{}, errValidation("size", fmt.Sprintf("Files of this type must be at most %d MB.", limit/MiB))
	}
	if !policy.acceptsDeclaredType(req.ContentType) {
		return UploadSession{}, errValidation("contentType", "This file format is not supported.")
	}
	if ok, retry, err := s.limiter.Allow(ctx, "create:"+claims.Subject, s.cfg.CreatePerHour, time.Hour); err != nil {
		return UploadSession{}, err
	} else if !ok {
		return UploadSession{}, errRateLimited(int(retry.Seconds()) + 1)
	}

	token := s.sessionToken(claims.ID)
	tokenHash := sha256.Sum256([]byte(token))

	// Idempotent create: retrying with the same grant (e.g. the response was
	// lost on a flaky network) returns the same session instead of a duplicate.
	if existing, err := s.uploadByGrant(ctx, claims.ID, claims.Subject); err == nil {
		existing.SessionToken = token
		return existing, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return UploadSession{}, err
	}

	now := s.now().UTC()
	day := now.Format("2006-01-02")
	var active, usedUploads int
	var usedBytes int64
	if err := s.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM media.uploads WHERE owner_id = $1 AND status = 'uploading' AND expires_at > now()),
		       COALESCE((SELECT bytes FROM media.daily_usage WHERE owner_id = $1 AND day = $2), 0),
		       COALESCE((SELECT uploads FROM media.daily_usage WHERE owner_id = $1 AND day = $2), 0)`,
		claims.Subject, day).Scan(&active, &usedBytes, &usedUploads); err != nil {
		return UploadSession{}, err
	}
	if active >= s.cfg.MaxActiveUploads {
		return UploadSession{}, errConflict("Finish or cancel an upload in progress before starting another.", map[string]int{"activeUploads": active})
	}
	if usedBytes+req.Size > s.cfg.DailyBytesPerUser || usedUploads >= s.cfg.DailyUploads {
		s.audit(ctx, claims.Subject, "upload.create", "", "denied", "daily quota")
		return UploadSession{}, &Error{Kind: "rateLimited", Message: "You've reached today's upload limit."}
	}

	id := uuid.New()
	key := fmt.Sprintf("src/%s/%s", now.Format("2006/01/02"), id)
	s3ID, err := s.store.CreateMultipart(ctx, key, "application/octet-stream")
	if err != nil {
		return UploadSession{}, fmt.Errorf("create multipart: %w", err)
	}
	expires := now.Add(s.cfg.UploadTTL)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return UploadSession{}, err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO media.uploads (id, owner_id, kind, object_key, s3_upload_id, session_hash, grant_id,
		                           declared_size, declared_type, file_name_hint, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, claims.Subject, req.Kind, key, s3ID, tokenHash[:], claims.ID, req.Size,
		strings.ToLower(req.ContentType), sanitizeName(req.FileName), expires)
	if err != nil {
		_ = s.store.AbortMultipart(ctx, key, s3ID)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // concurrent retry with same grant won the race
			if existing, e := s.uploadByGrant(ctx, claims.ID, claims.Subject); e == nil {
				existing.SessionToken = token
				return existing, nil
			}
		}
		return UploadSession{}, err
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO media.daily_usage (owner_id, day, bytes, uploads) VALUES ($1,$2,$3,1)
		ON CONFLICT (owner_id, day) DO UPDATE SET bytes = media.daily_usage.bytes + EXCLUDED.bytes, uploads = media.daily_usage.uploads + 1`,
		claims.Subject, day, req.Size); err != nil {
		return UploadSession{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		_ = s.store.AbortMultipart(ctx, key, s3ID)
		return UploadSession{}, err
	}
	s.metrics.Inc("media_uploads_created_total", "kind", req.Kind)
	s.audit(ctx, claims.Subject, "upload.create", id.String(), "completed", req.Kind)
	return UploadSession{UploadID: id.String(), SessionToken: token, ExpiresAt: expires, MinPartSize: MinPartSize, MaxPartSize: MaxPartSize, MaxParts: MaxParts, Status: "uploading"}, nil
}

func (s *Service) uploadByGrant(ctx context.Context, grantID, owner string) (UploadSession, error) {
	var u UploadSession
	var id uuid.UUID
	err := s.db.QueryRow(ctx, `SELECT id, expires_at, status FROM media.uploads WHERE grant_id = $1 AND owner_id = $2`, grantID, owner).Scan(&id, &u.ExpiresAt, &u.Status)
	u.UploadID, u.MinPartSize, u.MaxPartSize, u.MaxParts = id.String(), MinPartSize, MaxPartSize, MaxParts
	return u, err
}

func (s *Service) sessionToken(grantID string) string {
	mac := hmac.New(sha256.New, s.cfg.SessionKey)
	mac.Write([]byte("upload-session:v1:" + grantID))
	return "bgu1." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func sanitizeName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, n)
	if len(n) > 200 {
		n = n[:200]
	}
	return n
}

// ---------- session auth ----------

type uploadRow struct {
	ID           uuid.UUID
	Owner        uuid.UUID
	Kind         string
	Status       string
	Key          string
	S3ID         string
	SessionHash  []byte
	DeclaredSize int64
	AssetID      *uuid.UUID
	ExpiresAt    time.Time
}

const uploadCols = `id, owner_id, kind, status, object_key, s3_upload_id, session_hash, declared_size, asset_id, expires_at`

func scanUpload(row pgx.Row) (uploadRow, error) {
	var u uploadRow
	err := row.Scan(&u.ID, &u.Owner, &u.Kind, &u.Status, &u.Key, &u.S3ID, &u.SessionHash, &u.DeclaredSize, &u.AssetID, &u.ExpiresAt)
	return u, err
}

// authorizeUpload loads an upload and checks the bearer session token in
// constant time. Unknown ids and wrong tokens return the same error.
func (s *Service) authorizeUpload(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, uploadID, token string, forUpdate bool) (uploadRow, error) {
	id, err := uuid.Parse(uploadID)
	if err != nil || !strings.HasPrefix(token, "bgu1.") || len(token) > 128 {
		return uploadRow{}, errNotFound
	}
	sql := `SELECT ` + uploadCols + ` FROM media.uploads WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	u, err := scanUpload(q.QueryRow(ctx, sql, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uploadRow{}, errNotFound
		}
		return uploadRow{}, err
	}
	h := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(h[:], u.SessionHash) != 1 {
		s.metrics.Inc("media_session_rejections_total")
		s.audit(ctx, "", "upload.access", uploadID, "denied", "bad session token")
		return uploadRow{}, errNotFound
	}
	return u, nil
}

// ---------- sign parts ----------

type PartRequest struct {
	Number int32  `json:"partNumber"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // base64 (std) of the 32-byte digest
}

type SignedPart struct {
	Number int32 `json:"partNumber"`
	Offset int64 `json:"offset"`
	Size   int64 `json:"size"`
	PresignedRequest
}

func (s *Service) SignParts(ctx context.Context, uploadID, token string, parts []PartRequest) ([]SignedPart, error) {
	if len(parts) == 0 || len(parts) > 100 {
		return nil, errValidation("parts", "Request between 1 and 100 parts at a time.")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	u, err := s.authorizeUpload(ctx, tx, uploadID, token, true)
	if err != nil {
		return nil, err
	}
	if ok, retry, err := s.limiter.Allow(ctx, "sign:"+u.Owner.String(), s.cfg.SignPerMinute, time.Minute); err != nil {
		return nil, err
	} else if !ok {
		return nil, errRateLimited(int(retry.Seconds()) + 1)
	}
	if u.Status != "uploading" {
		return nil, errConflict("This upload is no longer accepting data.", map[string]string{"status": u.Status})
	}
	if s.now().After(u.ExpiresAt) {
		return nil, errConflict("This upload session expired. Start the upload again.", map[string]string{"status": "expired"})
	}

	// Load the already-fixed byte layout.
	declared := map[int32][3]any{}
	rows, err := tx.Query(ctx, `SELECT part_number, byte_offset, size, sha256 FROM media.upload_parts WHERE upload_id = $1`, u.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n int32
		var off, size int64
		var sum []byte
		if err := rows.Scan(&n, &off, &size, &sum); err != nil {
			rows.Close()
			return nil, err
		}
		declared[n] = [3]any{off, size, sum}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]SignedPart, 0, len(parts))
	// Process in ascending part order so a request can declare a contiguous run.
	sortParts(parts)
	for _, p := range parts {
		sum, err := base64.StdEncoding.DecodeString(p.SHA256)
		if err != nil || len(sum) != 32 {
			return nil, errValidation("sha256", "Each part needs a SHA-256 checksum.")
		}
		if p.Number < 1 || p.Number > MaxParts {
			return nil, errValidation("partNumber", "Part number is out of range.")
		}
		var offset int64
		if d, ok := declared[p.Number]; ok {
			// Re-signing (e.g. URL expired, app restarted) must describe identical bytes.
			if d[1].(int64) != p.Size || subtle.ConstantTimeCompare(d[2].([]byte), sum) != 1 {
				return nil, errConflict("This part was already declared with different content.", map[string]int32{"partNumber": p.Number})
			}
			offset = d[0].(int64)
		} else {
			if p.Number == 1 {
				offset = 0
			} else if prev, ok := declared[p.Number-1]; ok {
				offset = prev[0].(int64) + prev[1].(int64)
			} else {
				return nil, errValidation("partNumber", "Declare parts in order; the previous part is missing.")
			}
			end := offset + p.Size
			if p.Size <= 0 || p.Size > MaxPartSize || end > u.DeclaredSize {
				return nil, errValidation("size", "Part size is out of range.")
			}
			if p.Size < MinPartSize && end != u.DeclaredSize {
				return nil, errValidation("size", "Only the final part may be smaller than 5 MB.")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO media.upload_parts (upload_id, part_number, byte_offset, size, sha256) VALUES ($1,$2,$3,$4,$5)`,
				u.ID, p.Number, offset, p.Size, sum); err != nil {
				return nil, err
			}
			declared[p.Number] = [3]any{offset, p.Size, sum}
		}
		req, err := s.store.PresignUploadPart(ctx, u.Key, u.S3ID, p.Number, p.Size, sum, s.cfg.PartURLTTL)
		if err != nil {
			return nil, err
		}
		out = append(out, SignedPart{Number: p.Number, Offset: offset, Size: p.Size, PresignedRequest: req})
	}
	if _, err := tx.Exec(ctx, `UPDATE media.uploads SET updated_at = now() WHERE id = $1`, u.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.metrics.Add("media_parts_signed_total", int64(len(out)))
	return out, nil
}

func sortParts(p []PartRequest) {
	for i := 1; i < len(p); i++ {
		for j := i; j > 0 && p[j].Number < p[j-1].Number; j-- {
			p[j], p[j-1] = p[j-1], p[j]
		}
	}
}

// ---------- status (resume) ----------

type PartState struct {
	Number   int32 `json:"partNumber"`
	Offset   int64 `json:"offset"`
	Size     int64 `json:"size"`
	Uploaded bool  `json:"uploaded"`
}

type UploadStatus struct {
	UploadID      string      `json:"uploadId"`
	Kind          string      `json:"kind"`
	Status        string      `json:"status"`
	DeclaredSize  int64       `json:"declaredSize"`
	UploadedBytes int64       `json:"uploadedBytes"`
	Parts         []PartState `json:"parts"`
	ExpiresAt     time.Time   `json:"expiresAt"`
	Asset         *AssetState `json:"asset,omitempty"`
}

// Status is the resume primitive: S3's own part listing is the source of truth
// for which bytes landed, so a client that crashed, lost connectivity or
// switched networks continues exactly where storage says it stopped.
func (s *Service) Status(ctx context.Context, uploadID, token string) (UploadStatus, error) {
	u, err := s.authorizeUpload(ctx, s.db, uploadID, token, false)
	if err != nil {
		return UploadStatus{}, err
	}
	st := UploadStatus{UploadID: u.ID.String(), Kind: u.Kind, Status: u.Status, DeclaredSize: u.DeclaredSize, ExpiresAt: u.ExpiresAt, Parts: []PartState{}}
	if u.Status == "uploading" && s.now().After(u.ExpiresAt) {
		st.Status = "expired"
	}
	rows, err := s.db.Query(ctx, `SELECT part_number, byte_offset, size FROM media.upload_parts WHERE upload_id = $1 ORDER BY part_number`, u.ID)
	if err != nil {
		return UploadStatus{}, err
	}
	for rows.Next() {
		var p PartState
		if err := rows.Scan(&p.Number, &p.Offset, &p.Size); err != nil {
			rows.Close()
			return UploadStatus{}, err
		}
		st.Parts = append(st.Parts, p)
	}
	rows.Close()
	if u.Status == "uploading" {
		stored, err := s.store.ListParts(ctx, u.Key, u.S3ID)
		if err != nil && !errors.Is(err, ErrNoSuchUpload) {
			return UploadStatus{}, err
		}
		have := map[int32]int64{}
		for _, p := range stored {
			have[p.Number] = p.Size
		}
		for i := range st.Parts {
			if sz, ok := have[st.Parts[i].Number]; ok && sz == st.Parts[i].Size {
				st.Parts[i].Uploaded = true
				st.UploadedBytes += sz
			}
		}
	} else if u.Status == "completed" {
		for i := range st.Parts {
			st.Parts[i].Uploaded = true
		}
		st.UploadedBytes = u.DeclaredSize
		if u.AssetID != nil {
			a, err := s.assetState(ctx, *u.AssetID)
			if err != nil {
				return UploadStatus{}, err
			}
			if a.Status == "ready" && s.receipts != nil {
				var dur int64
				if a.DurationMs != nil {
					dur = *a.DurationMs
				}
				claims := grant.Claims{Subject: u.Owner.String(), Scope: grant.ScopeReceipt, AssetID: a.ID, Kind: a.Kind, Duration: dur}
				if a.visualCheck == "review" || a.visualCheck == "block" {
					claims.Review, claims.ReviewCategory, claims.ReviewReason = a.visualCheck, a.visualCategory, a.visualReason
				}
				a.Receipt, _, err = s.receipts.Issue(claims, 10*time.Minute)
				if err != nil {
					return UploadStatus{}, err
				}
			}
			st.Asset = &a
		}
	}
	return st, nil
}

// ---------- complete ----------

func (s *Service) Complete(ctx context.Context, uploadID, token string) (AssetState, error) {
	start := s.now()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return AssetState{}, err
	}
	defer tx.Rollback(ctx)
	u, err := s.authorizeUpload(ctx, tx, uploadID, token, true) // row lock serializes concurrent completes
	if err != nil {
		return AssetState{}, err
	}
	if u.Status == "completed" && u.AssetID != nil { // idempotent
		_ = tx.Rollback(ctx)
		return s.assetState(ctx, *u.AssetID)
	}
	if u.Status != "uploading" {
		return AssetState{}, errConflict("This upload can no longer be completed.", map[string]string{"status": u.Status})
	}
	if s.now().After(u.ExpiresAt) {
		return AssetState{}, errConflict("This upload session expired. Start the upload again.", map[string]string{"status": "expired"})
	}

	type dp struct {
		off, size int64
	}
	var layout []dp
	rows, err := tx.Query(ctx, `SELECT part_number, byte_offset, size FROM media.upload_parts WHERE upload_id = $1 ORDER BY part_number`, u.ID)
	if err != nil {
		return AssetState{}, err
	}
	for rows.Next() {
		var n int32
		var d dp
		if err := rows.Scan(&n, &d.off, &d.size); err != nil {
			rows.Close()
			return AssetState{}, err
		}
		if int(n) != len(layout)+1 {
			rows.Close()
			return AssetState{}, errConflict("Some parts were never declared.", nil)
		}
		layout = append(layout, d)
	}
	rows.Close()
	if len(layout) == 0 || layout[len(layout)-1].off+layout[len(layout)-1].size != u.DeclaredSize {
		return AssetState{}, errConflict("The upload does not cover the whole file yet.", nil)
	}

	stored, err := s.store.ListParts(ctx, u.Key, u.S3ID)
	alreadyAssembled := false
	if errors.Is(err, ErrNoSuchUpload) {
		// A previous attempt completed in storage but crashed before commit.
		size, exists, herr := s.store.Head(ctx, u.Key)
		if herr != nil || !exists || size != u.DeclaredSize {
			return AssetState{}, errConflict("The upload session is no longer available in storage.", nil)
		}
		alreadyAssembled = true
	} else if err != nil {
		return AssetState{}, err
	}
	if !alreadyAssembled {
		have := map[int32]StoredPart{}
		for _, p := range stored {
			have[p.Number] = p
		}
		var missing []int32
		final := make([]StoredPart, 0, len(layout))
		for i, d := range layout {
			p, ok := have[int32(i+1)]
			if !ok || p.Size != d.size {
				missing = append(missing, int32(i+1))
				continue
			}
			final = append(final, p)
		}
		if len(missing) > 0 {
			return AssetState{}, errConflict("Some parts have not finished uploading.", map[string]any{"missingParts": missing})
		}
		if err := s.store.CompleteMultipart(ctx, u.Key, u.S3ID, final); err != nil {
			if !errors.Is(err, ErrNoSuchUpload) {
				return AssetState{}, err
			}
			if size, exists, herr := s.store.Head(ctx, u.Key); herr != nil || !exists || size != u.DeclaredSize {
				return AssetState{}, errConflict("The upload session is no longer available in storage.", nil)
			}
		}
	}

	assetID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO media.assets (id, owner_id, kind, source_key, source_size) VALUES ($1,$2,$3,$4,$5)`,
		assetID, u.Owner, u.Kind, u.Key, u.DeclaredSize); err != nil {
		return AssetState{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media.jobs (kind, asset_id) VALUES ('process', $1)`, assetID); err != nil {
		return AssetState{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE media.uploads SET status = 'completed', asset_id = $2, completed_at = now(), updated_at = now() WHERE id = $1`, u.ID, assetID); err != nil {
		return AssetState{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AssetState{}, err
	}
	// Wake idle workers immediately instead of waiting for their poll interval.
	_, _ = s.db.Exec(ctx, `SELECT pg_notify('media_jobs', '')`)
	s.metrics.Inc("media_uploads_completed_total", "kind", u.Kind)
	s.metrics.Add("media_upload_bytes_total", u.DeclaredSize, "kind", u.Kind)
	s.metrics.Observe("media_upload_complete_seconds", s.now().Sub(start).Seconds())
	s.audit(ctx, u.Owner.String(), "upload.complete", assetID.String(), "completed", u.Kind)
	return AssetState{ID: assetID.String(), Kind: u.Kind, Status: "processing"}, nil
}

// ---------- abort ----------

func (s *Service) Abort(ctx context.Context, uploadID, token string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	u, err := s.authorizeUpload(ctx, tx, uploadID, token, true)
	if err != nil {
		return err
	}
	if u.Status == "aborted" {
		return nil
	}
	if u.Status != "uploading" {
		return errConflict("A completed upload cannot be cancelled.", map[string]string{"status": u.Status})
	}
	if _, err := tx.Exec(ctx, `UPDATE media.uploads SET status = 'aborted', updated_at = now() WHERE id = $1`, u.ID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if err := s.store.AbortMultipart(ctx, u.Key, u.S3ID); err != nil {
		s.log.Warn("abort multipart failed; janitor will retry", "upload_id", u.ID)
	}
	s.metrics.Inc("media_uploads_aborted_total", "kind", u.Kind)
	s.audit(ctx, u.Owner.String(), "upload.abort", u.ID.String(), "completed", "")
	return nil
}

// ---------- assets ----------

type AssetState struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	DurationMs  *int64 `json:"durationMs,omitempty"`
	Width       *int   `json:"width,omitempty"`
	Height      *int   `json:"height,omitempty"`
	FailureCode string `json:"failureCode,omitempty"`
	// Receipt proves to the core API that the uploader owns this processed
	// asset; present only when status is "ready". Valid for 10 minutes and
	// re-issued on every status call.
	Receipt string `json:"receipt,omitempty"`

	// The visual check's outcome. Not sent to clients: it reaches the core API signed,
	// inside the receipt.
	visualCheck, visualCategory, visualReason string
}

func (s *Service) assetState(ctx context.Context, id uuid.UUID) (AssetState, error) {
	var a AssetState
	var fc *string
	err := s.db.QueryRow(ctx, `SELECT id::text, kind, status, duration_ms, width, height, failure_code,
		COALESCE(visual_check, ''), COALESCE(visual_category, ''), COALESCE(visual_reason, '') FROM media.assets WHERE id = $1`, id).
		Scan(&a.ID, &a.Kind, &a.Status, &a.DurationMs, &a.Width, &a.Height, &fc, &a.visualCheck, &a.visualCategory, &a.visualReason)
	if fc != nil {
		a.FailureCode = *fc
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return a, errNotFound
	}
	return a, err
}

func (s *Service) audit(ctx context.Context, actor, action, target, outcome, detail string) {
	var actorID, targetID any
	if a, err := uuid.Parse(actor); err == nil {
		actorID = a
	}
	if t, err := uuid.Parse(target); err == nil {
		targetID = t
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO media.audit_events (actor_id, action, target_id, outcome, detail) VALUES ($1,$2,$3,$4,$5)`,
		actorID, action, targetID, outcome, detail); err != nil {
		s.log.Warn("audit write failed", "action", action)
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}
