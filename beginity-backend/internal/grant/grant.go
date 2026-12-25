// Package grant implements the only contract between the core API and the
// independently deployed media service: short-lived, Ed25519-signed grants.
//
// The core API decides *whether* a user may upload a kind of media or play a
// specific asset (it owns identity, relationships, groups, and visibility). The
// media service never reads core tables; it verifies the grant signature,
// audience, scope and expiry, and then acts only within that scope.
//
// Token format: "bgg1." + base64url(JSON claims) + "." + base64url(signature)
// where the signature covers the literal "bgg1." + payload segment.
package grant

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	prefix   = "bgg1."
	Issuer   = "beginity-core"
	Audience = "beginity-media"

	ScopeUpload  = "upload"
	ScopePlay    = "play"
	ScopeManage  = "manage"
	ScopeReceipt = "receipt" // media → core: proof that sub owns a processed asset

	// Receipts flow in the opposite direction (media service signs, core verifies).
	ReceiptIssuer   = "beginity-media"
	ReceiptAudience = "beginity-core"

	// MaxLifetime bounds how long any grant may be valid. Grants are exchanged
	// immediately for a media-service session, so a long lifetime is never needed.
	MaxLifetime = 15 * time.Minute
	clockSkew   = 30 * time.Second
	maxTokenLen = 2048
)

var (
	ErrMalformed = errors.New("grant malformed")
	ErrSignature = errors.New("grant signature invalid")
	ErrExpired   = errors.New("grant expired")
	ErrClaims    = errors.New("grant claims invalid")
)

// Claims are deliberately small and explicit. Unknown fields are rejected.
type Claims struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Subject  string `json:"sub"`           // authenticated user id (UUID)
	Scope    string `json:"scp"`           // upload | play | manage
	Kind     string `json:"knd,omitempty"` // media kind for uploads
	AssetID  string `json:"ast,omitempty"` // asset for play/manage
	MaxBytes int64  `json:"max,omitempty"` // upload size ceiling decided by core
	Duration int64  `json:"dur,omitempty"` // receipts: processed duration in ms
	// Receipts only: what the visual check made of the picture or video when it did not
	// simply pass it. "review": unsure, staff decide. "block": clearly against the rules.
	// A short category and reason go with it for staff and the uploader. Empty means the
	// check passed the upload or is switched off. The core API acts on this; the media
	// service only reports it.
	Review         string `json:"rvw,omitempty"`
	ReviewCategory string `json:"rvc,omitempty"`
	ReviewReason   string `json:"rvr,omitempty"`
	IssuedAt       int64  `json:"iat"`
	ExpiresAt      int64  `json:"exp"`
	ID             string `json:"jti"`
	KeyID          string `json:"kid"`
}

type Signer struct {
	keyID         string
	key           ed25519.PrivateKey
	now           func() time.Time
	issuer, aud   string
	deterministic bool
}

func NewSigner(keyID string, key ed25519.PrivateKey) (*Signer, error) {
	return NewSignerFor(keyID, key, Issuer, Audience)
}

// NewSignerFor creates a signer for another direction (e.g. media receipts).
func NewSignerFor(keyID string, key ed25519.PrivateKey, issuer, audience string) (*Signer, error) {
	if keyID == "" || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("grant signer requires a key id and an Ed25519 private key")
	}
	return &Signer{keyID: keyID, key: key, now: time.Now, issuer: issuer, aud: audience}, nil
}

// IssueWindowed issues a play grant whose bytes are identical for every call
// within the same window, so image URLs stay cacheable by browsers and CDNs.
// The grant is valid from the window start until window end + window.
// WithClock returns a copy of the signer that reads the time from now. For tests that need
// a token issued in the past.
func (s *Signer) WithClock(now func() time.Time) *Signer {
	c := *s
	c.now = now
	return &c
}

func (s *Signer) IssueWindowed(c Claims, window time.Duration) (string, Claims, error) {
	if window <= 0 || 2*window > MaxLifetime {
		return "", Claims{}, errors.New("window too large")
	}
	start := s.now().Truncate(window)
	c.Issuer, c.Audience, c.KeyID = s.issuer, s.aud, s.keyID
	c.IssuedAt, c.ExpiresAt = start.Unix(), start.Add(2*window).Unix()
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%d", c.Subject, c.Scope, c.AssetID, c.Kind, c.IssuedAt)))
	c.ID = hex.EncodeToString(h[:16])
	return s.sign(c)
}

func (s *Signer) sign(c Claims) (string, Claims, error) {
	if err := c.validateShape(); err != nil {
		return "", Claims{}, err
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", Claims{}, err
	}
	payload := prefix + base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(s.key, []byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig), c, nil
}

// Issue signs claims. Issuer, audience, issued-at, key id and token id are set here.
func (s *Signer) Issue(c Claims, ttl time.Duration) (string, Claims, error) {
	if ttl <= 0 || ttl > MaxLifetime {
		return "", Claims{}, fmt.Errorf("grant ttl must be within (0, %s]", MaxLifetime)
	}
	now := s.now()
	var jti [16]byte
	if _, err := rand.Read(jti[:]); err != nil {
		return "", Claims{}, err
	}
	c.Issuer, c.Audience, c.KeyID = s.issuer, s.aud, s.keyID
	c.IssuedAt, c.ExpiresAt, c.ID = now.Unix(), now.Add(ttl).Unix(), hex.EncodeToString(jti[:])
	return s.sign(c)
}

// Verifier supports several public keys so signing keys can be rotated
// without downtime: publish the new key, switch the signer, retire the old key
// after MaxLifetime.
type Verifier struct {
	keys        map[string]ed25519.PublicKey
	now         func() time.Time
	issuer, aud string
}

func NewVerifier(keys map[string]ed25519.PublicKey) (*Verifier, error) {
	return NewVerifierFor(keys, Issuer, Audience)
}

func NewVerifierFor(keys map[string]ed25519.PublicKey, issuer, audience string) (*Verifier, error) {
	if len(keys) == 0 {
		return nil, errors.New("grant verifier requires at least one public key")
	}
	for id, k := range keys {
		if id == "" || len(k) != ed25519.PublicKeySize {
			return nil, errors.New("grant verifier key is invalid")
		}
	}
	return &Verifier{keys: keys, now: time.Now, issuer: issuer, aud: audience}, nil
}

func (v *Verifier) Verify(token string) (Claims, error) { return v.verify(token, false) }

// VerifyExpired is Verify for a token whose lifetime may be over: the signature, issuer,
// audience and shape are checked exactly the same, only the expiry is not. It exists for
// one case, a receipt kept with a moderation case and used when staff approve it later.
// Callers must have their own reason to trust the moment (here: a staff decision).
func (v *Verifier) VerifyExpired(token string) (Claims, error) { return v.verify(token, true) }

func (v *Verifier) verify(token string, allowExpired bool) (Claims, error) {
	if len(token) > maxTokenLen || !strings.HasPrefix(token, prefix) {
		return Claims{}, ErrMalformed
	}
	lastDot := strings.LastIndexByte(token, '.')
	if lastDot <= len(prefix) {
		return Claims{}, ErrMalformed
	}
	payload, sigPart := token[:lastDot], token[lastDot+1:]
	body, err := base64.RawURLEncoding.DecodeString(payload[len(prefix):])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigPart)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Claims{}, ErrMalformed
	}
	var c Claims
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Claims{}, ErrMalformed
	}
	key, ok := v.keys[c.KeyID]
	if !ok || !ed25519.Verify(key, []byte(payload), sig) {
		return Claims{}, ErrSignature
	}
	if subtle.ConstantTimeCompare([]byte(c.Issuer), []byte(v.issuer)) != 1 ||
		subtle.ConstantTimeCompare([]byte(c.Audience), []byte(v.aud)) != 1 {
		return Claims{}, ErrClaims
	}
	now := v.now()
	if c.ExpiresAt-c.IssuedAt > int64(MaxLifetime/time.Second) || c.ExpiresAt <= c.IssuedAt {
		return Claims{}, ErrClaims
	}
	if now.Add(clockSkew).Unix() < c.IssuedAt {
		return Claims{}, ErrClaims
	}
	if !allowExpired && now.Add(-clockSkew).Unix() >= c.ExpiresAt {
		return Claims{}, ErrExpired
	}
	if err := c.validateShape(); err != nil {
		return Claims{}, ErrClaims
	}
	return c, nil
}

func (c Claims) validateShape() error {
	if !isUUID(c.Subject) {
		return errors.New("grant subject must be a UUID")
	}
	switch c.Scope {
	case ScopeUpload:
		if c.Kind == "" || c.MaxBytes <= 0 || c.AssetID != "" || c.Duration != 0 {
			return errors.New("upload grant requires kind and max bytes and no asset")
		}
	case ScopePlay, ScopeManage:
		if !isUUID(c.AssetID) || c.Kind != "" || c.MaxBytes != 0 || c.Duration != 0 {
			return errors.New("asset grant requires an asset id only")
		}
	case ScopeReceipt:
		if !isUUID(c.AssetID) || c.Kind == "" || c.MaxBytes != 0 {
			return errors.New("receipt requires an asset id and kind")
		}
	default:
		return errors.New("grant scope is invalid")
	}
	if len(c.ID) != 32 {
		return errors.New("grant id is invalid")
	}
	if c.Review != "" || c.ReviewCategory != "" || c.ReviewReason != "" {
		if c.Scope != ScopeReceipt || (c.Review != "review" && c.Review != "block") || len(c.ReviewCategory) > 40 || len(c.ReviewReason) > 300 {
			return errors.New("review fields belong on receipts and must be short")
		}
	}
	return nil
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return false
			}
		}
	}
	return true
}

// ParsePrivateKey / ParsePublicKey read base64 (std) encoded raw keys from env/secret stores.
func ParsePrivateKey(b64 string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, errors.New("grant private key must be base64")
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	}
	return nil, errors.New("grant private key has the wrong length")
}

// ParsePublicKeys parses "kid1:base64,kid2:base64".
func ParsePublicKeys(spec string) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		kid, b64, ok := strings.Cut(item, ":")
		if !ok {
			return nil, errors.New("grant public keys must be kid:base64 pairs")
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("grant public key %q is invalid", kid)
		}
		keys[kid] = ed25519.PublicKey(raw)
	}
	if len(keys) == 0 {
		return nil, errors.New("no grant public keys configured")
	}
	return keys, nil
}
