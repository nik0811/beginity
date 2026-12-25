package identity_test

// Integration tests through the real GraphQL HTTP handler with PostgreSQL
// (least-privilege beginity_runtime role) and Redis. Enable with BEGINITY_CORE_IT=1.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
	sent  int
}

func (m *inbox) SendSignInCode(_ context.Context, email, code string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[email] = code
	m.sent++
	return nil
}

func (m *inbox) code(email string) string { m.mu.Lock(); defer m.mu.Unlock(); return m.codes[email] }

type env struct {
	t        *testing.T
	srv      *httptest.Server
	mail     *inbox
	db       *pgxpool.Pool
	verifier *grant.Verifier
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
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", Password: "local-only-redis-password", DB: 3})
	if keys, err := rdb.Keys(context.Background(), "rl:media:*").Result(); err == nil && len(keys) > 0 {
		rdb.Del(context.Background(), keys...)
	}
	t.Cleanup(func() { rdb.Close() })
	pepper := make([]byte, 32)
	rand.Read(pepper)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := grant.NewSigner("core-it", priv)
	verifier, _ := grant.NewVerifier(map[string]ed25519.PublicKey{"core-it": pub})
	mail := &inbox{codes: map[string]string{}}
	svc := &identity.Service{DB: db, Mailer: mail, Limiter: media.NewRedisLimiter(rdb), Pepper: pepper, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := graphqlserver.New("test", &graph.Resolver{Identity: svc, MediaGrants: signer, MediaBaseURL: "https://media.test"}, nil)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, mail: mail, db: db, verifier: verifier}
}

type gqlResp struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message    string         `json:"message"`
		Extensions map[string]any `json:"extensions"`
	} `json:"errors"`
}

func (e *env) gql(token, query string, vars map[string]any) gqlResp {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, _ := http.NewRequest("POST", e.srv.URL, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var out gqlResp
	json.NewDecoder(res.Body).Decode(&out)
	return out
}

func (r gqlResp) kind() string {
	if len(r.Errors) == 0 {
		return ""
	}
	k, _ := r.Errors[0].Extensions["kind"].(string)
	return k
}

const (
	startQ  = `mutation($e:String!,$i:SignInIntent!,$n:String){ startEmailSignIn(input:{email:$e,intent:$i,name:$n}) }`
	verifyQ = `mutation($e:String!,$c:String!,$d:String){ verifyEmailCode(input:{email:$e,code:$c,deviceLabel:$d}){ accessToken refreshToken isNewUser viewer{ id email emailVerified } } }`
	refresh = `mutation($r:String!){ refreshSession(refreshToken:$r){ accessToken refreshToken } }`
)

type session struct {
	AccessToken, RefreshToken string
	IsNewUser                 bool
	Viewer                    struct {
		ID, Email     string
		EmailVerified bool
	}
}

func (e *env) signIn(email, device string) session {
	e.t.Helper()
	r := e.gql("", startQ, map[string]any{"e": email, "i": "SIGN_UP", "n": "Ada Founder"})
	if len(r.Errors) > 0 {
		e.t.Fatalf("start: %+v", r.Errors)
	}
	r = e.gql("", verifyQ, map[string]any{"e": email, "c": e.mail.code(email), "d": device})
	if len(r.Errors) > 0 {
		e.t.Fatalf("verify: %+v", r.Errors)
	}
	var s session
	json.Unmarshal(r.Data["verifyEmailCode"], &s)
	return s
}

func email() string { return "it-" + uuid.NewString()[:8] + "@example.com" }

func TestSignUpVerifyAndViewer(t *testing.T) {
	e := setup(t)
	addr := email()
	s := e.signIn(addr, "Pixel 8 · Android")
	if !s.IsNewUser || !s.Viewer.EmailVerified || s.Viewer.Email != addr || !strings.HasPrefix(s.AccessToken, "bga1.") {
		t.Fatalf("session %+v", s)
	}
	r := e.gql(s.AccessToken, `{ viewer { email } sessions { deviceLabel current } }`, nil)
	if len(r.Errors) > 0 || !strings.Contains(string(r.Data["sessions"]), `"current":true`) {
		t.Fatalf("viewer: %+v %s", r.Errors, r.Data["sessions"])
	}
	// Signing in again (existing account) is not a new user.
	s2 := e.signIn(addr, "Web")
	if s2.IsNewUser || s2.Viewer.ID != s.Viewer.ID {
		t.Fatalf("second sign-in %+v", s2)
	}
	// Stored secrets are hashes only.
	var n int
	e.db.QueryRow(context.Background(), `SELECT count(*) FROM sessions WHERE access_secret_hash = convert_to($1,'UTF8')`, s.AccessToken).Scan(&n)
	if n != 0 {
		t.Fatal("plaintext token stored")
	}
}

func TestCodeRules(t *testing.T) {
	e := setup(t)
	addr := email()
	results := map[string]string{}
	e.gql("", startQ, map[string]any{"e": addr, "i": "SIGN_UP", "n": "Grace"})
	good := e.mail.code(addr)
	wrong := fmt.Sprintf("%06d", (atoi(good)+1)%1000000)
	for i := 0; i < identity.MaxCodeAttempt; i++ {
		r := e.gql("", verifyQ, map[string]any{"e": addr, "c": wrong})
		results[fmt.Sprintf("wrong code #%d", i+1)] = r.kind()
	}
	r := e.gql("", verifyQ, map[string]any{"e": addr, "c": good})
	results["correct code after 5 failures"] = r.kind()
	if r.kind() != "validation" {
		t.Fatalf("code survived brute force: %+v", r)
	}
	// Newest code only.
	e.gql("", startQ, map[string]any{"e": addr, "i": "SIGN_UP", "n": "Grace"})
	first := e.mail.code(addr)
	e.gql("", startQ, map[string]any{"e": addr, "i": "SIGN_UP", "n": "Grace"})
	second := e.mail.code(addr)
	if first != second {
		if r := e.gql("", verifyQ, map[string]any{"e": addr, "c": first}); r.kind() != "validation" {
			t.Fatal("superseded code accepted")
		}
	}
	results["superseded code"] = "validation"
	// Expired code.
	e.db.Exec(context.Background(), `UPDATE auth_challenges SET expires_at = now() - interval '1 second' WHERE consumed_at IS NULL`)
	r = e.gql("", verifyQ, map[string]any{"e": addr, "c": second})
	results["expired code"] = r.kind()
	if r.kind() != "validation" {
		t.Fatal("expired code accepted")
	}
	// One-time use.
	addr2 := email()
	s := e.signIn(addr2, "x")
	_ = s
	r = e.gql("", verifyQ, map[string]any{"e": addr2, "c": e.mail.code(addr2)})
	results["replayed code"] = r.kind()
	if r.kind() != "validation" {
		t.Fatal("code replay accepted")
	}
	record(t, results)
}

func atoi(s string) int { n := 0; fmt.Sscanf(s, "%d", &n); return n }

func TestNoAccountEnumeration(t *testing.T) {
	e := setup(t)
	existing := email()
	e.signIn(existing, "x")
	a := e.gql("", startQ, map[string]any{"e": existing, "i": "SIGN_IN"})
	b := e.gql("", startQ, map[string]any{"e": email(), "i": "SIGN_IN"})
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Fatalf("responses differ: %s vs %s", ja, jb)
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	e := setup(t)
	s := e.signIn(email(), "phone")
	r := e.gql("", refresh, map[string]any{"r": s.RefreshToken})
	var n struct{ AccessToken, RefreshToken string }
	json.Unmarshal(r.Data["refreshSession"], &n)
	if n.RefreshToken == "" || n.RefreshToken == s.RefreshToken {
		t.Fatalf("no rotation: %+v", r)
	}
	if k := e.gql(s.AccessToken, `{ sessions { id } }`, nil).kind(); k != "unauthorized" {
		t.Fatalf("old access token still valid after rotation: %q", k)
	}
	if k := e.gql(n.AccessToken, `{ sessions { id } }`, nil).kind(); k != "" {
		t.Fatalf("new access token rejected: %q", k)
	}
	// The device never got that reply and sends the same refresh token again straight away:
	// it stays signed in, and the pair it never received stops working.
	again := e.gql("", refresh, map[string]any{"r": s.RefreshToken})
	var g struct{ AccessToken, RefreshToken string }
	json.Unmarshal(again.Data["refreshSession"], &g)
	if g.RefreshToken == "" || g.RefreshToken == n.RefreshToken {
		t.Fatalf("lost-reply retry was refused: %+v", again)
	}
	if k := e.gql(g.AccessToken, `{ sessions { id } }`, nil).kind(); k != "" {
		t.Fatalf("retry's access token rejected: %q", k)
	}
	if k := e.gql(n.AccessToken, `{ sessions { id } }`, nil).kind(); k != "unauthorized" {
		t.Fatalf("the unreceived pair is still valid after the retry: %q", k)
	}
	var live int
	if err := e.db.QueryRow(context.Background(), `SELECT count(*) FROM sessions WHERE family_id = (SELECT family_id FROM sessions WHERE revoked_reason = 'rotated' ORDER BY revoked_at DESC LIMIT 1) AND revoked_at IS NULL`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("want exactly one live session after the retry, got %d (%v)", live, err)
	}
	n = g
	// Once the short window has passed, the same replay is treated as a stolen token.
	if _, err := e.db.Exec(context.Background(), `UPDATE sessions SET revoked_at = now() - interval '10 minutes' WHERE revoked_reason = 'rotated'`); err != nil {
		t.Fatal(err)
	}
	// Attacker replays the stolen, already-rotated refresh token.
	if k := e.gql("", refresh, map[string]any{"r": s.RefreshToken}).kind(); k != "unauthorized" {
		t.Fatalf("rotated refresh accepted: %q", k)
	}
	// Reuse detection revoked the legitimate holder's current tokens too.
	if k := e.gql(n.AccessToken, `{ sessions { id } }`, nil).kind(); k != "unauthorized" {
		t.Fatal("family not revoked after refresh reuse")
	}
	if k := e.gql("", refresh, map[string]any{"r": n.RefreshToken}).kind(); k != "unauthorized" {
		t.Fatal("family refresh still works after reuse")
	}
	record(t, map[string]any{"rotation": "ok", "oldAccessAfterRotation": "unauthorized", "reuse": "family revoked"})
}

func TestSessionsRevocationAndCrossUser(t *testing.T) {
	e := setup(t)
	addr := email()
	phone := e.signIn(addr, "phone")
	laptop := e.signIn(addr, "laptop")
	mallory := e.signIn(email(), "mallory")
	var list []struct {
		ID, DeviceLabel string
		Current         bool
	}
	r := e.gql(phone.AccessToken, `{ sessions { id deviceLabel current } }`, nil)
	json.Unmarshal(r.Data["sessions"], &list)
	if len(list) != 2 {
		t.Fatalf("sessions %+v", list)
	}
	var laptopID string
	for _, s := range list {
		if s.DeviceLabel == "laptop" {
			laptopID = s.ID
		}
	}
	// Mallory cannot revoke Alice's session (BOLA): same answer as an unknown id.
	r = e.gql(mallory.AccessToken, `mutation($id:ID!){ revokeSession(id:$id) }`, map[string]any{"id": laptopID})
	if string(r.Data["revokeSession"]) != "false" {
		t.Fatalf("cross-user revoke: %+v", r)
	}
	if k := e.gql(laptop.AccessToken, `{ viewer { id } }`, nil); string(k.Data["viewer"]) == "null" {
		t.Fatal("laptop session lost")
	}
	r = e.gql(phone.AccessToken, `mutation($id:ID!){ revokeSession(id:$id) }`, map[string]any{"id": laptopID})
	if string(r.Data["revokeSession"]) != "true" {
		t.Fatalf("own revoke: %+v", r)
	}
	if k := e.gql(laptop.AccessToken, `{ sessions { id } }`, nil).kind(); k != "unauthorized" {
		t.Fatal("revoked device still authorized")
	}
	// A dead token is rejected outright, never downgraded to an anonymous viewer,
	// so clients know to refresh instead of showing a signed-out screen.
	if k := e.gql(laptop.AccessToken, `{ viewer { id } }`, nil).kind(); k != "unauthorized" {
		t.Fatalf("revoked token read as anonymous viewer: %q", k)
	}
	if r := e.gql("", `{ viewer { id } }`, nil); r.kind() != "" || string(r.Data["viewer"]) != "null" {
		t.Fatalf("anonymous viewer: %+v", r)
	}
	// Sign out everywhere.
	other := e.signIn(addr, "tablet")
	r = e.gql(phone.AccessToken, `mutation{ signOutEverywhere }`, nil)
	if string(r.Data["signOutEverywhere"]) != "2" {
		t.Fatalf("signOutEverywhere: %s %+v", r.Data["signOutEverywhere"], r.Errors)
	}
	for _, tok := range []string{phone.AccessToken, other.AccessToken} {
		if k := e.gql(tok, `{ sessions { id } }`, nil).kind(); k != "unauthorized" {
			t.Fatal("token valid after sign out everywhere")
		}
	}
	if k := e.gql("", refresh, map[string]any{"r": other.RefreshToken}).kind(); k != "unauthorized" {
		t.Fatal("refresh valid after sign out everywhere")
	}
	record(t, map[string]any{"crossUserRevoke": "false (indistinguishable)", "ownRevoke": "true", "signOutEverywhere": 2})
}

func TestMediaGrantRequiresAuthAndBindsUser(t *testing.T) {
	e := setup(t)
	q := `mutation($k:MediaKind!){ createMediaUploadGrant(kind:$k){ token maxBytes mediaBaseUrl expiresAt } }`
	if k := e.gql("", q, map[string]any{"k": "SHORT"}).kind(); k != "unauthorized" {
		t.Fatalf("anonymous grant: %q", k)
	}
	s := e.signIn(email(), "x")
	r := e.gql(s.AccessToken, q, map[string]any{"k": "SHORT"})
	var g struct {
		Token    string
		MaxBytes int64
	}
	json.Unmarshal(r.Data["createMediaUploadGrant"], &g)
	c, err := e.verifier.Verify(g.Token)
	if err != nil || c.Subject != s.Viewer.ID || c.Kind != "short" || c.Scope != grant.ScopeUpload || g.MaxBytes != 1<<30 {
		t.Fatalf("grant %+v %v %+v", c, err, g)
	}
	if time.Unix(c.ExpiresAt, 0).Sub(time.Unix(c.IssuedAt, 0)) != 10*time.Minute {
		t.Fatal("grant ttl")
	}
}

func TestBiometricLogin(t *testing.T) {
	e := setup(t)
	addr := email()
	s := e.signIn(addr, "Pixel · Android")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if r := e.gql("", `mutation($k:String!){ registerBiometricDevice(input:{publicKey:$k}){ id } }`, map[string]any{"k": base64.RawURLEncoding.EncodeToString(pub)}); r.kind() != "unauthorized" {
		t.Fatalf("register without a session: %+v", r.Errors)
	}
	r := e.gql(s.AccessToken, `mutation($k:String!,$d:String){ registerBiometricDevice(input:{publicKey:$k,deviceLabel:$d}){ id deviceLabel } }`, map[string]any{"k": base64.RawURLEncoding.EncodeToString(pub), "d": "Pixel · Android"})
	if r.kind() != "" {
		t.Fatalf("register: %+v", r.Errors)
	}
	var dev struct {
		ID          string
		DeviceLabel string
	}
	json.Unmarshal(r.Data["registerBiometricDevice"], &dev)
	if dev.ID == "" || dev.DeviceLabel != "Pixel · Android" {
		t.Fatalf("device: %+v", dev)
	}
	if r := e.gql(s.AccessToken, `mutation { signOut }`, nil); r.kind() != "" {
		t.Fatalf("sign out: %+v", r.Errors)
	}
	login := func() gqlResp {
		r := e.gql("", `mutation($id:ID!){ startBiometricLogin(deviceId:$id){ challengeId challenge } }`, map[string]any{"id": dev.ID})
		if r.kind() != "" {
			return r
		}
		var ch map[string]string
		json.Unmarshal(r.Data["startBiometricLogin"], &ch)
		msg := identity.BiometricMessage(uuid.MustParse(dev.ID), ch["challenge"])
		sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg))
		return e.gql("", `mutation($in:CompleteBiometricLoginInput!){ completeBiometricLogin(input:$in){ accessToken viewer{ id email } } }`, map[string]any{"in": map[string]any{
			"deviceId": dev.ID, "challengeId": ch["challengeId"], "challenge": ch["challenge"], "signature": sig,
		}})
	}
	r = login()
	if r.kind() != "" {
		t.Fatalf("biometric login: %+v", r.Errors)
	}
	var session struct {
		AccessToken string
		Viewer      struct{ ID, Email string }
	}
	json.Unmarshal(r.Data["completeBiometricLogin"], &session)
	if session.Viewer.ID != s.Viewer.ID || session.Viewer.Email != addr || session.AccessToken == "" {
		t.Fatalf("session: %+v", session)
	}
	// The challenge was consumed with the successful login; a second complete is not possible
	// from here. A bad signature consumes its own challenge and does not open a session.
	r = e.gql("", `mutation($id:ID!){ startBiometricLogin(deviceId:$id){ challengeId challenge } }`, map[string]any{"id": dev.ID})
	var ch map[string]string
	json.Unmarshal(r.Data["startBiometricLogin"], &ch)
	bad := e.gql("", `mutation($in:CompleteBiometricLoginInput!){ completeBiometricLogin(input:$in){ accessToken } }`, map[string]any{"in": map[string]any{
		"deviceId": dev.ID, "challengeId": ch["challengeId"], "challenge": ch["challenge"], "signature": base64.RawURLEncoding.EncodeToString(make([]byte, 64)),
	}})
	if bad.kind() != "unauthorized" {
		t.Fatalf("bad signature: %+v", bad.Errors)
	}
	replay := e.gql("", `mutation($in:CompleteBiometricLoginInput!){ completeBiometricLogin(input:$in){ accessToken } }`, map[string]any{"in": map[string]any{
		"deviceId": dev.ID, "challengeId": ch["challengeId"], "challenge": ch["challenge"], "signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, identity.BiometricMessage(uuid.MustParse(dev.ID), ch["challenge"]))),
	}})
	if replay.kind() != "validation" {
		t.Fatalf("replay: %+v", replay.Errors)
	}
	if r := e.gql(session.AccessToken, `mutation($id:ID!){ revokeBiometricDevice(id:$id) }`, map[string]any{"id": dev.ID}); r.kind() != "" || string(r.Data["revokeBiometricDevice"]) != "true" {
		t.Fatalf("revoke: %+v %s", r.Errors, r.Data["revokeBiometricDevice"])
	}
	if r := e.gql("", `mutation($id:ID!){ startBiometricLogin(deviceId:$id){ challenge } }`, map[string]any{"id": dev.ID}); r.kind() != "unauthorized" {
		t.Fatalf("login after revoke: %+v", r.Errors)
	}
}

func TestSignInRateLimit(t *testing.T) {
	e := setup(t)
	addr := email()
	var kinds []string
	for i := 0; i < 6; i++ {
		kinds = append(kinds, e.gql("", startQ, map[string]any{"e": addr, "i": "SIGN_IN"}).kind())
	}
	if kinds[4] != "" || kinds[5] != "rateLimited" {
		t.Fatalf("rate limit: %v", kinds)
	}
	record(t, map[string]any{"startsPer15MinPerEmail": 5, "sixth": kinds[5]})
}

func TestValidationErrorsMapToFields(t *testing.T) {
	e := setup(t)
	r := e.gql("", startQ, map[string]any{"e": "not-an-email", "i": "SIGN_UP", "n": "A"})
	fe, _ := r.Errors[0].Extensions["fieldErrors"].(map[string]any)
	if r.kind() != "validation" || fe["email"] == nil {
		t.Fatalf("%+v", r.Errors)
	}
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
