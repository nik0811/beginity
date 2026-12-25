package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Texter delivers a short text message. Phone verification uses it for the
// one-time code. Implementations must not log the recipient or the body.
type Texter interface {
	SendText(ctx context.Context, to, body string) error
}

// TwilioTexter posts to the Twilio Messages API with the account SID as the
// username and the auth token as the password.
type TwilioTexter struct {
	AccountSID string
	AuthToken  string
	From       string
	HTTP       *http.Client
}

func (t TwilioTexter) SendText(ctx context.Context, to, body string) error {
	if t.AccountSID == "" || t.AuthToken == "" || t.From == "" {
		return fmt.Errorf("twilio is not configured")
	}
	form := url.Values{}
	form.Set("To", to)
	form.Set("From", t.From)
	form.Set("Body", body)
	endpoint := "https://api.twilio.com/2010-04-01/Accounts/" + url.PathEscape(t.AccountSID) + "/Messages.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(t.AccountSID, t.AuthToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := t.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var parsed struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if parsed.Message == "" {
		parsed.Message = resp.Status
	}
	return fmt.Errorf("twilio: %s", parsed.Message)
}
