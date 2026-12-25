package graphqlserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/beginity/backend/graph"
	"github.com/beginity/backend/internal/identity"
	"github.com/beginity/backend/internal/transport/httpmiddleware"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// Limiter counts requests per key in a window. The Redis limiter the API already uses fits.
type Limiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error)
}

// Option adjusts the handler New returns.
type Option func(*options)

type options struct {
	limiter Limiter
	logger  *slog.Logger
	counter Counter
}

// Counter is the part of a metrics registry the handler needs.
type Counter interface {
	Inc(name string, labels ...string)
}

// WithLogger records resolver panics (value and stack) in the server log.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithMetrics counts refused requests and recovered panics.
func WithMetrics(c Counter) Option { return func(o *options) { o.counter = c } }

// WithLimiter caps how many requests one account, or one address without an account, may
// send per minute. It is the backstop under the per-action limits: a script hammering the
// API is refused here before its query is parsed, authenticated or run.
func WithLimiter(l Limiter) Option { return func(o *options) { o.limiter = l } }

const (
	// Signed-in clients load a screenful of queries at once and poll, so the cap is generous.
	accountRequestsPerMinute = 600
	// Without a valid session there is little to do but sign in; guessing tokens counts here too.
	anonymousRequestsPerMinute = 120
)

func New(environment string, resolver *graph.Resolver, trustedProxies []netip.Prefix, opts ...Option) http.Handler {
	var cfg options
	for _, opt := range opts {
		opt(&cfg)
	}
	// A limiter that is down must not take the API down with it, so errors let the request through.
	over := func(ctx context.Context, key string, limit int) bool {
		if cfg.limiter == nil {
			return false
		}
		ok, _, err := cfg.limiter.Allow(ctx, key, limit, time.Minute)
		return err == nil && !ok
	}
	count := func(name string, labels ...string) {
		if cfg.counter != nil {
			cfg.counter.Inc(name, labels...)
		}
	}
	if resolver == nil {
		resolver = &graph.Resolver{}
	}
	server := handler.New(graph.NewExecutableSchema(graph.Config{Resolvers: resolver}))
	server.AddTransport(transport.Options{})
	server.AddTransport(transport.POST{})
	server.SetQueryCache(lru.New[*ast.QueryDocument](256))
	server.SetParserTokenLimit(5000)
	server.SetDisableSuggestion(true)
	server.Use(extension.FixedComplexityLimit(400))
	// gqlgen's default prints a resolver panic to stderr as loose text. Log it as one
	// structured event with the request id instead, and answer in the clients' error shape.
	server.SetRecoverFunc(func(ctx context.Context, v any) error {
		count("api_panics_total")
		if cfg.logger != nil {
			cfg.logger.Error("resolver panic recovered",
				"request_id", httpmiddleware.RequestIDFromContext(ctx),
				"panic", fmt.Sprint(v),
				"stack", string(debug.Stack()))
		}
		return &gqlerror.Error{Message: "Something went wrong. Try again.", Extensions: map[string]any{"kind": "server"}}
	})
	if environment == "development" {
		server.Use(extension.Introspection{})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost && r.Method != http.MethodOptions {
			w.Header().Set("Allow", "POST, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx := r.Context()
		clientIP := httpmiddleware.ClientIP(r, trustedProxies)
		ctx = graph.WithClientIP(ctx, clientIP)
		ctx = identity.WithRequestID(ctx, httpmiddleware.RequestIDFromContext(ctx))
		if r.Method == http.MethodOptions {
			server.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		signedIn := false
		if h := r.Header.Get("Authorization"); resolver != nil && resolver.Identity != nil && h != "" {
			// A presented credential must be valid. Treating a bad or expired token
			// as anonymous would hide the expiry from clients, which then never refresh.
			p, err := identity.Principal{}, error(nil)
			if len(h) <= 7 || !strings.EqualFold(h[:7], "bearer ") {
				err = identity.ErrUnauthorized
			} else {
				p, err = resolver.Identity.Authenticate(ctx, strings.TrimSpace(h[7:]))
			}
			if errors.Is(err, identity.ErrUnavailable) {
				// The database could not be asked. That is an outage, not a sign-out.
				count("api_auth_unavailable_total")
				if cfg.logger != nil {
					cfg.logger.Error("session lookup failed", "request_id", httpmiddleware.RequestIDFromContext(ctx), "error", err)
				}
				writeUnavailable(w)
				return
			}
			if err != nil {
				// Refused credentials count against the address, so tokens cannot be guessed at speed.
				if over(ctx, "edge:ip:"+clientIP, anonymousRequestsPerMinute) {
					count("api_rate_limited_total", "scope", "address")
					writeTooMany(w)
					return
				}
				count("api_unauthorized_total")
				if len(h) <= 7 || !strings.EqualFold(h[:7], "bearer ") {
					writeUnauthorized(w, "invalid_request")
				} else {
					writeUnauthorized(w, "invalid_token")
				}
				return
			}
			signedIn = true
			if over(ctx, "edge:user:"+p.UserID.String(), accountRequestsPerMinute) {
				count("api_rate_limited_total", "scope", "account")
				writeTooMany(w)
				return
			}
			ctx = identity.WithPrincipal(ctx, p)
		}
		if !signedIn && over(ctx, "edge:ip:"+clientIP, anonymousRequestsPerMinute) {
			count("api_rate_limited_total", "scope", "address")
			writeTooMany(w)
			return
		}
		server.ServeHTTP(w, r.WithContext(ctx))
	})
}

// writeTooMany answers in the shape clients already read for errors, with a hint to wait.
func writeTooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "30")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"errors":[{"message":"Too many requests. Try again shortly.","extensions":{"kind":"rateLimited"}}],"data":null}`))
}

// writeUnavailable tells clients to try again without ending their session.
func writeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"errors":[{"message":"Beginity is temporarily unavailable. Try again shortly.","extensions":{"kind":"server"}}],"data":null}`))
}

func writeUnauthorized(w http.ResponseWriter, code string) {
	w.Header().Set("WWW-Authenticate", `Bearer error="`+code+`"`)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"errors":[{"message":"Your session has expired. Sign in again.","extensions":{"kind":"unauthorized","code":"` + code + `"}}],"data":null}`))
}
