package identity

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTwilioTexterPostsTheMessage(t *testing.T) {
	var gotAuth, gotTo, gotFrom, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "ACtest" || pass != "secret-token" {
			t.Errorf("basic auth user %q ok %v", user, ok)
		}
		gotAuth = pass
		if r.URL.Path != "/2010-04-01/Accounts/ACtest/Messages.json" {
			t.Errorf("path %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		vals, err := parseForm(string(body))
		if err != nil {
			t.Fatal(err)
		}
		gotTo, gotFrom, gotBody = vals["To"], vals["From"], vals["Body"]
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sid":"SM1"}`))
	}))
	defer srv.Close()

	texter := TwilioTexter{AccountSID: "ACtest", AuthToken: "secret-token", From: "+15005550006", HTTP: srv.Client()}
	// Point the client at the test server by rewriting through a transport.
	texter.HTTP.Transport = rewriteHost{base: srv.URL, next: srv.Client().Transport}
	if err := texter.SendText(context.Background(), "+14155550123", "Beginity code: 123456"); err != nil {
		t.Fatal(err)
	}
	if gotTo != "+14155550123" || gotFrom != "+15005550006" || !strings.Contains(gotBody, "123456") {
		t.Fatalf("to %q from %q body %q", gotTo, gotFrom, gotBody)
	}
	if strings.Contains(gotAuth, "logged") {
		t.Fatal("token leaked")
	}
}

func TestTwilioTexterReportsTheAPIMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"The From phone number is not a valid, SMS-capable Twilio number."}`))
	}))
	defer srv.Close()
	texter := TwilioTexter{AccountSID: "ACtest", AuthToken: "secret-token", From: "+15005550006", HTTP: srv.Client()}
	texter.HTTP.Transport = rewriteHost{base: srv.URL, next: srv.Client().Transport}
	err := texter.SendText(context.Background(), "+14155550123", "code")
	if err == nil || !strings.Contains(err.Error(), "not a valid") || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("err = %v", err)
	}
}

type rewriteHost struct {
	base string
	next http.RoundTripper
}

func (r rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u, err := url.Parse(r.base)
	if err != nil {
		return nil, err
	}
	clone.URL.Scheme = u.Scheme
	clone.URL.Host = u.Host
	next := r.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(clone)
}

func parseForm(body string) (map[string]string, error) {
	vals, err := url.ParseQuery(body)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range vals {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out, nil
}
