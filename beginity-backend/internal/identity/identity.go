// Package identity implements passwordless email sign-in and device sessions.
//
// Product decision (from the mobile app, the canonical reference): users sign
// up and sign in with an emailed one-time code; there are no passwords.
//
// Security properties:
//   - Codes: 6 digits from crypto/rand, stored as HMAC-SHA256 (server pepper),
//     10-minute expiry, single use, max 5 wrong attempts, newest code only.
//   - No account enumeration: starting sign-in always returns the same answer.
//   - Sessions: opaque access (15 min) and refresh (30 days) secrets; only
//     SHA-256 hashes are stored. Every refresh rotates both secrets. Presenting
//     an already-rotated refresh token revokes the whole session family
//     (stolen-token reuse detection).
//   - Per-email and per-IP rate limits in Redis.
//   - Biometric sign-in (see biometric.go): the device holds an Ed25519 key
//     unlocked by Face ID or a fingerprint and signs a one-time challenge.
//     The server stores only the public key.
package identity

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
	"math/big"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	AccessTTL    = 15 * time.Minute
	RefreshTTL   = 30 * 24 * time.Hour
	ChallengeTTL = 10 * time.Minute
	// RefreshReuseGrace is how long a just-rotated refresh token is still accepted, for a
	// device that never received the reply to its refresh.
	RefreshReuseGrace = 60 * time.Second
	MaxCodeAttempt    = 5
	// VerifyPerIPLimit is how many codes one address may try in 15 minutes, across all emails.
	// Generous enough for an office or campus behind one address.
	VerifyPerIPLimit = 60
)

// Error kinds match the clients' AppFailureKind.
type Error struct {
	Kind        string
	Message     string
	FieldErrors map[string]string
}

func (e *Error) Error() string { return e.Kind + ": " + e.Message }

var (
	ErrUnauthorized = &Error{Kind: "unauthorized", Message: "Your session has ended. Sign in again."}
	// ErrUnavailable means the session store could not be asked, which says nothing about
	// the token. Callers must not treat it as a sign-out.
	ErrUnavailable = errors.New("identity: session store unavailable")
	errBadCode     = &Error{Kind: "validation", Message: "That code is incorrect or expired.", FieldErrors: map[string]string{"code": "That code is incorrect or expired. Request a new one if needed."}}
)

func errRate() *Error {
	return &Error{Kind: "rateLimited", Message: "Too many attempts. Wait a few minutes and try again."}
}

type Mailer interface {
	SendSignInCode(ctx context.Context, email, code string, newUser bool) error
}

type Limiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error)
}

type Service struct {
	DB      *pgxpool.Pool
	Mailer  Mailer
	Limiter Limiter
	Pepper  []byte // HMAC key for codes, emails and IPs (≥32 bytes, from a secret store)
	Log     *slog.Logger
	Now     func() time.Time
}

type Principal struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
}

type Tokens struct {
	AccessToken      string
	RefreshToken     string
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
	SessionID        uuid.UUID
	UserID           uuid.UUID
	IsNewUser        bool
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) mac(parts ...string) []byte {
	m := hmac.New(sha256.New, s.Pepper)
	for _, p := range parts {
		m.Write([]byte(p))
		m.Write([]byte{0})
	}
	return m.Sum(nil)
}

func NormalizeEmail(raw string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(raw))
	addr, err := mail.ParseAddress(e)
	if err != nil || addr.Address != e || len(e) > 254 || !strings.Contains(e[strings.LastIndexByte(e, '@'):], ".") {
		return "", &Error{Kind: "validation", Message: "Enter a valid email address.", FieldErrors: map[string]string{"email": "Enter a valid email address."}}
	}
	return e, nil
}

func (s *Service) limit(ctx context.Context, key string, n int, window time.Duration) error {
	ok, _, err := s.Limiter.Allow(ctx, key, n, window)
	if err != nil {
		return err
	}
	if !ok {
		return errRate()
	}
	return nil
}

// StartEmailSignIn sends a one-time code. intent is "sign_in" or "sign_up";
// the response never reveals whether the email has an account.
func (s *Service) StartEmailSignIn(ctx context.Context, rawEmail, displayName, intent, clientIP string) error {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return err
	}
	if intent != "sign_in" && intent != "sign_up" {
		return &Error{Kind: "validation", Message: "Unknown sign-in intent."}
	}
	displayName = strings.TrimSpace(displayName)
	if intent == "sign_up" && (len([]rune(displayName)) < 2 || len([]rune(displayName)) > 60) {
		return &Error{Kind: "validation", Message: "Enter your name.", FieldErrors: map[string]string{"name": "Use 2 to 60 characters."}}
	}
	dest := s.mac("email", email)
	ipHash := s.mac("ip", clientIP)
	if err := s.limit(ctx, "auth:start:email:"+base64.RawURLEncoding.EncodeToString(dest[:12]), 5, 15*time.Minute); err != nil {
		return err
	}
	if err := s.limit(ctx, "auth:start:ip:"+base64.RawURLEncoding.EncodeToString(ipHash[:12]), 30, 15*time.Minute); err != nil {
		return err
	}
	var userID *uuid.UUID
	var status string
	err = s.DB.QueryRow(ctx, `SELECT id, account_status FROM users WHERE lower(email) = $1 AND deleted_at IS NULL`, email).Scan(&userID, &status)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if status == "suspended" {
		return nil // same response; suspended accounts silently receive nothing
	}
	code, err := sixDigits()
	if err != nil {
		return err
	}
	id := uuid.New()
	var name *string
	if userID == nil && displayName != "" {
		name = &displayName
	}
	purpose := "sign_in"
	if userID == nil {
		purpose = "sign_up"
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Only the newest code is valid: older outstanding codes are consumed.
	if _, err := tx.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now() WHERE destination_hash = $1 AND consumed_at IS NULL`, dest); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_challenges (id, user_id, destination_hash, purpose, secret_hash, expires_at, display_name, requester_ip_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, id, userID, dest, purpose, s.mac("code", id.String(), code), s.now().Add(ChallengeTTL), name, ipHash); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if err := s.Mailer.SendSignInCode(ctx, email, code, userID == nil); err != nil {
		s.Log.Error("sign-in email failed", "challenge_id", id)
		return &Error{Kind: "server", Message: "We couldn't send the code. Try again shortly."}
	}
	return nil
}

func sixDigits() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// VerifyEmailCode exchanges a correct code for a new device session,
// creating and activating the account on first verification.
func (s *Service) VerifyEmailCode(ctx context.Context, rawEmail, code, deviceLabel, clientIP string) (Tokens, error) {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return Tokens{}, err
	}
	code = strings.TrimSpace(code)
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return Tokens{}, errBadCode
	}
	dest := s.mac("email", email)
	// Per address first, so one machine guessing codes for many emails is stopped before it
	// uses up those members' own attempts.
	ipHash := s.mac("ip", clientIP)
	if err := s.limit(ctx, "auth:verify:ip:"+base64.RawURLEncoding.EncodeToString(ipHash[:12]), VerifyPerIPLimit, 15*time.Minute); err != nil {
		return Tokens{}, err
	}
	if err := s.limit(ctx, "auth:verify:email:"+base64.RawURLEncoding.EncodeToString(dest[:12]), 10, 15*time.Minute); err != nil {
		return Tokens{}, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Tokens{}, err
	}
	defer tx.Rollback(ctx)
	var chID uuid.UUID
	var secret []byte
	var attempts int
	var expires time.Time
	var userID *uuid.UUID
	var name *string
	err = tx.QueryRow(ctx, `SELECT id, secret_hash, failed_attempts, expires_at, user_id, display_name FROM auth_challenges
		WHERE destination_hash = $1 AND consumed_at IS NULL ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, dest).
		Scan(&chID, &secret, &attempts, &expires, &userID, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tokens{}, errBadCode
	}
	if err != nil {
		return Tokens{}, err
	}
	if s.now().After(expires) || attempts >= MaxCodeAttempt {
		_, _ = tx.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now() WHERE id = $1`, chID)
		_ = tx.Commit(ctx)
		return Tokens{}, errBadCode
	}
	if subtle.ConstantTimeCompare(s.mac("code", chID.String(), code), secret) != 1 {
		attempts++
		if attempts >= MaxCodeAttempt {
			_, err = tx.Exec(ctx, `UPDATE auth_challenges SET failed_attempts = $2, consumed_at = now() WHERE id = $1`, chID, attempts)
		} else {
			_, err = tx.Exec(ctx, `UPDATE auth_challenges SET failed_attempts = $2 WHERE id = $1`, chID, attempts)
		}
		if err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil {
			return Tokens{}, err
		}
		s.audit(ctx, nil, "auth.verify", chID.String(), "denied")
		return Tokens{}, errBadCode
	}
	if _, err := tx.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now() WHERE id = $1`, chID); err != nil {
		return Tokens{}, err
	}
	isNew := false
	if userID == nil {
		// Race-safe create: another verification for the same email may have won.
		err = tx.QueryRow(ctx, `INSERT INTO users (email, email_verified_at, account_status) VALUES ($1, now(), 'active')
			ON CONFLICT ((lower(email))) WHERE deleted_at IS NULL DO UPDATE SET updated_at = now() RETURNING id, (xmax = 0)`, email).Scan(&userID, &isNew)
		if err != nil {
			return Tokens{}, err
		}
	} else {
		if _, err := tx.Exec(ctx, `UPDATE users SET email_verified_at = COALESCE(email_verified_at, now()), account_status = CASE WHEN account_status = 'pending' THEN 'active' ELSE account_status END, updated_at = now() WHERE id = $1`, userID); err != nil {
			return Tokens{}, err
		}
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT account_status FROM users WHERE id = $1`, userID).Scan(&status); err != nil {
		return Tokens{}, err
	}
	if status != "active" {
		return Tokens{}, ErrUnauthorized
	}
	t, err := s.issue(ctx, tx, *userID, uuid.New(), deviceLabel, nil)
	if err != nil {
		return Tokens{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Tokens{}, err
	}
	t.IsNewUser = isNew
	s.audit(ctx, userID, "auth.sign_in", t.SessionID.String(), "completed")
	return t, nil
}

func secret(prefix string) (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	tok := prefix + base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(tok))
	return tok, h[:], nil
}

func (s *Service) issue(ctx context.Context, tx pgx.Tx, user, family uuid.UUID, device string, rotatedFrom *uuid.UUID) (Tokens, error) {
	access, ah, err := secret("bga1.")
	if err != nil {
		return Tokens{}, err
	}
	refresh, rh, err := secret("bgr1.")
	if err != nil {
		return Tokens{}, err
	}
	now := s.now()
	t := Tokens{AccessToken: access, RefreshToken: refresh, AccessExpiresAt: now.Add(AccessTTL), RefreshExpiresAt: now.Add(RefreshTTL), UserID: user}
	device = strings.TrimSpace(device)
	if len(device) > 80 {
		device = device[:80]
	}
	err = tx.QueryRow(ctx, `INSERT INTO sessions (user_id, access_secret_hash, refresh_secret_hash, access_expires_at, refresh_expires_at, rotated_from_id, family_id, device_label)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, user, ah, rh, t.AccessExpiresAt, t.RefreshExpiresAt, rotatedFrom, family, device).Scan(&t.SessionID)
	return t, err
}

// Refresh rotates a session. A refresh token that was already rotated means
// two parties hold it: the whole family is revoked and both must sign in again.
func (s *Service) Refresh(ctx context.Context, refreshToken, clientIP string) (Tokens, error) {
	if !strings.HasPrefix(refreshToken, "bgr1.") || len(refreshToken) > 64 {
		return Tokens{}, ErrUnauthorized
	}
	ipHash := s.mac("ip", clientIP)
	if err := s.limit(ctx, "auth:refresh:ip:"+base64.RawURLEncoding.EncodeToString(ipHash[:12]), 120, time.Minute); err != nil {
		return Tokens{}, err
	}
	h := sha256.Sum256([]byte(refreshToken))
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Tokens{}, err
	}
	defer tx.Rollback(ctx)
	var id, user, family uuid.UUID
	var revoked *time.Time
	var reason *string
	var expires time.Time
	var device string
	err = tx.QueryRow(ctx, `SELECT s.id, s.user_id, s.family_id, s.revoked_at, s.revoked_reason, s.refresh_expires_at, s.device_label
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.refresh_secret_hash = $1 AND u.account_status = 'active' FOR UPDATE OF s`, h[:]).Scan(&id, &user, &family, &revoked, &reason, &expires, &device)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tokens{}, ErrUnauthorized
	}
	if err != nil {
		return Tokens{}, err
	}
	if revoked != nil {
		if reason != nil && *reason == "rotated" && s.now().Sub(*revoked) <= RefreshReuseGrace && !s.now().After(expires) {
			// The reply to the refresh that rotated this token may never have reached the
			// device (dropped connection, app closed mid-request), or two requests raced.
			// For a short while the previous token is honoured again: whatever replaced it
			// is retired and a fresh pair is issued, so the device stays signed in and
			// only one live session remains. After the window this is treated as theft.
			// (The replaced session is marked 'expired': the reasons the table allows have no
			// closer word, and a later use of its tokens must not count as reuse.)
			if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'expired' WHERE rotated_from_id = $1 AND revoked_at IS NULL`, id); err != nil {
				return Tokens{}, err
			}
			t, err := s.issue(ctx, tx, user, family, device, &id)
			if err != nil {
				return Tokens{}, err
			}
			return t, tx.Commit(ctx)
		}
		if reason != nil && *reason == "rotated" {
			if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'refresh_reuse' WHERE family_id = $1 AND revoked_at IS NULL`, family); err != nil {
				return Tokens{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				return Tokens{}, err
			}
			s.audit(ctx, &user, "auth.refresh_reuse", family.String(), "denied")
		}
		return Tokens{}, ErrUnauthorized
	}
	if s.now().After(expires) {
		return Tokens{}, ErrUnauthorized
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'rotated' WHERE id = $1`, id); err != nil {
		return Tokens{}, err
	}
	t, err := s.issue(ctx, tx, user, family, device, &id)
	if err != nil {
		return Tokens{}, err
	}
	return t, tx.Commit(ctx)
}

// Authenticate resolves a bearer access token to a principal.
func (s *Service) Authenticate(ctx context.Context, accessToken string) (Principal, error) {
	if !strings.HasPrefix(accessToken, "bga1.") || len(accessToken) > 64 {
		return Principal{}, ErrUnauthorized
	}
	h := sha256.Sum256([]byte(accessToken))
	var p Principal
	var lastSeen time.Time
	err := s.DB.QueryRow(ctx, `SELECT s.id, s.user_id, s.last_seen_at FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.access_secret_hash = $1 AND s.revoked_at IS NULL AND s.access_expires_at > now()
		  AND u.account_status = 'active' AND u.deleted_at IS NULL`, h[:]).Scan(&p.SessionID, &p.UserID, &lastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthorized
	}
	if err != nil {
		// A database hiccup is not an expired session: saying "unauthorized" here would
		// make every client throw away a perfectly good sign-in.
		return Principal{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if s.now().Sub(lastSeen) > time.Minute {
		_, _ = s.DB.Exec(ctx, `UPDATE sessions SET last_seen_at = now() WHERE id = $1`, p.SessionID)
	}
	return p, nil
}

type DeviceSession struct {
	ID          uuid.UUID
	DeviceLabel string
	CreatedAt   time.Time
	LastSeenAt  time.Time
	Current     bool
}

// Sessions lists active device sessions (one row per family: the live head).
func (s *Service) Sessions(ctx context.Context, p Principal) ([]DeviceSession, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, device_label, created_at, last_seen_at FROM sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND refresh_expires_at > now() ORDER BY last_seen_at DESC LIMIT 50`, p.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceSession
	for rows.Next() {
		var d DeviceSession
		if err := rows.Scan(&d.ID, &d.DeviceLabel, &d.CreatedAt, &d.LastSeenAt); err != nil {
			return nil, err
		}
		d.Current = d.ID == p.SessionID
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Service) SignOut(ctx context.Context, p Principal) error {
	_, err := s.DB.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'signed_out' WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, p.SessionID, p.UserID)
	s.audit(ctx, &p.UserID, "auth.sign_out", p.SessionID.String(), "completed")
	return err
}

func (s *Service) SignOutEverywhere(ctx context.Context, p Principal) (int64, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'signed_out_everywhere' WHERE user_id = $1 AND revoked_at IS NULL`, p.UserID)
	if err != nil {
		return 0, err
	}
	// A biometric key would just open a new session, so it ends here too.
	if _, err := s.DB.Exec(ctx, `UPDATE biometric_devices SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, p.UserID); err != nil {
		return 0, err
	}
	s.audit(ctx, &p.UserID, "auth.sign_out_everywhere", p.UserID.String(), "completed")
	return tag.RowsAffected(), nil
}

// RevokeSession revokes one of the caller's own sessions (object-level check:
// another user's session id behaves exactly like an unknown id).
func (s *Service) RevokeSession(ctx context.Context, p Principal, id uuid.UUID) (bool, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'revoked_by_user' WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, id, p.UserID)
	if err != nil {
		return false, err
	}
	s.audit(ctx, &p.UserID, "auth.revoke_session", id.String(), map[bool]string{true: "completed", false: "denied"}[tag.RowsAffected() == 1])
	return tag.RowsAffected() == 1, nil
}

func (s *Service) audit(ctx context.Context, actor *uuid.UUID, action, target, outcome string) {
	_, err := s.DB.Exec(ctx, `INSERT INTO audit_events (actor_user_id, request_id, action, target_type, target_id, outcome) VALUES ($1, $2, $3, 'auth', $4, $5)`,
		actor, requestID(ctx), action, target, outcome)
	if err != nil {
		s.Log.Warn("audit write failed", "action", action)
	}
}

type requestIDKey struct{}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func requestID(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey{}).(string); ok && v != "" {
		return v
	}
	return "-"
}
