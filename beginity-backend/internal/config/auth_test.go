package config

import (
	"encoding/base64"
	"strings"
	"testing"
)

// setAuthEnv supplies everything LoadAuth needs apart from the mailer.
func setAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MEDIA_RECEIPT_PUBLIC_KEYS", "k1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("AUTH_PEPPER", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32))))
	t.Setenv("PII_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv("MEDIA_GRANT_KEY_ID", "k1")
	t.Setenv("MEDIA_GRANT_SIGNING_KEY", "test-signing-key")
	t.Setenv("MEDIA_PUBLIC_BASE_URL", "https://media.beginity.example")
	for _, name := range []string{"MAILER", "DEV_MAIL_DIR", "SMTP_ADDR", "SMTP_FROM", "MAILGUN_DOMAIN", "MAILGUN_API_KEY", "MAILGUN_API_BASE", "MAILGUN_FROM", "TWILIO_ACCOUNT_SID", "TWILIO_AUTH_TOKEN", "TWILIO_FROM"} {
		t.Setenv(name, "")
	}
}

func TestMailgunMailerConfiguration(t *testing.T) {
	setAuthEnv(t)
	t.Setenv("MAILER", "mailgun")
	if _, err := LoadAuth("production"); err == nil || !strings.Contains(err.Error(), "MAILGUN_DOMAIN") {
		t.Fatalf("mailgun without a domain and key was accepted: %v", err)
	}
	t.Setenv("MAILGUN_DOMAIN", "beginity.example")
	if _, err := LoadAuth("production"); err == nil {
		t.Fatal("mailgun without an API key was accepted")
	}
	t.Setenv("MAILGUN_API_KEY", "key-test-only")
	a, err := LoadAuth("production")
	if err != nil {
		t.Fatal(err)
	}
	if a.MailgunFrom != "Beginity <no-reply@beginity.example>" {
		t.Fatalf("default sender = %q", a.MailgunFrom)
	}
	t.Setenv("MAILGUN_FROM", "Beginity <hello@beginity.example>")
	t.Setenv("MAILGUN_API_BASE", "https://api.eu.mailgun.net/v3/")
	a, err = LoadAuth("production")
	if err != nil {
		t.Fatal(err)
	}
	if a.MailgunFrom != "Beginity <hello@beginity.example>" || a.MailgunAPIBase != "https://api.eu.mailgun.net/v3" {
		t.Fatalf("sender %q, base %q", a.MailgunFrom, a.MailgunAPIBase)
	}
	// The bare host, as the Mailgun dashboard shows it, gets the versioned path.
	t.Setenv("MAILGUN_API_BASE", "https://api.mailgun.net")
	if a, err = LoadAuth("production"); err != nil || a.MailgunAPIBase != "https://api.mailgun.net/v3" {
		t.Fatalf("bare host: base %q, err %v", a.MailgunAPIBase, err)
	}
	t.Setenv("MAILGUN_API_BASE", "http://api.mailgun.net/v3")
	if _, err := LoadAuth("production"); err == nil {
		t.Fatal("a plain HTTP Mailgun endpoint was accepted")
	}
}

func TestTwilioFromMustBeE164(t *testing.T) {
	setAuthEnv(t)
	t.Setenv("MAILER", "dev-file")
	t.Setenv("TWILIO_ACCOUNT_SID", "ACtest")
	t.Setenv("TWILIO_AUTH_TOKEN", "token")
	t.Setenv("TWILIO_FROM", "18777804236")
	if _, err := LoadAuth("development"); err == nil || !strings.Contains(err.Error(), "TWILIO_FROM") {
		t.Fatalf("a From number without + was accepted: %v", err)
	}
	t.Setenv("TWILIO_FROM", "+15005550006")
	a, err := LoadAuth("development")
	if err != nil || a.TwilioFrom != "+15005550006" {
		t.Fatalf("from %q err %v", a.TwilioFrom, err)
	}
	t.Setenv("TWILIO_AUTH_TOKEN", "")
	a, err = LoadAuth("development")
	if err != nil || a.TwilioAccountSID != "" {
		t.Fatalf("partial twilio config was enabled: sid %q err %v", a.TwilioAccountSID, err)
	}
}

func TestUnknownMailerIsRejected(t *testing.T) {
	setAuthEnv(t)
	t.Setenv("MAILER", "carrier-pigeon")
	if _, err := LoadAuth("development"); err == nil || !strings.Contains(err.Error(), "mailgun, smtp or dev-file") {
		t.Fatalf("unknown mailer: %v", err)
	}
	t.Setenv("MAILER", "dev-file")
	if _, err := LoadAuth("production"); err == nil {
		t.Fatal("the dev-file mailer was accepted in production")
	}
}
