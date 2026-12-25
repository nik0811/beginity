package identity

import (
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func TestSignInMessageCarriesTheCodeAndTheBrand(t *testing.T) {
	for _, newUser := range []bool{false, true} {
		subject, text, htmlBody := signInMessage("482913", newUser)
		if !strings.Contains(subject, "Beginity") {
			t.Fatalf("subject without the product name: %q", subject)
		}
		if newUser == strings.Contains(subject, "sign-in code") {
			t.Fatalf("newUser=%v got subject %q", newUser, subject)
		}
		for name, body := range map[string]string{"text": text, "html": htmlBody} {
			if !strings.Contains(body, "482913") {
				t.Fatalf("%s body is missing the code", name)
			}
			// The previous product name must never reach an email.
			if !strings.Contains(body, "Beginity") || strings.Contains(body, "Founder"+"Verse") {
				t.Fatalf("%s body carries the wrong product name", name)
			}
			if !strings.Contains(body, "expires in 10 minutes") {
				t.Fatalf("%s body does not say when the code expires", name)
			}
		}
	}
	// The code is escaped before it reaches the HTML body.
	if _, _, htmlBody := signInMessage(`<b>"1"</b>`, false); strings.Contains(htmlBody, `<b>"1"</b>`) {
		t.Fatal("code was written into the HTML without escaping")
	}
}

func TestSMTPMessageIsMultipartWithTextAndHTML(t *testing.T) {
	raw, err := smtpMessage("Beginity <no-reply@beginity.example>", "ada@example.com", "482913", true)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header.Get("To"); got != "ada@example.com" {
		t.Fatalf("To = %q", got)
	}
	if got := msg.Header.Get("Subject"); got != "Welcome to Beginity: confirm your email" {
		t.Fatalf("Subject = %q", got)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type = %q (%v)", msg.Header.Get("Content-Type"), err)
	}
	reader := multipart.NewReader(msg.Body, params["boundary"])
	var kinds []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(part)
		if !strings.Contains(string(body), "482913") {
			t.Fatalf("part %s is missing the code", part.Header.Get("Content-Type"))
		}
		kind, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		kinds = append(kinds, kind)
	}
	if strings.Join(kinds, ",") != "text/plain,text/html" {
		t.Fatalf("parts = %v, want plain text then HTML", kinds)
	}
}

// mailgunStub records what the mailer posts to the Mailgun messages endpoint.
type mailgunStub struct {
	status int
	path   string
	user   string
	key    string
	form   map[string]string
}

func (s *mailgunStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.path = r.Method + " " + r.URL.Path
		s.user, s.key, _ = r.BasicAuth()
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("request was not a multipart form: %v", err)
		}
		s.form = map[string]string{}
		for k, v := range r.Form {
			s.form[k] = strings.Join(v, ",")
		}
		w.Header().Set("Content-Type", "application/json")
		if s.status != 0 && s.status != http.StatusOK {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(`{"message":"Forbidden"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"<20261216.1@beginity.example>","message":"Queued. Thank you."}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMailgunMailerSendsTheSignInCode(t *testing.T) {
	stub := &mailgunStub{}
	srv := stub.server(t)
	m := MailgunMailer{
		Domain: "beginity.example", APIKey: "key-test-only", APIBase: srv.URL + "/v3",
		From: "Beginity <no-reply@beginity.example>", Timeout: 5 * time.Second,
	}
	if err := m.SendSignInCode(context.Background(), "ada@example.com", "482913", false); err != nil {
		t.Fatal(err)
	}
	if stub.path != "POST /v3/beginity.example/messages" {
		t.Fatalf("request = %q", stub.path)
	}
	if stub.user != "api" || stub.key != "key-test-only" {
		t.Fatalf("basic auth = %q:%q", stub.user, stub.key)
	}
	want := map[string]string{
		"from":       "Beginity <no-reply@beginity.example>",
		"to":         "ada@example.com",
		"subject":    "Your Beginity sign-in code",
		"o:tracking": "no",
	}
	for k, v := range want {
		if stub.form[k] != v {
			t.Fatalf("form[%s] = %q, want %q", k, stub.form[k], v)
		}
	}
	if !strings.Contains(stub.form["text"], "482913") || !strings.Contains(stub.form["html"], "482913") {
		t.Fatal("the code is missing from the text or HTML body")
	}
}

func TestMailgunMailerReportsFailuresWithoutTheKey(t *testing.T) {
	stub := &mailgunStub{status: http.StatusForbidden}
	srv := stub.server(t)
	m := MailgunMailer{Domain: "beginity.example", APIKey: "key-test-only", APIBase: srv.URL + "/v3", From: "no-reply@beginity.example", Timeout: 5 * time.Second}
	err := m.SendSignInCode(context.Background(), "ada@example.com", "482913", true)
	if err == nil {
		t.Fatal("a rejected request was reported as sent")
	}
	if strings.Contains(err.Error(), "key-test-only") {
		t.Fatalf("error leaks the API key: %v", err)
	}
}

func TestMailgunMailerRejectsHeaderInjection(t *testing.T) {
	stub := &mailgunStub{}
	srv := stub.server(t)
	m := MailgunMailer{Domain: "beginity.example", APIKey: "key-test-only", APIBase: srv.URL + "/v3", From: "no-reply@beginity.example"}
	if err := m.SendSignInCode(context.Background(), "ada@example.com\r\nBcc: x@example.com", "482913", false); err == nil {
		t.Fatal("an address with a line break was accepted")
	}
	if stub.path != "" {
		t.Fatal("a request was sent for an address with a line break")
	}
}
