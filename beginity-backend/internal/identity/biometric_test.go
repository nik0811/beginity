package identity

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
)

func TestBiometricSignatureContract(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	device := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	const challenge = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	sig := ed25519.Sign(priv, BiometricMessage(device, challenge))
	const (
		wantPub = "ebVWLo_mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ"
		wantSig = "OCrTYGREjPi5LtAq91167_Eb1gX0CK3OHnP_Uhymm9W6yfGbQsFFgm0HnGPcnw7gcsl0DrGD13v-7-y7RH3_Cg"
	)
	if base64.RawURLEncoding.EncodeToString(pub) != wantPub || base64.RawURLEncoding.EncodeToString(sig) != wantSig {
		t.Fatalf("contract changed pub=%s sig=%s", base64.RawURLEncoding.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(sig))
	}
	if !VerifyBiometricSignature(pub, device, challenge, sig) {
		t.Fatal("valid signature rejected")
	}
	sig[0] ^= 0xff
	if VerifyBiometricSignature(pub, device, challenge, sig) {
		t.Fatal("altered signature accepted")
	}
	if VerifyBiometricSignature(pub, uuid.New(), challenge, ed25519.Sign(priv, BiometricMessage(device, challenge))) {
		t.Fatal("signature for another device accepted")
	}
}
