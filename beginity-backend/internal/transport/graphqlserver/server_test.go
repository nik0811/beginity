package graphqlserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/beginity/backend/graph"
	"github.com/beginity/backend/internal/identity"
)

func TestGraphQLPostHealthQuery(t *testing.T) {
	server := New("production", nil, nil)
	request := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ health }"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("health query status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"health":"ok"`) {
		t.Fatalf("health query response = %s", response.Body.String())
	}
}

func TestGraphQLRejectsGETTransport(t *testing.T) {
	server := New("production", nil, nil)
	request := httptest.NewRequest(http.MethodGet, "/graphql?query=%7Bhealth%7D", nil)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want %d", response.Code, http.StatusMethodNotAllowed)
	}
}

func TestGraphQLIntrospectionIsDevelopmentOnly(t *testing.T) {
	query := `{"query":"{ __schema { queryType { name } } }"}`

	productionResponse := postQuery(New("production", nil, nil), query)
	if strings.Contains(productionResponse.Body.String(), `"queryType"`) {
		t.Fatal("production schema introspection returned schema details")
	}

	developmentResponse := postQuery(New("development", nil, nil), query)
	if !strings.Contains(developmentResponse.Body.String(), `"queryType"`) {
		t.Fatalf("development introspection response = %s", developmentResponse.Body.String())
	}
}

func postQuery(server http.Handler, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func TestGraphQLRejectsMalformedAuthorization(t *testing.T) {
	handler := New("development", &graph.Resolver{Identity: &identity.Service{}}, nil)
	for _, h := range []string{"Basic abc", "Bearer", "Token xyz"} {
		req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ viewer { id } }"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", h)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"kind":"unauthorized"`) {
			t.Fatalf("%q: status %d body %s", h, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Fatalf("%q: missing WWW-Authenticate", h)
		}
	}
}

type countingLimiter struct{ hits map[string]int }

func (l *countingLimiter) Allow(_ context.Context, key string, limit int, _ time.Duration) (bool, time.Duration, error) {
	l.hits[key]++
	return l.hits[key] <= limit, 0, nil
}

func TestGraphQLEdgeLimitRefusesAFloodFromOneAddress(t *testing.T) {
	lim := &countingLimiter{hits: map[string]int{}}
	server := New("production", nil, nil, WithLimiter(lim))
	send := func(addr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ health }"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < anonymousRequestsPerMinute; i++ {
		if rec := send("203.0.113.9:4000"); rec.Code != http.StatusOK {
			t.Fatalf("request %d within the limit got %d", i+1, rec.Code)
		}
	}
	rec := send("203.0.113.9:4001")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), `"kind":"rateLimited"`) {
		t.Fatalf("flood not refused: %d %s", rec.Code, rec.Body.String())
	}
	// Someone else is not affected.
	if rec := send("198.51.100.7:5000"); rec.Code != http.StatusOK {
		t.Fatalf("another address was refused: %d", rec.Code)
	}
	// Preflight requests are never counted.
	pre := httptest.NewRequest(http.MethodOptions, "/graphql", nil)
	pre.RemoteAddr = "203.0.113.9:4002"
	prec := httptest.NewRecorder()
	server.ServeHTTP(prec, pre)
	if prec.Code == http.StatusTooManyRequests {
		t.Fatal("preflight was rate limited")
	}
}
