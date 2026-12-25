package httpmiddleware

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestCORSAllowsOnlyConfiguredOrigin(t *testing.T) {
	handler := CORS([]string{"https://app.example"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	allowed := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	allowed.Header.Set("Origin", "https://app.example")
	allowedResponse := httptest.NewRecorder()
	handler.ServeHTTP(allowedResponse, allowed)
	if allowedResponse.Code != http.StatusNoContent {
		t.Fatalf("allowed origin status = %d", allowedResponse.Code)
	}
	if got := allowedResponse.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("allowed origin response header = %q", got)
	}

	denied := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	denied.Header.Set("Origin", "https://attacker.example")
	deniedResponse := httptest.NewRecorder()
	handler.ServeHTTP(deniedResponse, denied)
	if deniedResponse.Code != http.StatusForbidden {
		t.Fatalf("untrusted origin status = %d, want %d", deniedResponse.Code, http.StatusForbidden)
	}
}

func TestCORSPreflightDoesNotAllowCredentials(t *testing.T) {
	handler := CORS([]string{"https://app.example"})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("preflight should not reach the next handler")
	}))
	request := httptest.NewRequest(http.MethodOptions, "/graphql", nil)
	request.Header.Set("Origin", "https://app.example")
	request.Header.Set("Access-Control-Request-Method", "POST")
	request.Header.Set("Access-Control-Request-Headers", "content-type")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", response.Code)
	}
	if response.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("CORS must not enable credentials before a cookie/CSRF design exists")
	}
}

func TestBodyLimitRejectsOversizedRequest(t *testing.T) {
	handler := BodyLimit(4)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader("12345"))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d", response.Code)
	}
}

func TestRequestIDIsGeneratedAndAddedToContext(t *testing.T) {
	const untrustedID = "caller-controlled"
	handler := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RequestIDFromContext(r.Context()) == "" {
			t.Fatal("request ID missing from request context")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, "/health/live", nil)
	request.Header.Set("X-Request-ID", untrustedID)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Header().Get("X-Request-ID") == "" || response.Header().Get("X-Request-ID") == untrustedID {
		t.Fatal("server must generate its own request ID")
	}
}

func TestSecurityHeadersAreSet(t *testing.T) {
	handler := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	for name, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
		"Cache-Control":          "no-store",
	} {
		if got := response.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestRecoveryDoesNotWritePanicDetails(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := Recover(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("secret panic detail")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("recovered panic status = %d", response.Code)
	}
	if strings.Contains(response.Body.String(), "secret panic detail") {
		t.Fatal("panic details must not reach clients")
	}
}

func TestClientIPTrustedProxyChain(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}
	cases := []struct {
		name, remote string
		xff          []string
		want         string
	}{
		{"untrusted peer ignores header", "203.0.113.9:5000", []string{"1.2.3.4"}, "203.0.113.9"},
		{"trusted peer, one hop", "10.1.2.3:443", []string{"198.51.100.7"}, "198.51.100.7"},
		{"client-prepended spoof is skipped", "10.1.2.3:443", []string{"6.6.6.6, 198.51.100.7"}, "198.51.100.7"},
		{"bff then load balancer", "10.0.0.5:443", []string{"198.51.100.7, 127.0.0.1"}, "198.51.100.7"},
		{"multiple header lines", "10.0.0.5:443", []string{"6.6.6.6", "198.51.100.7, 10.9.9.9"}, "198.51.100.7"},
		{"all trusted falls back to leftmost", "10.0.0.5:443", []string{"10.0.0.1"}, "10.0.0.1"},
		{"malformed stops walk", "10.0.0.5:443", []string{"198.51.100.7, garbage"}, "10.0.0.5"},
		{"ipv4-mapped peer", "[::ffff:10.0.0.5]:443", []string{"198.51.100.7"}, "198.51.100.7"},
		{"no header", "127.0.0.1:1", nil, "127.0.0.1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/graphql", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := ClientIP(r, trusted); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "10.0.0.5:1"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := ClientIP(r, nil); got != "10.0.0.5" {
		t.Errorf("no trusted proxies must use the socket: %s", got)
	}
}

func TestRecoveryLogsWhatPanickedAndWhere(t *testing.T) {
	var logged strings.Builder
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	handler := Recover(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("nil map in feed resolver")
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	out := logged.String()
	if !strings.Contains(out, "nil map in feed resolver") || !strings.Contains(out, "middleware_test.go") {
		t.Fatalf("the log must carry the panic value and a stack, got: %s", out)
	}
	if strings.Contains(response.Body.String(), "nil map") {
		t.Fatal("panic details must not reach clients")
	}
}

type recordedMetrics struct {
	counts   map[string]int
	observed map[string]int
}

func (m *recordedMetrics) Inc(name string, labels ...string) {
	m.counts[name+" "+strings.Join(labels, ",")]++
}

func (m *recordedMetrics) Observe(name string, _ float64, labels ...string) {
	m.observed[name+" "+strings.Join(labels, ",")]++
}

func TestMetricsCountByRouteAndStatusWithBoundedLabels(t *testing.T) {
	rec := &recordedMetrics{counts: map[string]int{}, observed: map[string]int{}}
	handler := Metrics(rec)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	for _, path := range []string{"/graphql", "/graphql", "/wp-login.php", "/.env"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
	}
	if rec.counts["api_http_requests_total route,/graphql,status,200"] != 2 {
		t.Fatalf("graphql requests not counted: %v", rec.counts)
	}
	// Scanner paths share one label, so they cannot create a series each.
	if rec.counts["api_http_requests_total route,other,status,404"] != 2 || len(rec.counts) != 2 {
		t.Fatalf("unknown paths must share one series: %v", rec.counts)
	}
	if rec.observed["api_http_request_duration_seconds route,/graphql"] != 2 {
		t.Fatalf("durations not recorded: %v", rec.observed)
	}
}
