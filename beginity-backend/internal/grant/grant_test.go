package grant

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const user = "6f1c2b9e-1d2a-4c55-9b0e-1234567890ab"

func pair(t *testing.T, kid string) (*Signer, *Verifier, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := NewSigner(kid, priv)
	v, _ := NewVerifier(map[string]ed25519.PublicKey{kid: pub})
	return s, v, priv
}

func TestRoundTrip(t *testing.T) {
	s, v, _ := pair(t, "k1")
	tok, _, err := s.Issue(Claims{Subject: user, Scope: ScopeUpload, Kind: "short", MaxBytes: 10}, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.Verify(tok)
	if err != nil || c.Subject != user || c.Kind != "short" {
		t.Fatalf("verify: %v %+v", err, c)
	}
}

func TestRejections(t *testing.T) {
	s, v, _ := pair(t, "k1")
	other, _, _ := pair(t, "k1") // same kid, different key: forged signer
	good, _, _ := s.Issue(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, time.Minute)
	forged, _, _ := other.Issue(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, time.Minute)

	// Tamper: swap subject in payload while keeping signature.
	parts := strings.Split(good, ".")
	body, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	m["sub"] = "00000000-0000-0000-0000-000000000000"
	nb, _ := json.Marshal(m)
	tampered := parts[0] + "." + base64.RawURLEncoding.EncodeToString(nb) + "." + parts[2]

	cases := map[string]string{
		"empty":    "",
		"noPrefix": strings.TrimPrefix(good, "bgg1."),
		"forged":   forged,
		"tampered": tampered,
		"truncSig": good[:len(good)-4],
		"huge":     "bgg1." + strings.Repeat("a", 5000),
	}
	for name, tok := range cases {
		if _, err := v.Verify(tok); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}

	// Expired.
	v.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := v.Verify(good); err != ErrExpired {
		t.Errorf("expired: got %v", err)
	}
	// Issued in the future.
	v.now = func() time.Time { return time.Now().Add(-5 * time.Minute) }
	if _, err := v.Verify(good); err == nil {
		t.Error("future iat accepted")
	}
}

func TestIssueValidation(t *testing.T) {
	s, _, _ := pair(t, "k1")
	bad := []Claims{
		{Subject: "not-a-uuid", Scope: ScopeUpload, Kind: "short", MaxBytes: 1},
		{Subject: user, Scope: ScopeUpload, Kind: "short"},              // no max
		{Subject: user, Scope: ScopePlay},                               // no asset
		{Subject: user, Scope: ScopePlay, AssetID: user, Kind: "short"}, // mixed
		{Subject: user, Scope: "admin", AssetID: user},                  // unknown scope
	}
	for i, c := range bad {
		if _, _, err := s.Issue(c, time.Minute); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	if _, _, err := s.Issue(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, time.Hour); err == nil {
		t.Error("ttl above maximum accepted")
	}
}

func TestKeyRotation(t *testing.T) {
	pubA, privA, _ := ed25519.GenerateKey(rand.Reader)
	pubB, privB, _ := ed25519.GenerateKey(rand.Reader)
	sa, _ := NewSigner("a", privA)
	sb, _ := NewSigner("b", privB)
	v, _ := NewVerifier(map[string]ed25519.PublicKey{"a": pubA, "b": pubB})
	for _, s := range []*Signer{sa, sb} {
		tok, _, _ := s.Issue(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, time.Minute)
		if _, err := v.Verify(tok); err != nil {
			t.Fatal(err)
		}
	}
	vOnlyB, _ := NewVerifier(map[string]ed25519.PublicKey{"b": pubB})
	tok, _, _ := sa.Issue(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, time.Minute)
	if _, err := vOnlyB.Verify(tok); err == nil {
		t.Fatal("retired key accepted")
	}
}

func TestReceiptsAreDirectional(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	media, _ := NewSignerFor("m1", priv, ReceiptIssuer, ReceiptAudience)
	core, _ := NewVerifierFor(map[string]ed25519.PublicKey{"m1": pub}, ReceiptIssuer, ReceiptAudience)
	mediaSide, _ := NewVerifier(map[string]ed25519.PublicKey{"m1": pub})
	tok, _, err := media.Issue(Claims{Subject: user, Scope: ScopeReceipt, AssetID: user, Kind: "short", Duration: 1200}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := core.Verify(tok); err != nil || c.Duration != 1200 {
		t.Fatalf("core rejected receipt: %v", err)
	}
	// A receipt must never be accepted by the media service as a core grant (and vice versa).
	if _, err := mediaSide.Verify(tok); err == nil {
		t.Fatal("receipt accepted in the grant direction")
	}
}

func TestWindowedGrantsAreStable(t *testing.T) {
	s, v, _ := pair(t, "k1")
	a, _, _ := s.IssueWindowed(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, 5*time.Minute)
	b, _, _ := s.IssueWindowed(Claims{Subject: user, Scope: ScopePlay, AssetID: user}, 5*time.Minute)
	if a != b {
		t.Fatal("windowed grants differ inside one window")
	}
	if _, err := v.Verify(a); err != nil {
		t.Fatal(err)
	}
}

func receiptPair(t *testing.T) (*Signer, *Verifier) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, _ := NewSignerFor("r1", priv, ReceiptIssuer, ReceiptAudience)
	v, _ := NewVerifierFor(map[string]ed25519.PublicKey{"r1": pub}, ReceiptIssuer, ReceiptAudience)
	return s, v
}

func TestReviewFieldsTravelOnlyOnReceipts(t *testing.T) {
	s, v := receiptPair(t)
	asset := "0b9c2b9e-1d2a-4c55-9b0e-1234567890ab"
	tok, _, err := s.Issue(Claims{Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image",
		Review: "review", ReviewCategory: "swimwear", ReviewReason: "Not sure this fits."}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.Verify(tok)
	if err != nil || c.Review != "review" || c.ReviewCategory != "swimwear" || c.ReviewReason != "Not sure this fits." {
		t.Fatalf("review fields lost: %+v %v", c, err)
	}
	if _, _, err := s.Issue(Claims{Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image", Review: "block"}, time.Minute); err != nil {
		t.Fatalf("a refusal must be expressible: %v", err)
	}
	for name, bad := range map[string]Claims{
		"unknown outcome":        {Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image", Review: "allow"},
		"reason with no outcome": {Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image", ReviewReason: "x"},
		"on a play grant":        {Subject: user, Scope: ScopePlay, AssetID: asset, Review: "review"},
		"overlong reason":        {Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image", Review: "review", ReviewReason: strings.Repeat("x", 301)},
	} {
		if _, _, err := s.Issue(bad, time.Minute); err == nil {
			t.Errorf("%s: issued", name)
		}
	}
}

func TestVerifyExpiredForgivesOnlyAge(t *testing.T) {
	s, v := receiptPair(t)
	asset := "0b9c2b9e-1d2a-4c55-9b0e-1234567890ab"
	old := s.WithClock(func() time.Time { return time.Now().Add(-48 * time.Hour) })
	tok, _, err := old.Issue(Claims{Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image"}, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(tok); err != ErrExpired {
		t.Fatalf("an old receipt must be expired for Verify: %v", err)
	}
	c, err := v.VerifyExpired(tok)
	if err != nil || c.Subject != user || c.AssetID != asset {
		t.Fatalf("VerifyExpired: %+v %v", c, err)
	}
	// Everything else is still checked: a forged or altered token stays refused.
	forger, _ := receiptPair(t)
	forged, _, _ := forger.WithClock(func() time.Time { return time.Now().Add(-48 * time.Hour) }).
		Issue(Claims{Subject: user, Scope: ScopeReceipt, AssetID: asset, Kind: "image"}, 10*time.Minute)
	if _, err := v.VerifyExpired(forged); err != ErrSignature {
		t.Fatalf("forged token: %v", err)
	}
	if _, err := v.VerifyExpired(tok[:len(tok)-2] + "AA"); err == nil {
		t.Fatal("tampered token accepted")
	}
}
