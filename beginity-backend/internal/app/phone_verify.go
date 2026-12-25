package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const phoneCodeTTL = 10 * time.Minute

// StartPhoneVerification texts a one-time code to the number saved on the
// signed-in profile. The number itself stays encrypted; only the code is sent.
func (a *App) StartPhoneVerification(ctx context.Context) error {
	if a.SMS == nil {
		return &Error{Kind: "server", Message: "Text-message verification is not configured yet."}
	}
	v, err := me(ctx)
	if err != nil {
		return err
	}
	if err := a.rate(ctx, "phone:start:"+v.String(), 3, 15*time.Minute); err != nil {
		return err
	}
	var cipher, lookup []byte
	err = a.DB.QueryRow(ctx, `SELECT phone_e164_ciphertext, phone_lookup_hash FROM profiles WHERE user_id = $1`, v).Scan(&cipher, &lookup)
	if err != nil {
		return err
	}
	if len(cipher) == 0 || len(lookup) != 32 {
		return invalid("phone", "Add a mobile number before verifying it.")
	}
	number, err := a.openPhone(v, cipher)
	if err != nil || number == "" {
		return invalid("phone", "Add a mobile number before verifying it.")
	}
	code, err := phoneCode()
	if err != nil {
		return err
	}
	id := uuid.New()
	secret := a.phoneCodeHash(id, code)
	if err := a.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now()
			WHERE user_id = $1 AND purpose = 'verify_phone' AND consumed_at IS NULL`, v); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO auth_challenges (id, user_id, destination_hash, purpose, secret_hash, expires_at)
			VALUES ($1,$2,$3,'verify_phone',$4,$5)`, id, v, lookup, secret, a.now().Add(phoneCodeTTL))
		return err
	}); err != nil {
		return err
	}
	body := fmt.Sprintf("Your Beginity code is %s. It expires in 10 minutes.", code)
	if err := a.SMS.SendText(ctx, number, body); err != nil {
		if a.Log != nil {
			a.Log.Error("phone verification sms failed", "user_id", v.String())
		}
		return &Error{Kind: "server", Message: "We couldn't send the text. Check the number and try again."}
	}
	return nil
}

// VerifyPhoneCode marks the saved number verified when the code matches the
// latest unconsumed text. A wrong code does not reveal how close it was.
func (a *App) VerifyPhoneCode(ctx context.Context, code string) error {
	v, err := me(ctx)
	if err != nil {
		return err
	}
	code = strings.TrimSpace(code)
	code = strings.ReplaceAll(code, " ", "")
	code = strings.ReplaceAll(code, "-", "")
	if len(code) != 6 {
		return invalid("code", "Enter the 6-digit code from the text message.")
	}
	var lookup []byte
	if err := a.DB.QueryRow(ctx, `SELECT phone_lookup_hash FROM profiles WHERE user_id = $1`, v).Scan(&lookup); err != nil || len(lookup) != 32 {
		return invalid("phone", "Add a mobile number before verifying it.")
	}
	var id uuid.UUID
	var secret []byte
	var attempts int
	var expires time.Time
	err = a.DB.QueryRow(ctx, `SELECT id, secret_hash, failed_attempts, expires_at FROM auth_challenges
		WHERE user_id = $1 AND purpose = 'verify_phone' AND consumed_at IS NULL
		ORDER BY created_at DESC LIMIT 1`, v).Scan(&id, &secret, &attempts, &expires)
	if err != nil || a.now().After(expires) {
		return invalid("code", "That code has expired. Send a new one.")
	}
	if attempts >= 5 {
		_, _ = a.DB.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now() WHERE id = $1`, id)
		return invalid("code", "Too many attempts. Send a new code.")
	}
	if !hmac.Equal(secret, a.phoneCodeHash(id, code)) {
		attempts++
		if attempts >= 5 {
			_, _ = a.DB.Exec(ctx, `UPDATE auth_challenges SET failed_attempts = $2, consumed_at = now() WHERE id = $1`, id, attempts)
		} else {
			_, _ = a.DB.Exec(ctx, `UPDATE auth_challenges SET failed_attempts = $2 WHERE id = $1`, id, attempts)
		}
		return invalid("code", "That code doesn't match. Try again.")
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE auth_challenges SET consumed_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE profiles SET phone_verified_at = $2 WHERE user_id = $1 AND phone_lookup_hash = $3`, v, a.now(), lookup)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return invalid("phone", "Add a mobile number before verifying it.")
		}
		return nil
	})
	if isUnique(err, "profiles_verified_phone_uq") {
		return conflict("This number is already verified on another account.")
	}
	return err
}

func (a *App) phoneCodeHash(id uuid.UUID, code string) []byte {
	m := hmac.New(sha256.New, piiSubkey(a.PIIKey, "phone-code"))
	m.Write([]byte(id.String()))
	m.Write([]byte{0})
	m.Write([]byte(code))
	return m.Sum(nil)
}

func phoneCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}
