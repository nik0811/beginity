package app_test

// Domain integration tests through the real GraphQL HTTP handler, PostgreSQL
// (beginity_runtime role) and Redis. Media receipts are signed with a test key in
// the same format the media service uses (that contract is tested in
// internal/media). Enable with BEGINITY_CORE_IT=1.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beginity/backend/graph"
	"github.com/beginity/backend/internal/app"
	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/identity"
	"github.com/beginity/backend/internal/media"
	"github.com/beginity/backend/internal/transport/graphqlserver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type inbox struct {
	mu    sync.Mutex
	codes map[string]string
}

func (m *inbox) SendSignInCode(_ context.Context, email, code string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[email] = code
	return nil
}

type env struct {
	t        *testing.T
	srv      *httptest.Server
	mail     *inbox
	db       *pgxpool.Pool
	app      *app.App
	receipts *grant.Signer
	grants   *grant.Verifier
	run      string
}

type user struct {
	ID, Username, Name, Token, Email string
}

func setup(t *testing.T) *env {
	if os.Getenv("BEGINITY_CORE_IT") != "1" {
		t.Skip("set BEGINITY_CORE_IT=1 with PostgreSQL (migrated) and Redis running")
	}
	db, err := pgxpool.New(context.Background(), "postgres://beginity_runtime:local-only-runtime-password@127.0.0.1:5432/beginity?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	// Each integration package uses its own Redis database so packages running
	// in parallel never share rate-limit counters.
	pw := os.Getenv("REDIS_PASSWORD")
	if pw == "" {
		pw = "local-only-redis-password"
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", Password: pw, DB: 2})
	t.Cleanup(func() { rdb.Close() })
	// Test Redis only: reset rate-limit windows so suites can create many users from 127.0.0.1.
	if keys, err := rdb.Keys(context.Background(), "rl:media:*").Result(); err == nil && len(keys) > 0 {
		rdb.Del(context.Background(), keys...)
	}
	pepper := make([]byte, 32)
	rand.Read(pepper)
	gpub, gpriv, _ := ed25519.GenerateKey(rand.Reader)
	rpub, rpriv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := grant.NewSigner("core-it", gpriv)
	gv, _ := grant.NewVerifier(map[string]ed25519.PublicKey{"core-it": gpub})
	rs, _ := grant.NewSignerFor("media-it", rpriv, grant.ReceiptIssuer, grant.ReceiptAudience)
	rv, _ := grant.NewVerifierFor(map[string]ed25519.PublicKey{"media-it": rpub}, grant.ReceiptIssuer, grant.ReceiptAudience)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("BEGINITY_LOG") == "1" {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	lim := media.NewRedisLimiter(rdb)
	mail := &inbox{codes: map[string]string{}}
	a := &app.App{DB: db, Grants: signer, Receipts: rv, MediaBaseURL: "https://media.test", PIIKey: pepper, Limiter: lim, Log: log}
	h := graphqlserver.New("test", &graph.Resolver{App: a, Identity: &identity.Service{DB: db, Mailer: mail, Limiter: lim, Pepper: pepper, Log: log},
		MediaGrants: signer, MediaBaseURL: "https://media.test"}, nil)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, mail: mail, db: db, app: a, receipts: rs, grants: gv, run: uuid.NewString()[:6]}
}

type resp struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func (r resp) kind() string {
	if len(r.Errors) == 0 {
		return ""
	}
	k, _ := r.Errors[0].Extensions["kind"].(string)
	if k == "" {
		return "graphql:" + r.Errors[0].Message
	}
	return k
}

func (e *env) q(u *user, query string, vars map[string]any) resp {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest("POST", e.srv.URL, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if u != nil {
		req.Header.Set("Authorization", "Bearer "+u.Token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var out resp
	json.NewDecoder(res.Body).Decode(&out)
	return out
}

// ok runs a query that must succeed and decodes data[field] into out.
func (e *env) ok(u *user, query string, vars map[string]any, field string, out any) {
	e.t.Helper()
	r := e.q(u, query, vars)
	if len(r.Errors) > 0 {
		e.t.Fatalf("query failed: %s → %+v", strings.Fields(query)[0:min(4, len(strings.Fields(query)))], r.Errors)
	}
	if out != nil {
		if err := json.Unmarshal(r.Data[field], out); err != nil {
			e.t.Fatalf("decode %s: %v (%s)", field, err, r.Data[field])
		}
	}
}

// fails asserts an error of the given kind.
func (e *env) fails(u *user, kind, query string, vars map[string]any) {
	e.t.Helper()
	r := e.q(u, query, vars)
	if r.kind() != kind {
		e.t.Fatalf("expected %q, got %q (data=%s errors=%+v)", kind, r.kind(), r.Data, r.Errors)
	}
}

// user signs up through the real email-code flow and creates a profile.
func (e *env) user(handle string) *user {
	e.t.Helper()
	uname := strings.ToLower(handle + "_" + e.run)
	email := uname + "@example.com"
	r := e.q(nil, `mutation($e:String!){ startEmailSignIn(input:{email:$e,intent:SIGN_UP,name:"Test User"}) }`, map[string]any{"e": email})
	if len(r.Errors) > 0 {
		e.t.Fatalf("start: %+v", r.Errors)
	}
	e.mail.mu.Lock()
	code := e.mail.codes[email]
	e.mail.mu.Unlock()
	var s struct {
		AccessToken string
		Viewer      struct{ ID string }
	}
	e.ok(nil, `mutation($e:String!,$c:String!){ verifyEmailCode(input:{email:$e,code:$c}){ accessToken viewer{ id } } }`, map[string]any{"e": email, "c": code}, "verifyEmailCode", &s)
	u := &user{ID: s.Viewer.ID, Username: uname, Name: strings.Title(handle), Token: s.AccessToken, Email: email}
	e.ok(u, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ id } }`, map[string]any{"i": map[string]any{
		"username": uname, "name": u.Name, "headline": handle + " builds things", "skills": []string{"Go", "Product"}, "interests": []string{"Climate", "AI"},
	}}, "upsertProfile", nil)
	e.ok(u, `mutation{ completeOnboarding { id } }`, nil, "completeOnboarding", nil)
	return u
}

func (e *env) connect(a, b *user) {
	e.t.Helper()
	e.ok(a, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": b.ID}, "", nil)
	e.ok(b, `mutation($u:ID!){ respondToConnection(userId:$u, accept:true){ connection } }`, map[string]any{"u": a.ID}, "", nil)
}

// receipt simulates the media service's ownership receipt for a processed asset.
func (e *env) receipt(u *user, kind string) (string, string) {
	asset := uuid.NewString()
	tok, _, err := e.receipts.Issue(grant.Claims{Subject: u.ID, Scope: grant.ScopeReceipt, AssetID: asset, Kind: kind, Duration: 42000}, 10*time.Minute)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok, asset
}

func (e *env) post(u *user, body, audience string, group *string) string {
	e.t.Helper()
	in := map[string]any{"body": body, "audience": audience}
	if group != nil {
		in["groupId"] = *group
	}
	var p struct{ ID string }
	e.ok(u, `mutation($i:PostInput!){ createPost(input:$i){ id } }`, map[string]any{"i": in}, "createPost", &p)
	return p.ID
}

func (e *env) canSeePost(u *user, id string) bool {
	e.t.Helper()
	r := e.q(u, `query($id:ID!){ post(id:$id){ id } }`, map[string]any{"id": id})
	if len(r.Errors) > 0 {
		e.t.Fatalf("post query: %+v", r.Errors)
	}
	return string(r.Data["post"]) != "null"
}

func (e *env) notifications(u *user) []string {
	var page struct{ Items []struct{ Kind, Text string } }
	e.ok(u, `{ notifications(page:{first:50}){ items { kind text } } }`, nil, "notifications", &page)
	var out []string
	for _, n := range page.Items {
		out = append(out, n.Kind+": "+n.Text)
	}
	return out
}

func has(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func record(t *testing.T, result any) {
	path := os.Getenv("BEGINITY_EVIDENCE_FILE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	json.NewEncoder(f).Encode(map[string]any{"test": t.Name(), "result": result})
}

var _ = fmt.Sprintf
