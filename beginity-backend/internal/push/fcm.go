package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Sender delivers a notification through Firebase Cloud Messaging.
type Sender interface {
	Send(ctx context.Context, token, title, body, href string) error
	// Invalid reports that the token is no longer registered with Firebase.
	Invalid(err error) bool
}

// FCM sends through the HTTP v1 API using a service-account JSON file, or the
// raw JSON when Credentials starts with '{'.
type FCM struct {
	Credentials string
	HTTP        *http.Client

	mu      sync.Mutex
	access  string
	expiry  time.Time
	project string
	email   string
	key     *rsa.PrivateKey
}

type fcmError struct {
	unregistered bool
	message      string
}

func (e *fcmError) Error() string { return e.message }

func (f *FCM) Invalid(err error) bool {
	var fe *fcmError
	return err != nil && (strings.Contains(err.Error(), "UNREGISTERED") || (as(err, &fe) && fe.unregistered))
}

func as(err error, target **fcmError) bool {
	fe, ok := err.(*fcmError)
	if ok {
		*target = fe
	}
	return ok
}

func (f *FCM) Send(ctx context.Context, token, title, body, href string) error {
	access, project, err := f.bearer(ctx)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{
		"message": map[string]any{
			"token": token,
			"notification": map[string]string{
				"title": title,
				"body":  body,
			},
			"data": map[string]string{"href": href},
			"android": map[string]any{
				"priority":     "HIGH",
				"notification": map[string]string{"channel_id": "beginity"},
			},
			"apns": map[string]any{
				"payload": map[string]any{"aps": map[string]any{"sound": "default"}},
			},
		},
	})
	endpoint := "https://fcm.googleapis.com/v1/projects/" + url.PathEscape(project) + "/messages:send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	msg := resp.Status
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Details []struct {
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if parsed.Error.Message != "" {
		msg = parsed.Error.Message
	}
	unregistered := strings.Contains(msg, "UNREGISTERED") || strings.Contains(string(raw), "UNREGISTERED")
	for _, d := range parsed.Error.Details {
		if d.ErrorCode == "UNREGISTERED" {
			unregistered = true
		}
	}
	return &fcmError{unregistered: unregistered, message: "fcm: " + msg}
}

func (f *FCM) client() *http.Client {
	if f.HTTP != nil {
		return f.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (f *FCM) bearer(ctx context.Context) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.key == nil {
		if err := f.load(); err != nil {
			return "", "", err
		}
	}
	if f.access != "" && time.Until(f.expiry) > time.Minute {
		return f.access, f.project, nil
	}
	now := time.Now()
	assertion, err := signJWT(f.email, f.key, now)
	if err != nil {
		return "", "", err
	}
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.client().Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.AccessToken == "" {
		if tok.Error == "" {
			tok.Error = resp.Status
		}
		return "", "", fmt.Errorf("firebase auth: %s", tok.Error)
	}
	f.access = tok.AccessToken
	if tok.ExpiresIn < 60 {
		tok.ExpiresIn = 3600
	}
	f.expiry = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	return f.access, f.project, nil
}

func (f *FCM) load() error {
	raw := strings.TrimSpace(f.Credentials)
	if raw == "" {
		return fmt.Errorf("firebase credentials are empty")
	}
	if !strings.HasPrefix(raw, "{") {
		b, err := os.ReadFile(raw)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	var doc struct {
		ProjectID   string `json:"project_id"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return err
	}
	if doc.ProjectID == "" || doc.ClientEmail == "" || doc.PrivateKey == "" {
		return fmt.Errorf("firebase credentials need project_id, client_email and private_key")
	}
	block, _ := pem.Decode([]byte(doc.PrivateKey))
	if block == nil {
		return fmt.Errorf("firebase private_key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return fmt.Errorf("firebase private_key is not RSA")
	}
	f.project, f.email, f.key = doc.ProjectID, doc.ClientEmail, key
	return nil
}

func signJWT(email string, key *rsa.PrivateKey, now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss":   email,
		"scope": "https://www.googleapis.com/auth/firebase.messaging",
		"aud":   "https://oauth2.googleapis.com/token",
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}
