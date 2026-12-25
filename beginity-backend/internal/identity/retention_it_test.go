package identity_test

// Session clean-up, the per-address verify limit and database outages.
// Enable with BEGINITY_CORE_IT=1 (same stack as identity_it_test.go).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/beginity/backend/graph"
	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/identity"
	"github.com/beginity/backend/internal/transport/graphqlserver"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReapRemovesOnlyWhatCanNoLongerBeUsed(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	svc := &identity.Service{DB: e.db, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	// One device that refreshed twice: two retired rows and one live one, chained together.
	s := e.signIn(email(), "phone")
	var a, b struct{ AccessToken, RefreshToken string }
	json.Unmarshal(e.gql("", refresh, map[string]any{"r": s.RefreshToken}).Data["refreshSession"], &a)
	json.Unmarshal(e.gql("", refresh, map[string]any{"r": a.RefreshToken}).Data["refreshSession"], &b)
	if b.AccessToken == "" {
		t.Fatal("setup: refresh failed")
	}
	var family string
	if err := e.db.QueryRow(ctx, `SELECT family_id::text FROM sessions WHERE revoked_at IS NULL AND user_id = $1`, s.Viewer.ID).Scan(&family); err != nil {
		t.Fatal(err)
	}
	count := func(where string) (n int) {
		if err := e.db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE family_id = $1 AND `+where, family).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Freshly retired rows stay: they are what recognises a stolen token being replayed.
	if _, err := svc.Reap(ctx); err != nil {
		t.Fatal(err)
	}
	if got := count(`revoked_reason = 'rotated'`); got != 2 {
		t.Fatalf("recently rotated rows were removed: %d left, want 2", got)
	}
	// Past the retention period they go, and the live session keeps working.
	if _, err := e.db.Exec(ctx, `UPDATE sessions SET revoked_at = now() - interval '8 days' WHERE family_id = $1 AND revoked_at IS NOT NULL`, family); err != nil {
		t.Fatal(err)
	}
	// An old used code and a fresh unused one for the same person.
	if _, err := e.db.Exec(ctx, `UPDATE auth_challenges SET expires_at = now() - interval '2 days' WHERE user_id = $1 OR consumed_at IS NOT NULL`, s.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	removed, err := svc.Reap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed < 2 {
		t.Fatalf("removed %d rows, want at least the two retired sessions", removed)
	}
	if got := count(`TRUE`); got != 1 {
		t.Fatalf("%d session rows left in the family, want only the live one", got)
	}
	if k := e.gql(b.AccessToken, `{ sessions { id } }`, nil).kind(); k != "" {
		t.Fatalf("live session stopped working after clean-up: %q", k)
	}
	var next struct{ RefreshToken string }
	json.Unmarshal(e.gql("", refresh, map[string]any{"r": b.RefreshToken}).Data["refreshSession"], &next)
	if next.RefreshToken == "" {
		t.Fatal("live session could not refresh after clean-up")
	}
	// A replay of a token whose row is gone fails closed.
	if k := e.gql("", refresh, map[string]any{"r": s.RefreshToken}).kind(); k != "unauthorized" {
		t.Fatalf("deleted refresh token was accepted: %q", k)
	}
	var stale int
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM auth_challenges WHERE expires_at < now() - interval '1 day'`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("%d expired sign-in codes left (%v)", stale, err)
	}
	// An expired session goes even if nobody ever signed out of it.
	old := e.signIn(email(), "tablet")
	if _, err := e.db.Exec(ctx, `UPDATE sessions SET access_expires_at = now() - interval '31 days', refresh_expires_at = now() - interval '1 hour' WHERE user_id = $1`, old.Viewer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Reap(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE user_id = $1`, old.Viewer.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d expired sessions left (%v)", left, err)
	}
	record(t, map[string]any{"removed": removed, "retentionDays": int(identity.RevokedSessionRetention.Hours() / 24)})
}

func TestVerifyIsLimitedPerAddress(t *testing.T) {
	e := setup(t)
	// One address guessing codes for many different emails is stopped, whatever the emails.
	var last string
	for i := 0; i <= identity.VerifyPerIPLimit; i++ {
		last = e.gql("", verifyQ, map[string]any{"e": email(), "c": "000000"}).kind()
		if i < identity.VerifyPerIPLimit && last != "validation" {
			t.Fatalf("attempt %d: kind %q, want validation (wrong code)", i+1, last)
		}
	}
	if last != "rateLimited" {
		t.Fatalf("attempt %d from one address: kind %q, want rateLimited", identity.VerifyPerIPLimit+1, last)
	}
	record(t, map[string]any{"verifiesPer15MinPerAddress": identity.VerifyPerIPLimit})
}

func TestDatabaseOutageIsNotASignOut(t *testing.T) {
	e := setup(t)
	s := e.signIn(email(), "laptop")
	// A second API instance whose database has gone away.
	down, err := pgxpool.New(context.Background(), "postgres://beginity_runtime:local-only-runtime-password@127.0.0.1:5432/beginity?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	down.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := grant.NewSigner("core-it", priv)
	svc := &identity.Service{DB: down, Pepper: make([]byte, 32), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(graphqlserver.New("test", &graph.Resolver{Identity: svc, MediaGrants: signer}, nil))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(`{"query":"{ viewer { id } }"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.AccessToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	// 401 here would make every client discard a valid session during a database blip.
	if res.StatusCode != http.StatusServiceUnavailable || strings.Contains(string(body), "unauthorized") {
		t.Fatalf("status %d body %s, want 503 without an unauthorized error", res.StatusCode, body)
	}
	// The same token is still good once the database answers.
	if k := e.gql(s.AccessToken, `{ viewer { id } }`, nil).kind(); k != "" {
		t.Fatalf("token rejected by the healthy instance: %q", k)
	}
}
