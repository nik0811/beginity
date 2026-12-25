package config

import (
	"encoding/base64"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"
)

// Auth holds identity and media-grant settings. It fails closed: production
// requires a real mail relay, a secret pepper and a grant signing key.
type Auth struct {
	Pepper          []byte
	Mailer          string // "mailgun", "smtp" or "dev-file" (development/test only)
	DevMailDir      string
	SMTPAddr        string
	SMTPUser        string
	SMTPPassword    string
	SMTPFrom        string
	SMTPTimeout     time.Duration
	MailgunDomain   string // sending domain verified in Mailgun
	MailgunAPIKey   string
	MailgunAPIBase  string // optional; EU accounts use https://api.eu.mailgun.net/v3
	MailgunFrom     string
	GrantKeyID      string
	GrantSigningKey string // base64 Ed25519 seed or private key
	MediaBaseURL    string
	// MediaInternalURL reaches the media service from the API (private network).
	MediaInternalURL  string
	ReceiptPublicKeys string // kid:base64 public keys of media-service receipts
	// PIIKey encrypts personal data at rest (phone numbers). Losing or changing
	// it makes stored numbers unreadable, so it is kept apart from AUTH_PEPPER.
	PIIKey []byte
	// Twilio sends the phone-verification text. All three stay empty until SMS
	// is turned on; a half-filled set is ignored so local startup still works.
	TwilioAccountSID string
	TwilioAuthToken  string
	TwilioFrom       string
}

var twilioFromRe = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

func LoadAuth(environment string) (Auth, error) {
	a := Auth{
		Mailer: strings.TrimSpace(os.Getenv("MAILER")), DevMailDir: os.Getenv("DEV_MAIL_DIR"),
		SMTPAddr: os.Getenv("SMTP_ADDR"), SMTPUser: os.Getenv("SMTP_USERNAME"), SMTPPassword: os.Getenv("SMTP_PASSWORD"),
		SMTPFrom: os.Getenv("SMTP_FROM"), SMTPTimeout: 15 * time.Second,
		MailgunDomain: strings.TrimSpace(os.Getenv("MAILGUN_DOMAIN")), MailgunAPIKey: strings.TrimSpace(os.Getenv("MAILGUN_API_KEY")),
		MailgunAPIBase: strings.TrimRight(strings.TrimSpace(os.Getenv("MAILGUN_API_BASE")), "/"), MailgunFrom: strings.TrimSpace(os.Getenv("MAILGUN_FROM")),
		GrantKeyID: os.Getenv("MEDIA_GRANT_KEY_ID"), GrantSigningKey: os.Getenv("MEDIA_GRANT_SIGNING_KEY"),
		MediaBaseURL:      strings.TrimRight(os.Getenv("MEDIA_PUBLIC_BASE_URL"), "/"),
		MediaInternalURL:  strings.TrimRight(os.Getenv("MEDIA_INTERNAL_URL"), "/"),
		ReceiptPublicKeys: os.Getenv("MEDIA_RECEIPT_PUBLIC_KEYS"),
	}
	if a.MediaInternalURL == "" {
		a.MediaInternalURL = a.MediaBaseURL
	}
	if a.ReceiptPublicKeys == "" {
		return a, errors.New("MEDIA_RECEIPT_PUBLIC_KEYS is required (kid:base64 of the media service receipt key)")
	}
	pepper, err := base64.StdEncoding.DecodeString(os.Getenv("AUTH_PEPPER"))
	if err != nil || len(pepper) < 32 {
		return a, errors.New("AUTH_PEPPER must be base64 of at least 32 random bytes")
	}
	a.Pepper = pepper
	piiKey, err := base64.StdEncoding.DecodeString(os.Getenv("PII_ENCRYPTION_KEY"))
	if err != nil || len(piiKey) < 32 {
		return a, errors.New("PII_ENCRYPTION_KEY must be base64 of at least 32 random bytes")
	}
	if string(piiKey) == string(pepper) {
		return a, errors.New("PII_ENCRYPTION_KEY must not reuse AUTH_PEPPER")
	}
	a.PIIKey = piiKey
	switch a.Mailer {
	case "mailgun":
		if a.MailgunDomain == "" || a.MailgunAPIKey == "" {
			return a, errors.New("MAILGUN_DOMAIN and MAILGUN_API_KEY are required for MAILER=mailgun")
		}
		if a.MailgunAPIBase != "" {
			if !strings.HasPrefix(a.MailgunAPIBase, "https://") {
				return a, errors.New("MAILGUN_API_BASE must use HTTPS")
			}
			// The Mailgun dashboard shows the bare host (https://api.mailgun.net);
			// the client needs the versioned path, so add it when it is missing.
			if !strings.HasSuffix(a.MailgunAPIBase, "/v3") {
				a.MailgunAPIBase += "/v3"
			}
		}
		if a.MailgunFrom == "" {
			a.MailgunFrom = "Beginity <no-reply@" + a.MailgunDomain + ">"
		}
	case "smtp":
		if a.SMTPAddr == "" || a.SMTPFrom == "" {
			return a, errors.New("SMTP_ADDR and SMTP_FROM are required for MAILER=smtp")
		}
	case "dev-file":
		if environment == "production" {
			return a, errors.New("MAILER=dev-file is not allowed in production")
		}
		if a.DevMailDir == "" {
			a.DevMailDir = "./.dev-mail"
		}
	default:
		return a, errors.New("MAILER must be mailgun, smtp or dev-file")
	}
	if a.GrantKeyID == "" || a.GrantSigningKey == "" {
		return a, errors.New("MEDIA_GRANT_KEY_ID and MEDIA_GRANT_SIGNING_KEY are required")
	}
	if environment == "production" && !strings.HasPrefix(a.MediaBaseURL, "https://") {
		return a, errors.New("MEDIA_PUBLIC_BASE_URL must use HTTPS in production")
	}
	a.TwilioAccountSID = strings.TrimSpace(os.Getenv("TWILIO_ACCOUNT_SID"))
	a.TwilioAuthToken = strings.TrimSpace(os.Getenv("TWILIO_AUTH_TOKEN"))
	a.TwilioFrom = strings.TrimSpace(os.Getenv("TWILIO_FROM"))
	if a.TwilioAccountSID != "" && a.TwilioAuthToken != "" && a.TwilioFrom != "" && !twilioFromRe.MatchString(a.TwilioFrom) {
		return a, errors.New("TWILIO_FROM must be your Twilio number in E.164, for example +14155550123")
	}
	if a.TwilioAccountSID == "" || a.TwilioAuthToken == "" || a.TwilioFrom == "" {
		a.TwilioAccountSID, a.TwilioAuthToken, a.TwilioFrom = "", "", ""
	}
	return a, nil
}
