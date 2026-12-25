package identity

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mailgun/mailgun-go/v4"
)

// signInMessage builds the sign-in email every mailer sends: one subject, a
// plain-text body and an HTML body that carry the same code. The HTML uses
// inline styles and no remote images, so it renders the same in every client.
func signInMessage(code string, newUser bool) (subject, text, htmlBody string) {
	subject = "Your Beginity sign-in code"
	intro := "Use this code to sign in to Beginity:"
	if newUser {
		subject = "Welcome to Beginity: confirm your email"
		intro = "Use this code to finish creating your Beginity account:"
	}
	const note = "The code expires in 10 minutes. If you didn't request it, you can ignore this email."
	text = intro + "\r\n\r\n    " + code + "\r\n\r\n" + note + "\r\n"
	htmlBody = `<!doctype html>
<html lang="en">
<body style="margin:0;padding:0;background:#F4F6F2;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#F4F6F2;padding:32px 12px;">
<tr><td align="center">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:480px;background:#FFFFFF;border-radius:16px;overflow:hidden;font-family:Inter,Segoe UI,Helvetica,Arial,sans-serif;color:#1F3D35;">
<tr><td style="background:#1F3D35;padding:22px 28px;">
<span style="font-size:22px;font-weight:700;letter-spacing:-0.4px;color:#F7F8F5;">Beginity</span><span style="font-size:22px;font-weight:700;color:#D66A45;">.</span>
</td></tr>
<tr><td style="padding:28px 28px 8px;font-size:16px;line-height:24px;">` + html.EscapeString(intro) + `</td></tr>
<tr><td style="padding:8px 28px 8px;">
<div style="font-size:32px;line-height:40px;font-weight:700;letter-spacing:6px;color:#1F3D35;background:#F4F6F2;border-radius:12px;padding:16px 20px;text-align:center;">` + html.EscapeString(code) + `</div>
</td></tr>
<tr><td style="padding:16px 28px 28px;font-size:14px;line-height:21px;color:#5B6B65;">` + html.EscapeString(note) + `</td></tr>
</table>
<div style="font-family:Inter,Segoe UI,Helvetica,Arial,sans-serif;font-size:12px;color:#8A968F;padding:16px 0 0;">Beginity</div>
</td></tr>
</table>
</body>
</html>
`
	return subject, text, htmlBody
}

// DevFileMailer writes codes to files for local development only. The core
// API refuses to start with it when APP_ENV=production.
type DevFileMailer struct{ Dir string }

func (m DevFileMailer) SendSignInCode(_ context.Context, email, code string, _ bool) error {
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return err
	}
	name := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(email) + ".txt"
	return os.WriteFile(filepath.Join(m.Dir, name), []byte(code+"\n"), 0o600)
}

// SMTPMailer delivers through any SMTP relay that supports STARTTLS or
// implicit TLS (Amazon SES, Postmark, SendGrid, Mailgun...). Credentials come
// from the secret store; TLS 1.2+ with certificate verification is mandatory.
type SMTPMailer struct {
	Addr     string // host:587 (STARTTLS) or host:465 (TLS)
	Username string
	Password string
	From     string
	Timeout  time.Duration
}

func (m SMTPMailer) SendSignInCode(ctx context.Context, email, code string, newUser bool) error {
	host, port, err := net.SplitHostPort(m.Addr)
	if err != nil {
		return err
	}
	if strings.ContainsAny(email, "\r\n") || strings.ContainsAny(m.From, "\r\n") {
		return errors.New("header injection")
	}
	d := net.Dialer{Timeout: m.Timeout}
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	var conn net.Conn
	if port == "465" {
		conn, err = tls.DialWithDialer(&d, "tcp", m.Addr, tlsCfg)
	} else {
		conn, err = d.DialContext(ctx, "tcp", m.Addr)
	}
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(m.Timeout))
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	if port != "465" {
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("starttls: %w", err)
		}
	}
	if m.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.Username, m.Password, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(m.From); err != nil {
		return err
	}
	if err := c.Rcpt(email); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	msg, err := smtpMessage(m.From, email, code, newUser)
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// smtpMessage renders the sign-in email as a multipart/alternative message
// (plain text first, HTML second) ready for the SMTP DATA command.
func smtpMessage(from, to, code string, newUser bool) (string, error) {
	subject, text, htmlBody := signInMessage(code, newUser)
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	boundary := "beginity-" + hex.EncodeToString(raw[:])
	return "From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject + "\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n\r\n" +
		"--" + boundary + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n" +
		"--" + boundary + "\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + strings.ReplaceAll(htmlBody, "\n", "\r\n") + "\r\n" +
		"--" + boundary + "--\r\n", nil
}

// MailgunMailer delivers through the Mailgun HTTP API for a sending domain
// that is verified in the Mailgun account. The API key comes from the secret
// store and is never logged.
type MailgunMailer struct {
	Domain  string // sending domain, e.g. beginity.com
	APIKey  string
	APIBase string // optional; EU accounts use https://api.eu.mailgun.net/v3
	From    string // e.g. "Beginity <no-reply@beginity.com>"
	Timeout time.Duration
	Client  *http.Client // optional; tests point this at a local server
}

func (m MailgunMailer) SendSignInCode(ctx context.Context, email, code string, newUser bool) error {
	if strings.ContainsAny(email, "\r\n") || strings.ContainsAny(m.From, "\r\n") {
		return errors.New("header injection")
	}
	mg := mailgun.NewMailgun(m.Domain, m.APIKey)
	if m.APIBase != "" {
		mg.SetAPIBase(m.APIBase)
	}
	if m.Client != nil {
		mg.SetClient(m.Client)
	}
	subject, text, htmlBody := signInMessage(code, newUser)
	msg := mailgun.NewMessage(m.From, subject, text, email)
	msg.SetHtml(htmlBody)
	// A sign-in code has no links worth tracking, and rewritten links or open
	// pixels would only leak who signed in and when.
	msg.SetTracking(false)
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, _, err := mg.Send(ctx, msg); err != nil {
		return fmt.Errorf("mailgun: %w", err)
	}
	return nil
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}
