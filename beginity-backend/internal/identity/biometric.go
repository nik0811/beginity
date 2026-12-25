package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	biometricChallengeTTL = 2 * time.Minute
	maxBiometricDevices   = 8
)

// BiometricMessage is the exact UTF-8 string a device signs:
//
//	beginity.biometric.v1\n<device uuid>\n<challenge>
//
// challenge is the unpadded base64url string issued by StartBiometricLogin,
// not the decoded bytes.
func BiometricMessage(deviceID uuid.UUID, challenge string) []byte {
	return []byte("beginity.biometric.v1\n" + deviceID.String() + "\n" + challenge)
}

// VerifyBiometricSignature reports whether signature is a valid Ed25519
// signature of BiometricMessage by publicKey.
func VerifyBiometricSignature(publicKey []byte, deviceID uuid.UUID, challenge string, signature []byte) bool {
	if len(publicKey) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(publicKey, BiometricMessage(deviceID, challenge), signature)
}

var (
	errBiometric        = &Error{Kind: "unauthorized", Message: "This device isn't set up for biometric sign-in. Use your email instead."}
	errBiometricExpired = &Error{Kind: "validation", Message: "That sign-in expired. Try again."}
)

type BiometricDevice struct {
	ID          uuid.UUID
	DeviceLabel string
	CreatedAt   time.Time
}

type BiometricChallenge struct {
	ID        uuid.UUID
	Challenge string
	ExpiresAt time.Time
}

func decodeRaw(raw string, size int) ([]byte, bool) {
	raw = strings.TrimSpace(raw)
	b, err := base64.RawURLEncoding.DecodeString(raw)
	return b, err == nil && len(b) == size
}

// RegisterBiometricDevice stores an Ed25519 public key for the signed-in user.
// Registering the same key again returns the existing device.
func (s *Service) RegisterBiometricDevice(ctx context.Context, p Principal, publicKeyB64, deviceLabel string) (BiometricDevice, error) {
	pub, ok := decodeRaw(publicKeyB64, ed25519.PublicKeySize)
	if !ok || subtle.ConstantTimeCompare(pub, make([]byte, ed25519.PublicKeySize)) == 1 {
		return BiometricDevice{}, &Error{Kind: "validation", Message: "This device could not be registered.", FieldErrors: map[string]string{"publicKey": "The biometric key was not valid."}}
	}
	if err := s.limit(ctx, "auth:bio:reg:"+p.UserID.String(), 10, time.Hour); err != nil {
		return BiometricDevice{}, err
	}
	deviceLabel = strings.TrimSpace(deviceLabel)
	if len(deviceLabel) > 80 {
		deviceLabel = deviceLabel[:80]
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return BiometricDevice{}, err
	}
	defer tx.Rollback(ctx)
	var existingID uuid.UUID
	var owner uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id, user_id FROM biometric_devices WHERE public_key = $1 AND revoked_at IS NULL`, pub).Scan(&existingID, &owner)
	if err == nil {
		if owner != p.UserID {
			return BiometricDevice{}, errBiometric
		}
		var d BiometricDevice
		err = tx.QueryRow(ctx, `UPDATE biometric_devices SET device_label = $2 WHERE id = $1 RETURNING id, device_label, created_at`, existingID, deviceLabel).Scan(&d.ID, &d.DeviceLabel, &d.CreatedAt)
		if err != nil {
			return BiometricDevice{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return BiometricDevice{}, err
		}
		return d, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return BiometricDevice{}, err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM biometric_devices WHERE user_id = $1 AND revoked_at IS NULL`, p.UserID).Scan(&n); err != nil {
		return BiometricDevice{}, err
	}
	if n >= maxBiometricDevices {
		return BiometricDevice{}, &Error{Kind: "validation", Message: "Too many devices are set up for biometric sign-in. Remove one and try again."}
	}
	var d BiometricDevice
	err = tx.QueryRow(ctx, `INSERT INTO biometric_devices (user_id, public_key, device_label) VALUES ($1, $2, $3) RETURNING id, device_label, created_at`, p.UserID, pub, deviceLabel).Scan(&d.ID, &d.DeviceLabel, &d.CreatedAt)
	if err != nil {
		return BiometricDevice{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BiometricDevice{}, err
	}
	s.audit(ctx, &p.UserID, "auth.biometric_register", d.ID.String(), "completed")
	return d, nil
}

// RevokeBiometricDevice stops biometric sign-in for one of the caller's devices.
// Another user's device id behaves like an unknown id.
func (s *Service) RevokeBiometricDevice(ctx context.Context, p Principal, id uuid.UUID) (bool, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE biometric_devices SET revoked_at = now() WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, id, p.UserID)
	if err != nil {
		return false, err
	}
	ok := tag.RowsAffected() == 1
	s.audit(ctx, &p.UserID, "auth.biometric_revoke", id.String(), map[bool]string{true: "completed", false: "denied"}[ok])
	return ok, nil
}

// StartBiometricLogin issues a single-use challenge for an active device.
func (s *Service) StartBiometricLogin(ctx context.Context, deviceID uuid.UUID, clientIP string) (BiometricChallenge, error) {
	ipHash := s.mac("ip", clientIP)
	if err := s.limit(ctx, "auth:bio:start:ip:"+base64.RawURLEncoding.EncodeToString(ipHash[:12]), 30, 15*time.Minute); err != nil {
		return BiometricChallenge{}, err
	}
	if err := s.limit(ctx, "auth:bio:start:dev:"+deviceID.String(), 10, 15*time.Minute); err != nil {
		return BiometricChallenge{}, err
	}
	var user uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT d.user_id FROM biometric_devices d JOIN users u ON u.id = d.user_id
		WHERE d.id = $1 AND d.revoked_at IS NULL AND u.account_status = 'active' AND u.deleted_at IS NULL`, deviceID).Scan(&user)
	if err != nil {
		return BiometricChallenge{}, errBiometric
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return BiometricChallenge{}, err
	}
	challenge := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(challenge))
	expires := s.now().Add(biometricChallengeTTL)
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return BiometricChallenge{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE biometric_challenges SET consumed_at = now() WHERE device_id = $1 AND consumed_at IS NULL`, deviceID); err != nil {
		return BiometricChallenge{}, err
	}
	var id uuid.UUID
	err = tx.QueryRow(ctx, `INSERT INTO biometric_challenges (device_id, challenge_hash, expires_at) VALUES ($1, $2, $3) RETURNING id`, deviceID, sum[:], expires).Scan(&id)
	if err != nil {
		return BiometricChallenge{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BiometricChallenge{}, err
	}
	return BiometricChallenge{ID: id, Challenge: challenge, ExpiresAt: expires}, nil
}

// CompleteBiometricLogin checks the signature and opens a normal device session.
func (s *Service) CompleteBiometricLogin(ctx context.Context, deviceID, challengeID uuid.UUID, challenge, signatureB64, clientIP string) (Tokens, error) {
	ipHash := s.mac("ip", clientIP)
	if err := s.limit(ctx, "auth:bio:finish:ip:"+base64.RawURLEncoding.EncodeToString(ipHash[:12]), 30, 15*time.Minute); err != nil {
		return Tokens{}, err
	}
	sig, ok := decodeRaw(signatureB64, ed25519.SignatureSize)
	if !ok {
		return Tokens{}, errBiometric
	}
	sum := sha256.Sum256([]byte(challenge))
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Tokens{}, err
	}
	defer tx.Rollback(ctx)
	var user uuid.UUID
	var pub []byte
	var label string
	err = tx.QueryRow(ctx, `SELECT d.user_id, d.public_key, d.device_label FROM biometric_devices d
		JOIN users u ON u.id = d.user_id
		WHERE d.id = $1 AND d.revoked_at IS NULL AND u.account_status = 'active' AND u.deleted_at IS NULL
		FOR UPDATE OF d`, deviceID).Scan(&user, &pub, &label)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tokens{}, errBiometric
	}
	if err != nil {
		return Tokens{}, err
	}
	var hash []byte
	var expires time.Time
	var consumed *time.Time
	err = tx.QueryRow(ctx, `SELECT challenge_hash, expires_at, consumed_at FROM biometric_challenges
		WHERE id = $1 AND device_id = $2 FOR UPDATE`, challengeID, deviceID).Scan(&hash, &expires, &consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tokens{}, errBiometric
	}
	if err != nil {
		return Tokens{}, err
	}
	if consumed != nil || s.now().After(expires) {
		return Tokens{}, errBiometricExpired
	}
	matched := subtle.ConstantTimeCompare(hash, sum[:]) == 1 && VerifyBiometricSignature(pub, deviceID, challenge, sig)
	if _, err := tx.Exec(ctx, `UPDATE biometric_challenges SET consumed_at = $2 WHERE id = $1`, challengeID, s.now()); err != nil {
		return Tokens{}, err
	}
	if !matched {
		if err := tx.Commit(ctx); err != nil {
			return Tokens{}, err
		}
		s.audit(ctx, &user, "auth.biometric_login", deviceID.String(), "denied")
		return Tokens{}, errBiometric
	}
	t, err := s.issue(ctx, tx, user, uuid.New(), label, nil)
	if err != nil {
		return Tokens{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE biometric_devices SET last_used_at = $2 WHERE id = $1`, deviceID, s.now()); err != nil {
		return Tokens{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Tokens{}, err
	}
	s.audit(ctx, &user, "auth.biometric_login", t.SessionID.String(), "completed")
	return t, nil
}
