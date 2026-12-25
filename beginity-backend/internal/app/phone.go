package app

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Phone numbers are personal data. They are encrypted before they reach the
// database (AES-256-GCM, bound to the owning account) and are only ever
// returned to their owner. Nobody else's phone number is exposed by the API.

var (
	e164Re         = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	phoneCountryRe = regexp.MustCompile(`^[A-Z]{2}$`)
	errNoPIIKey    = errors.New("PII encryption key is not configured")
)

const phoneCipherV1 = 0x01

// piiSubkey derives an independent key per purpose so the encryption key and
// the lookup-hash key are never the same bytes.
func piiSubkey(master []byte, purpose string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("beginity/pii/v1/" + purpose))
	return m.Sum(nil)
}

func (a *App) phoneAEAD() (cipher.AEAD, error) {
	if len(a.PIIKey) < 32 {
		return nil, errNoPIIKey
	}
	block, err := aes.NewCipher(piiSubkey(a.PIIKey, "phone-encryption"))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealPhone returns version || nonce || ciphertext. The account id is
// authenticated data, so a ciphertext copied onto another row will not open.
func (a *App) sealPhone(owner uuid.UUID, e164 string) (ciphertext, lookup []byte, err error) {
	aead, err := a.phoneAEAD()
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	out := append([]byte{phoneCipherV1}, nonce...)
	out = aead.Seal(out, nonce, []byte(e164), owner[:])
	m := hmac.New(sha256.New, piiSubkey(a.PIIKey, "phone-lookup"))
	m.Write([]byte(e164))
	return out, m.Sum(nil), nil
}

func (a *App) openPhone(owner uuid.UUID, ciphertext []byte) (string, error) {
	aead, err := a.phoneAEAD()
	if err != nil {
		return "", err
	}
	n := aead.NonceSize()
	if len(ciphertext) < 1+n+aead.Overhead() || ciphertext[0] != phoneCipherV1 {
		return "", errors.New("unrecognised phone ciphertext")
	}
	plain, err := aead.Open(nil, ciphertext[1:1+n], ciphertext[1+n:], owner[:])
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// normalizePhone accepts an E.164 number, tolerating the spaces, dashes and
// brackets people type. An empty result means "remove the number".
func normalizePhone(raw string) (string, error) {
	s := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '(', ')', '.', ' ':
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if !e164Re.MatchString(s) {
		return "", invalid("phone", "Enter the number with its country code, for example +14155550123.")
	}
	return s, nil
}

func normalizePhoneCountry(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	c := strings.ToUpper(strings.TrimSpace(*raw))
	if c == "" {
		return nil, nil
	}
	if !phoneCountryRe.MatchString(c) {
		return nil, invalid("phoneCountry", "Choose a country.")
	}
	return &c, nil
}
