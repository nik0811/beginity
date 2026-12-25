package app_test

// Pictures and video the vision model held or refused, and the reasoning model's second
// look at held text. The media worker's side (sampling frames, asking the model) is tested
// in internal/media; here the verdict arrives the way it does in production, signed inside
// the upload receipt.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/beginity/backend/internal/app"
	"github.com/beginity/backend/internal/grant"
	"github.com/google/uuid"
)

// flagged issues a receipt for asset carrying the visual check's outcome ("" for a clean
// upload). age moves the issue time into the past, to stand in for a receipt that has
// been waiting on a staff decision.
func (e *env) flagged(u *user, asset, kind, review, category, reason string, age time.Duration) string {
	e.t.Helper()
	signer := e.receipts
	if age > 0 {
		signer = signer.WithClock(func() time.Time { return time.Now().Add(-age) })
	}
	tok, _, err := signer.Issue(grant.Claims{Subject: u.ID, Scope: grant.ScopeReceipt, AssetID: asset, Kind: kind, Duration: 8000,
		Review: review, ReviewCategory: category, ReviewReason: reason}, 10*time.Minute)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

type visualCase struct {
	ID, Surface, Decision, Category, Reason, Status string
	Author                                          struct{ Username string }
	Media                                           *struct {
		ID, Kind  string
		Image     *struct{ URL string }
		PlayGrant *string
	}
}

func (e *env) visualCases(staff *user, status, asset string) *visualCase {
	e.t.Helper()
	var page struct{ Items []visualCase }
	e.ok(staff, `query($s:ModerationCaseStatus!){ moderationCases(status:$s, page:{first:50}){ items { id surface decision category reason status author { username } media { id kind image { url } playGrant } } } }`,
		map[string]any{"s": status}, "moderationCases", &page)
	for i := range page.Items {
		if m := page.Items[i].Media; m != nil && m.ID == asset {
			return &page.Items[i]
		}
	}
	return nil
}

const (
	setAvatar    = `mutation($r:String!){ setProfileImage(kind: AVATAR, receipt:$r){ id } }`
	publishMedia = `mutation($i:PublishMediaInput!){ publishMedia(input:$i){ id } }`
	decide       = `mutation($id:ID!,$a:Boolean!){ decideModerationCase(id:$id, approve:$a) }`
)

func TestVisualCheckHoldsRefusesAndStaffDecide(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, mod := e.user("alice"), e.user("mod")
	e.db.Exec(ctx, `UPDATE users SET role = 'moderator' WHERE id = $1`, mod.ID)
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := e.db.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	publish := func(receipt, title string) map[string]any {
		return map[string]any{"i": map[string]any{"receipt": receipt, "title": title, "visibility": "PUBLIC"}}
	}

	// ---- A profile photo the model was unsure about ----
	avatar := uuid.NewString()
	held := e.flagged(alice, avatar, "avatar", "review", "swimwear", "Revealing clothing, not sure it fits.", 0)
	r := e.q(alice, setAvatar, map[string]any{"r": held})
	if r.kind() != "validation" || !strings.Contains(r.Errors[0].Message, "quick check by our team") {
		t.Fatalf("a held photo must tell the member it is waiting: %+v", r.Errors)
	}
	if count(`SELECT count(*) FROM profiles WHERE user_id = $1 AND avatar_media_id IS NOT NULL`, alice.ID) != 0 ||
		count(`SELECT count(*) FROM media_items WHERE id = $1`, avatar) != 0 {
		t.Fatal("a held photo was put on the profile")
	}
	// Trying again does not open a second case.
	e.fails(alice, "validation", setAvatar, map[string]any{"r": e.flagged(alice, avatar, "avatar", "review", "swimwear", "x", 0)})
	if n := count(`SELECT count(*) FROM moderation_cases WHERE media_id = $1`, avatar); n != 1 {
		t.Fatalf("%d cases for one upload", n)
	}
	// Staff see the photo itself; nobody else can reach it.
	c := e.visualCases(mod, "OPEN", avatar)
	if c == nil || c.Surface != "profile_image" || c.Decision != "hold" || c.Category != "swimwear" || c.Author.Username != alice.Username ||
		c.Media.Kind != "AVATAR" || c.Media.Image == nil || !strings.Contains(c.Media.Image.URL, "/v1/img/"+avatar+"/s512?g=") || c.Media.PlayGrant != nil {
		t.Fatalf("held photo in the staff queue: %+v", c)
	}
	e.fails(alice, "forbidden", `{ moderationCases(status: OPEN) { items { id media { id } } } }`, nil)

	// Days pass before staff decide: the receipt kept with the case has long expired.
	old := e.flagged(alice, avatar, "avatar", "review", "swimwear", "x", 72*time.Hour)
	if _, err := e.db.Exec(ctx, `UPDATE moderation_cases SET payload = jsonb_set(payload, '{in,receipt}', to_jsonb($2::text)) WHERE id = $1`, c.ID, old); err != nil {
		t.Fatal(err)
	}
	// A member cannot use an expired receipt themselves, flagged or not.
	e.fails(alice, "validation", setAvatar, map[string]any{"r": e.flagged(alice, uuid.NewString(), "avatar", "", "", "", 72*time.Hour)})
	// Approval puts the photo on the profile without the member doing anything.
	var ok bool
	e.ok(mod, decide, map[string]any{"id": c.ID, "a": true}, "decideModerationCase", &ok)
	if count(`SELECT count(*) FROM profiles WHERE user_id = $1 AND avatar_media_id = $2`, alice.ID, avatar) != 1 {
		t.Fatal("the approved photo is not on the profile")
	}
	if !has(e.notifications(alice), "profile photo was reviewed and approved") {
		t.Fatalf("author not told: %v", e.notifications(alice))
	}
	// The same upload is now simply allowed.
	e.ok(alice, setAvatar, map[string]any{"r": e.flagged(alice, avatar, "avatar", "review", "swimwear", "x", 0)}, "", nil)

	// ---- A video the model was unsure about, rejected by staff ----
	clip := uuid.NewString()
	e.fails(alice, "validation", publishMedia, publish(e.flagged(alice, clip, "short", "review", "politics", "A rally is visible.", 0), "Our demo day"))
	vc := e.visualCases(mod, "OPEN", clip)
	if vc == nil || vc.Surface != "media" || vc.Media.Kind != "SHORT" || vc.Media.PlayGrant == nil || *vc.Media.PlayGrant == "" ||
		vc.Media.Image == nil || !strings.Contains(vc.Media.Image.URL, "/poster?g=") {
		t.Fatalf("held video in the staff queue: %+v", vc)
	}
	// The grant lets this moderator, and only for this upload, play it.
	if g, err := e.grants.Verify(*vc.Media.PlayGrant); err != nil || g.Subject != mod.ID || g.AssetID != clip || g.Scope != grant.ScopePlay {
		t.Fatalf("staff play grant: %+v %v", g, err)
	}
	e.ok(mod, decide, map[string]any{"id": vc.ID, "a": false}, "decideModerationCase", &ok)
	if count(`SELECT count(*) FROM media_outbox WHERE asset_id = $1 AND action = 'delete'`, clip) != 1 {
		t.Fatal("a rejected upload was not queued for deletion")
	}
	if count(`SELECT count(*) FROM media_items WHERE id = $1`, clip) != 0 {
		t.Fatal("a rejected upload was published")
	}
	if !has(e.notifications(alice), "upload was reviewed and not approved") {
		t.Fatalf("author not told of the rejection: %v", e.notifications(alice))
	}
	// Sending the same upload again gets the same answer and no new case.
	e.fails(alice, "validation", publishMedia, publish(e.flagged(alice, clip, "short", "review", "politics", "x", 0), "Our demo day"))
	if n := count(`SELECT count(*) FROM moderation_cases WHERE media_id = $1`, clip); n != 1 {
		t.Fatalf("%d cases after resubmitting a rejected upload", n)
	}

	// ---- A picture the model refused outright ----
	nude := uuid.NewString()
	r = e.q(alice, publishMedia, publish(e.flagged(alice, nude, "image", "block", "sexual", "Sexual content is not allowed.", 0), ""))
	if r.kind() != "validation" || !strings.Contains(r.Errors[0].Message, "Sexual content is not allowed.") {
		t.Fatalf("a refused picture must say why: %+v", r.Errors)
	}
	bc := e.visualCases(mod, "BLOCKED", nude)
	if bc == nil || bc.Decision != "block" || bc.Media.Kind != "IMAGE" || !strings.Contains(bc.Media.Image.URL, "/w800?g=") {
		t.Fatalf("refused picture in the staff queue: %+v", bc)
	}
	if e.visualCases(mod, "OPEN", nude) != nil {
		t.Fatal("a refused picture is also waiting as held")
	}
	// Staff can overturn a refusal the model got wrong: the picture is then published.
	wrong := uuid.NewString()
	e.fails(alice, "validation", publishMedia, publish(e.flagged(alice, wrong, "image", "block", "violence", "Looks violent.", 0), ""))
	e.ok(mod, decide, map[string]any{"id": e.visualCases(mod, "BLOCKED", wrong).ID, "a": true}, "decideModerationCase", &ok)
	if count(`SELECT count(*) FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published'`, wrong, alice.ID) != 1 {
		t.Fatal("an overturned refusal was not published")
	}
	// A refusal nobody overturns is kept for a while, then the file is deleted and the
	// case stays as a record without it.
	if n, err := e.app.PurgeRefusedMedia(ctx); err != nil || count(`SELECT count(*) FROM media_outbox WHERE asset_id = $1`, nude) != 0 {
		t.Fatalf("a fresh refusal was purged (%d, %v)", n, err)
	}
	e.db.Exec(ctx, `UPDATE moderation_cases SET created_at = now() - interval '8 days' WHERE media_id = $1`, nude)
	if _, err := e.app.PurgeRefusedMedia(ctx); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM media_outbox WHERE asset_id = $1 AND action = 'delete'`, nude) != 1 {
		t.Fatal("an old refusal was not queued for deletion")
	}
	if _, err := e.app.PurgeRefusedMedia(ctx); err != nil || count(`SELECT count(*) FROM media_outbox WHERE asset_id = $1`, nude) != 1 {
		t.Fatal("the same upload was queued for deletion twice")
	}
	if e.visualCases(mod, "BLOCKED", nude) != nil {
		t.Fatal("a deleted upload is still offered for preview")
	}
	// It can no longer be overturned: there is nothing left to publish.
	e.fails(mod, "notFound", decide, map[string]any{"id": bc.ID, "a": true})

	// ---- Text checks never decide a picture ----
	// The vision model was down when this was uploaded. When the text model comes back
	// it rechecks held text, and must leave the picture for a person.
	blind := uuid.NewString()
	e.fails(alice, "validation", publishMedia, publish(e.flagged(alice, blind, "image", "review", "unchecked", "The automatic check could not run.", 0), ""))
	e.app.Screener = &keywordScreener{}
	e.app.SecondScreener = screenerFunc(func(context.Context, string, string) (app.Verdict, error) {
		return app.Verdict{Decision: "allow", Model: "reasoning-test"}, nil
	})
	if _, err := e.app.RecheckUnchecked(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.SecondLook(ctx); err != nil {
		t.Fatal(err)
	}
	if e.visualCases(mod, "OPEN", blind) == nil || count(`SELECT count(*) FROM media_items WHERE id = $1`, blind) != 0 {
		t.Fatal("a text model approved a picture nobody has looked at")
	}
	e.app.Screener, e.app.SecondScreener = nil, nil

	// ---- Clean uploads are untouched ----
	e.ok(alice, publishMedia, publish(e.flagged(alice, uuid.NewString(), "image", "", "", "", 0), ""), "", nil)

	// ---- Deleting the account takes uploads still in the queue with it ----
	bob := e.user("bob")
	pending := uuid.NewString()
	e.fails(bob, "validation", publishMedia, publish(e.flagged(bob, pending, "image", "review", "unsure", "x", 0), ""))
	e.ok(bob, `mutation($e:String!){ deleteAccount(confirmEmail:$e) }`, map[string]any{"e": bob.Email}, "", nil)
	if count(`SELECT count(*) FROM media_outbox WHERE asset_id = $1 AND action = 'delete'`, pending) != 1 {
		t.Fatal("an upload waiting for review survived its owner's account")
	}
	record(t, map[string]any{"refusedMediaRetentionDays": int(app.RefusedMediaRetention.Hours() / 24)})
}

func TestReasoningModelTakesASecondLook(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice := e.user("alice")
	e.app.Screener = &keywordScreener{} // holds anything mentioning "weekend"
	asked, down := 0, false
	e.app.SecondScreener = screenerFunc(func(_ context.Context, _ string, text string) (app.Verdict, error) {
		asked++
		switch {
		case down:
			return app.Verdict{}, errors.New("reasoning model busy")
		case strings.Contains(text, "retro"):
			return app.Verdict{Decision: "allow", Category: "startups", Model: "reasoning-test"}, nil
		case strings.Contains(text, "party"):
			return app.Verdict{Decision: "block", Category: "off topic", Reason: "Personal social chatter is not what Beginity is for.", Model: "reasoning-test"}, nil
		}
		return app.Verdict{Decision: "hold", Category: "weak link", Reason: "The link to work is thin; a person should decide.", Model: "reasoning-test"}, nil
	})
	t.Cleanup(func() { e.app.Screener, e.app.SecondScreener = nil, nil })
	const create = `mutation($i:PostInput!){ createPost(input:$i){ id } }`
	bodies := map[string]string{
		"allow": "Our weekend retro on the failed launch " + e.run,
		"block": "Huge weekend party at mine " + e.run,
		"hold":  "Thoughts from the weekend " + e.run,
	}
	for _, b := range bodies {
		e.ok(alice, create, map[string]any{"i": map[string]any{"body": b, "audience": "PUBLIC"}}, "", nil) // saved as pending
	}
	state := func(body string) (status, category, reason string, looked bool) {
		t.Helper()
		if err := e.db.QueryRow(ctx, `SELECT status, category, reason, second_look_at IS NOT NULL FROM moderation_cases WHERE author_id = $1 AND content = $2`, alice.ID, body).
			Scan(&status, &category, &reason, &looked); err != nil {
			t.Fatal(err)
		}
		return
	}
	posted := func(body string) (n int) {
		e.db.QueryRow(ctx, `SELECT count(*) FROM posts WHERE author_id = $1 AND body = $2 AND status = 'published'`, alice.ID, body).Scan(&n)
		return n
	}

	// While the reasoning model cannot be reached nothing changes, and it is tried again later.
	down = true
	if n, err := e.app.SecondLook(ctx); n != 0 || err != nil {
		t.Fatalf("model down: settled %d, %v", n, err)
	}
	if st, _, _, looked := state(bodies["allow"]); st != "open" || looked {
		t.Fatalf("a case was marked as looked at while the model was down: %s %v", st, looked)
	}
	down, asked = false, 0

	settled, err := e.app.SecondLook(ctx)
	if err != nil || settled < 2 {
		t.Fatalf("second look settled %d cases, %v", settled, err)
	}
	// What it allows goes live without a person, and the author is told.
	if st, cat, _, _ := state(bodies["allow"]); st != "approved" || cat != "second look" || posted(bodies["allow"]) != 1 {
		t.Fatalf("allowed on second look: %s/%s, posted %d", st, cat, posted(bodies["allow"]))
	}
	if !has(e.notifications(alice), "checked again and approved") {
		t.Fatalf("author not told: %v", e.notifications(alice))
	}
	// What it refuses is refused, with its reason, and staff can still overturn that.
	if st, _, reason, _ := state(bodies["block"]); st != "blocked" || !strings.Contains(reason, "social chatter") || posted(bodies["block"]) != 0 {
		t.Fatalf("refused on second look: %s %q", st, reason)
	}
	// What it is also unsure about stays with staff, carrying its fuller explanation.
	if st, cat, reason, looked := state(bodies["hold"]); st != "open" || cat != "weak link" || !strings.Contains(reason, "a person should decide") || !looked || posted(bodies["hold"]) != 0 {
		t.Fatalf("still unsure: %s/%s %q looked=%v", st, cat, reason, looked)
	}
	// Each case gets one second look, not one a minute.
	before := asked
	if n, _ := e.app.SecondLook(ctx); n != 0 || asked != before {
		t.Fatalf("cases were looked at again: settled %d, asked %d more times", n, asked-before)
	}
}

// Content the model could not look at yet is queued, not failed: the member is told so,
// and it is published (or refused) on its own once the model has answered.
func TestContentWaitsForAModelThatIsAwayAndIsSettledAutomatically(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice := e.user("alice")
	const queued = "in the queue for an automatic check"
	publish := func(asset string) resp {
		return e.q(alice, publishMedia, map[string]any{"i": map[string]any{
			"receipt": e.flagged(alice, asset, "image", "review", "unchecked", "The automatic check could not run yet.", 0), "title": "", "visibility": "PUBLIC"}})
	}
	// Five uploads made while the vision model was away, and what it will say about each.
	clean, bad, unsure, unseen, gone := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	verdicts := map[string]string{
		clean:  `{"check":"allow","category":"","reason":""}`,
		bad:    `{"check":"block","category":"sexual","reason":"Sexual content is not allowed."}`,
		unsure: `{"check":"review","category":"swimwear","reason":"Revealing clothing."}`,
		unseen: `{"check":"review","category":"unchecked","reason":"The automatic check could not run yet."}`,
	}
	for _, asset := range []string{clean, bad, unsure, unseen, gone} {
		r := publish(asset)
		if r.kind() != "validation" || !strings.Contains(r.Errors[0].Message, queued) {
			t.Fatalf("an upload the model has not seen must be queued, not failed: %+v", r.Errors)
		}
	}
	// Asking again while it waits gives the same answer and no second case.
	if r := publish(clean); !strings.Contains(r.Errors[0].Message, queued) {
		t.Fatalf("resubmitting a queued upload: %+v", r.Errors)
	}
	state := func(asset string) (status, category string) {
		t.Helper()
		if err := e.db.QueryRow(ctx, `SELECT status, category FROM moderation_cases WHERE media_id = $1`, asset).Scan(&status, &category); err != nil {
			t.Fatalf("case for %s: %v", asset, err)
		}
		return
	}
	published := func(asset string) (n int) {
		e.db.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE id = $1 AND status = 'published'`, asset).Scan(&n)
		return n
	}
	// The media service, as the core API sees it: only a manage grant for that owner's
	// upload gets an answer.
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		asset := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/assets/"), "/review")
		c, err := e.grants.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil || c.Scope != grant.ScopeManage || c.AssetID != asset {
			t.Errorf("the core API asked without a proper grant: %+v %v", c, err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		v, ok := verdicts[asset]
		if !ok { // "gone", and anything left over from other test runs in this database
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if c.Subject != alice.ID {
			t.Errorf("the grant for %s names %s, not the uploader", asset, c.Subject)
		}
		w.Write([]byte(`{"success":true,"data":` + v + `}`))
	}))
	// While the media service cannot be reached nothing changes.
	srv.Close()
	if n, err := e.app.RecheckUncheckedMedia(ctx, http.DefaultClient, srv.URL); n != 0 || err != nil {
		t.Fatalf("media service away: settled %d, %v", n, err)
	}
	if st, cat := state(clean); st != "open" || cat != "unchecked" {
		t.Fatalf("a case changed while the media service was away: %s/%s", st, cat)
	}
	srv = httptest.NewServer(srv.Config.Handler)
	defer srv.Close()

	// A few passes: the shared test database can hold older cases ahead of these in the queue.
	settled := 0
	for pass := 0; pass < 10 && published(clean) == 0; pass++ {
		n, err := e.app.RecheckUncheckedMedia(ctx, http.DefaultClient, srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		settled += n
	}
	if settled < 2 || asked == 0 {
		t.Fatalf("recheck settled %d cases after %d requests", settled, asked)
	}
	// Passed: published as the member sent it, with no staff work, and they are told.
	if st, cat := state(clean); st != "approved" || cat != "rechecked" || published(clean) != 1 {
		t.Fatalf("clean upload: %s/%s, published %d", st, cat, published(clean))
	}
	if !has(e.notifications(alice), "checked and approved") {
		t.Fatalf("author not told: %v", e.notifications(alice))
	}
	// Refused: not published, and the member is told why.
	if st, cat := state(bad); st != "blocked" || cat != "sexual" || published(bad) != 0 {
		t.Fatalf("refused upload: %s/%s", st, cat)
	}
	if !has(e.notifications(alice), "Sexual content is not allowed.") {
		t.Fatalf("author not told of the refusal: %v", e.notifications(alice))
	}
	// Unsure: now a real question for staff, with the model's reason.
	if st, cat := state(unsure); st != "open" || cat != "swimwear" || published(unsure) != 0 {
		t.Fatalf("unsure upload: %s/%s", st, cat)
	}
	// Still not seen: keeps waiting, and is asked about again next time.
	if st, cat := state(unseen); st != "open" || cat != "unchecked" {
		t.Fatalf("unseen upload: %s/%s", st, cat)
	}
	// Deleted meanwhile: closed, nothing published.
	if st, _ := state(gone); st != "rejected" || published(gone) != 0 {
		t.Fatalf("deleted upload: %s", st)
	}
	// The member who tries the refused upload again gets the refusal, not the queue.
	if r := publish(bad); !strings.Contains(r.Errors[0].Message, "Sexual content is not allowed.") {
		t.Fatalf("resubmitting a refused upload: %+v", r.Errors)
	}

	// Text works the same way: a model that is away queues the post, it does not fail it.
	// The author is not even told to wait: the post is saved where only they see it.
	down := &keywordScreener{down: true}
	e.app.Screener = down
	t.Cleanup(func() { e.app.Screener = nil })
	body := "We shipped our beta to 40 design partners " + e.run
	var made struct {
		ID      string
		Pending bool
	}
	e.ok(alice, `mutation($i:PostInput!){ createPost(input:$i){ id pending } }`, map[string]any{"i": map[string]any{"body": body, "audience": "PUBLIC"}}, "createPost", &made)
	var waiting int
	e.db.QueryRow(ctx, `SELECT count(*) FROM posts WHERE id = $1 AND status = 'pending'`, made.ID).Scan(&waiting)
	if !made.Pending || waiting != 1 {
		t.Fatalf("a post written while the text model is away must be saved as pending: %+v, rows %d", made, waiting)
	}
	down.down = false
	if n, err := e.app.RecheckUnchecked(ctx); err != nil || n < 1 {
		t.Fatalf("text recheck: %d %v", n, err)
	}
	var live int
	e.db.QueryRow(ctx, `SELECT count(*) FROM posts WHERE author_id = $1 AND body = $2 AND status = 'published'`, alice.ID, body).Scan(&live)
	if live != 1 {
		t.Fatal("the queued post was not published once the model answered")
	}
}

// A podcast has nothing to look at. What the audio check heard arrives the same way, and
// staff get something to play, and are told where in the recording to listen.
func TestPodcastTheAudioCheckRefusedReachesStaffWithSomethingToPlay(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, mod := e.user("alice"), e.user("mod")
	e.db.Exec(ctx, `UPDATE users SET role = 'moderator' WHERE id = $1`, mod.ID)
	episode := uuid.NewString()
	heard := "Between 5:00 and 10:00: The recording advertises betting tips."
	input := func() map[string]any {
		return map[string]any{"i": map[string]any{"receipt": e.flagged(alice, episode, "podcast", "block", "gambling", heard, 0),
			"title": "Founder stories, episode 12", "visibility": "PUBLIC"}}
	}
	r := e.q(alice, publishMedia, input())
	if r.kind() != "validation" || !strings.Contains(r.Errors[0].Message, heard) {
		t.Fatalf("the member must be told what was heard and where: %+v", r.Errors)
	}
	var n int
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE id = $1`, episode).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused episode was published: %d %v", n, err)
	}
	c := e.visualCases(mod, "BLOCKED", episode)
	if c == nil || c.Surface != "media" || c.Decision != "block" || c.Category != "gambling" || c.Reason != heard ||
		c.Media.Kind != "PODCAST" || c.Media.Image != nil || c.Media.PlayGrant == nil || *c.Media.PlayGrant == "" {
		t.Fatalf("refused episode in the staff queue: %+v", c)
	}
	// Staff listen, disagree with the model, and overturn it: the episode goes live.
	var ok bool
	e.ok(mod, decide, map[string]any{"id": c.ID, "a": true}, "decideModerationCase", &ok)
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE id = $1 AND kind = 'podcast'`, episode).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the approved episode is not published: %d %v", n, err)
	}
}
