package app_test

// A post or comment the automatic check sets aside is saved at once, where only its author
// can see it, and the author is answered as if it had been published. It turns public when
// the case it waits on is passed, and disappears when the case is refused. The tests here
// are mostly about the other half of that promise: nobody else ever sees it.

import (
	"context"
	"strings"
	"testing"
)

const (
	createPending = `mutation($i:PostInput!){ createPost(input:$i){ id pending pendingReason canEdit } }`
	postByID      = `query($id:ID!){ post(id:$id){ id body pending pendingReason commentCount } }`
	addComment    = `mutation($p:ID!,$b:String!){ addComment(postId:$p, body:$b){ id pending pendingReason } }`
	commentsOf    = `query($p:ID!){ comments(postId:$p, page:{first:50}){ items { id body pending pendingReason } } }`
)

type madePost struct {
	ID            string
	Pending       bool
	PendingReason string
	CanEdit       bool
}

func (e *env) pendingPost(u *user, body string) madePost {
	e.t.Helper()
	var p madePost
	e.ok(u, createPending, map[string]any{"i": map[string]any{"body": body, "audience": "PUBLIC"}}, "createPost", &p)
	if !p.Pending {
		e.t.Fatalf("%q was expected to be held, but was published", body)
	}
	return p
}

// seenBy reports every way u can come across the post: by id, in the feed, on the
// author's profile, under its topic, and whether u can act on it.
func (e *env) seenBy(u, author *user, id string) (where []string) {
	topic := "pt" + e.run
	e.t.Helper()
	var one *struct{ ID string }
	e.ok(u, postByID, map[string]any{"id": id}, "post", &one)
	if one != nil {
		where = append(where, "post(id)")
	}
	var page struct{ Items []struct{ ID string } }
	in := func(name string) {
		for _, p := range page.Items {
			if p.ID == id {
				where = append(where, name)
			}
		}
	}
	for _, tab := range []string{"FOR_YOU", "FOLLOWING"} {
		page.Items = nil
		e.ok(u, `query($t:FeedTab!){ feed(tab:$t, page:{first:50}){ items { id } } }`, map[string]any{"t": tab}, "feed", &page)
		in("feed " + tab)
	}
	page.Items = nil
	e.ok(u, `query($u:String!){ userPosts(username:$u, page:{first:50}){ items { id } } }`, map[string]any{"u": author.Username}, "userPosts", &page)
	in("userPosts")
	page.Items = nil
	e.ok(u, `query($t:String!){ topicPosts(topic:$t, page:{first:50}){ items { id } } }`, map[string]any{"t": topic}, "topicPosts", &page)
	in("topicPosts")
	if r := e.q(u, commentsOf, map[string]any{"p": id}); len(r.Errors) == 0 {
		where = append(where, "comments")
	}
	if r := e.q(u, `mutation($p:ID!){ setLiked(postId:$p, liked:true){ id } }`, map[string]any{"p": id}); len(r.Errors) == 0 {
		where = append(where, "setLiked")
	}
	if r := e.q(u, `mutation($p:ID!){ setSaved(targetType: POST, targetId:$p, saved:true) }`, map[string]any{"p": id}); len(r.Errors) == 0 {
		where = append(where, "setSaved")
	}
	if r := e.q(u, addComment, map[string]any{"p": id, "b": "Nice one"}); len(r.Errors) == 0 {
		where = append(where, "addComment")
	}
	return where
}

func TestHeldPostIsSavedForItsAuthorAloneUntilItPasses(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, bob, mod := e.user("alice"), e.user("bob"), e.user("mod")
	e.db.Exec(ctx, `UPDATE users SET role = 'moderator' WHERE id = $1`, mod.ID)
	check := &keywordScreener{} // holds "weekend", refuses "election"
	e.app.Screener = check
	t.Cleanup(func() { e.app.Screener = nil })
	status := func(table, id string) (s string) {
		t.Helper()
		if err := e.db.QueryRow(ctx, `SELECT status FROM `+table+` WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return
	}
	caseFor := func(id string) (caseID, st string) {
		e.db.QueryRow(ctx, `SELECT id, status FROM moderation_cases WHERE payload->>'pending' = $1 ORDER BY created_at DESC LIMIT 1`, id).Scan(&caseID, &st)
		return
	}
	decide := func(caseID string, approve bool) {
		t.Helper()
		var ok bool
		e.ok(mod, `mutation($id:ID!,$a:Boolean!){ decideModerationCase(id:$id, approve:$a) }`, map[string]any{"id": caseID, "a": approve}, "decideModerationCase", &ok)
	}

	// ---- The author is answered as if it were posted, and sees it everywhere they would. ----
	body := "Notes from my weekend, thanks @" + bob.Username + " " + e.run
	var made madePost
	e.ok(alice, createPending, map[string]any{"i": map[string]any{"body": body, "topic": "pt" + e.run, "audience": "PUBLIC"}}, "createPost", &made)
	if made.ID == "" || !made.Pending || !made.CanEdit || status("posts", made.ID) != "pending" {
		t.Fatalf("a held post must come back as a saved, pending post: %+v (%s)", made, status("posts", made.ID))
	}
	if made.PendingReason == "" || !strings.Contains(made.PendingReason, "quick check") || !strings.Contains(made.PendingReason, "startups is unclear") {
		t.Fatalf("the author must be told why the post is held: %q", made.PendingReason)
	}
	if !has(e.notifications(alice), "not public yet") {
		t.Fatalf("the author was not told the post is waiting: %v", e.notifications(alice))
	}
	mine := e.seenBy(alice, alice, made.ID)
	for _, want := range []string{"post(id)", "feed FOR_YOU", "userPosts", "topicPosts", "comments"} {
		if !has(mine, want) {
			t.Fatalf("the author cannot find their own pending post via %s: %v", want, mine)
		}
	}
	// ---- Nobody else can reach it by any route, staff included, and nobody is told of it. ----
	for _, other := range []*user{bob, mod} {
		if where := e.seenBy(other, alice, made.ID); len(where) != 0 {
			t.Fatalf("%s reached a post that is not public yet through: %v", other.Username, where)
		}
	}
	if has(e.notifications(bob), "mentioned you") {
		t.Fatal("someone was told they were mentioned in a post they cannot see")
	}
	var trending []struct{ Label string }
	e.ok(bob, `{ topics { label } }`, nil, "topics", &trending)
	for _, tp := range trending {
		if strings.EqualFold(tp.Label, "pt"+e.run) {
			t.Fatal("a pending post's topic is counted in trending topics")
		}
	}
	// Sending the same text again gives the post it already has, not a second one.
	var twice madePost
	e.ok(alice, createPending, map[string]any{"i": map[string]any{"body": body, "topic": "pt" + e.run, "audience": "PUBLIC"}}, "createPost", &twice)
	if twice.ID != made.ID {
		t.Fatalf("the same held post sent twice made a second post: %s and %s", made.ID, twice.ID)
	}

	// ---- Staff pass it: the same post turns public, and the people it mentions are told. ----
	caseID, st := caseFor(made.ID)
	if caseID == "" || st != "open" {
		t.Fatalf("the pending post has no open case: %q %q", caseID, st)
	}
	decide(caseID, true)
	if status("posts", made.ID) != "published" {
		t.Fatalf("an approved pending post is %s", status("posts", made.ID))
	}
	var live struct {
		ID            string
		Pending       bool
		PendingReason string
	}
	e.ok(bob, postByID, map[string]any{"id": made.ID}, "post", &live)
	if live.ID != made.ID || live.Pending || live.PendingReason != "" {
		t.Fatalf("after approval others must see the same post, not pending: %+v", live)
	}
	if !has(e.notifications(bob), "mentioned you") {
		t.Fatalf("the mention was never delivered: %v", e.notifications(bob))
	}
	if !has(e.notifications(alice), "approved. It is now live.") {
		t.Fatalf("author not told: %v", e.notifications(alice))
	}

	// ---- Staff refuse one: it leaves the author's view, nobody ever saw it, and the author is told. ----
	refused := e.pendingPost(alice, "My weekend football scores "+e.run)
	caseID, _ = caseFor(refused.ID)
	decide(caseID, false)
	if status("posts", refused.ID) != "refused" {
		t.Fatalf("a rejected pending post is %s", status("posts", refused.ID))
	}
	if where := e.seenBy(alice, alice, refused.ID); len(where) != 0 {
		t.Fatalf("the author still sees a refused post through: %v", where)
	}
	if where := e.seenBy(bob, alice, refused.ID); len(where) != 0 {
		t.Fatalf("a refused post is visible to others through: %v", where)
	}
	if !has(e.notifications(alice), "not approved") {
		t.Fatalf("author not told of the refusal: %v", e.notifications(alice))
	}
	var unread int
	if err := e.db.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL AND text LIKE '%not approved%'`, alice.ID).Scan(&unread); err != nil || unread < 1 {
		t.Fatalf("the refusal was not waiting on the notification bell: unread=%d err=%v notes=%v", unread, err, e.notifications(alice))
	}

	// A moderator who refuses their own held post is still told: the post has left their view.
	e.db.Exec(ctx, `UPDATE users SET role = 'moderator' WHERE id = $1`, alice.ID)
	own := e.pendingPost(alice, "My weekend notes for the team "+e.run)
	ownCase, _ := caseFor(own.ID)
	e.ok(alice, `mutation($id:ID!){ decideModerationCase(id:$id, approve:false) }`, map[string]any{"id": ownCase}, "decideModerationCase", nil)
	if status("posts", own.ID) != "refused" {
		t.Fatalf("a self-refused pending post is %s", status("posts", own.ID))
	}
	if !has(e.notifications(alice), "not approved") {
		t.Fatalf("author-moderator was not told of their own refusal: %v", e.notifications(alice))
	}

	// ---- The model was away, comes back and refuses; staff overturn that: it is published. ----
	check.down = true
	e.db.Exec(ctx, `DELETE FROM moderation_cases WHERE status = 'open' AND category = 'unchecked'`)
	waiting := e.pendingPost(alice, "Who will win the election, founders? "+e.run)
	if !waiting.Pending {
		t.Fatalf("with the model away the post must be saved as pending: %+v", waiting)
	}
	check.down = false
	if n, err := e.app.RecheckUnchecked(ctx); err != nil || n != 1 {
		t.Fatalf("recheck: %d %v", n, err)
	}
	if status("posts", waiting.ID) != "refused" || !has(e.notifications(alice), "Politics is not what Beginity is for.") {
		t.Fatalf("refused by the model once it was back: post is %s, notifications %v", status("posts", waiting.ID), e.notifications(alice))
	}
	caseID, st = caseFor(waiting.ID)
	if st != "blocked" {
		t.Fatalf("case is %s", st)
	}
	decide(caseID, true)
	if status("posts", waiting.ID) != "published" {
		t.Fatalf("an overturned refusal left the post %s", status("posts", waiting.ID))
	}

	// ---- Text the model refuses outright is still refused on the spot, and nothing is saved. ----
	e.fails(alice, "validation", createPending, map[string]any{"i": map[string]any{"body": "Vote for me in the election " + e.run, "audience": "PUBLIC"}})

	// ---- The author deletes a pending post: it is gone, and so is the case. ----
	gone := e.pendingPost(alice, "Some weekend thoughts I regret "+e.run)
	var ok bool
	e.ok(alice, `mutation($id:ID!){ deletePost(id:$id) }`, map[string]any{"id": gone.ID}, "deletePost", &ok)
	if caseID, _ := caseFor(gone.ID); !ok || status("posts", gone.ID) != "removed" || caseID != "" {
		t.Fatalf("deleting a pending post: ok=%v status=%s case=%q", ok, status("posts", gone.ID), caseID)
	}
	// Nobody but the author can delete it.
	theirs := e.pendingPost(alice, "My weekend plans, not yours to delete "+e.run)
	e.fails(bob, "notFound", `mutation($id:ID!){ deletePost(id:$id) }`, map[string]any{"id": theirs.ID})

	// ---- Editing a pending post. Clean text: it passes the check, so it is public at once. ----
	fixed := "We shipped the billing rewrite " + e.run
	var edited struct {
		ID, Body string
		Pending  bool
	}
	e.ok(alice, `mutation($p:ID!,$b:String!){ editPost(id:$p, body:$b){ id body pending } }`, map[string]any{"p": theirs.ID, "b": fixed}, "editPost", &edited)
	if edited.Pending || edited.Body != fixed || status("posts", theirs.ID) != "published" {
		t.Fatalf("a pending post edited into clean text: %+v (%s)", edited, status("posts", theirs.ID))
	}
	if caseID, _ := caseFor(theirs.ID); caseID != "" {
		t.Fatal("the case for text that no longer exists was left in the staff queue")
	}
	// Text that is held again: still pending, with the new text, waiting on a new case.
	draft := e.pendingPost(alice, "A long weekend story "+e.run)
	first, _ := caseFor(draft.ID)
	reworded := "A longer weekend story, reworded " + e.run
	e.ok(alice, `mutation($p:ID!,$b:String!){ editPost(id:$p, body:$b){ id body pending } }`, map[string]any{"p": draft.ID, "b": reworded}, "editPost", &edited)
	second, st := caseFor(draft.ID)
	if !edited.Pending || edited.Body != reworded || second == first || st != "open" {
		t.Fatalf("a pending post edited into text that is held again: %+v, case %s -> %s (%s)", edited, first, second, st)
	}
	if where := e.seenBy(bob, alice, draft.ID); len(where) != 0 {
		t.Fatalf("an edited pending post leaked through: %v", where)
	}
	decide(second, true)
	var body2 string
	e.db.QueryRow(ctx, `SELECT body FROM posts WHERE id = $1 AND status = 'published'`, draft.ID).Scan(&body2)
	if body2 != reworded {
		t.Fatalf("approval published %q, not the reworded text", body2)
	}
}

func TestHeldCommentIsSavedForItsAuthorAloneUntilItPasses(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	alice, bob, mod := e.user("alice"), e.user("bob"), e.user("mod")
	e.db.Exec(ctx, `UPDATE users SET role = 'moderator' WHERE id = $1`, mod.ID)
	pid := e.post(alice, "We closed our seed round today "+e.run, "PUBLIC", nil)
	e.app.Screener = &keywordScreener{}
	t.Cleanup(func() { e.app.Screener = nil })
	thread := func(u *user) (bodies []string, pending map[string]bool) {
		t.Helper()
		var page struct {
			Items []struct {
				ID, Body, PendingReason string
				Pending                 bool
			}
		}
		e.ok(u, commentsOf, map[string]any{"p": pid}, "comments", &page)
		pending = map[string]bool{}
		for _, c := range page.Items {
			bodies = append(bodies, c.Body)
			pending[c.Body] = c.Pending
			if c.Pending && c.PendingReason == "" {
				t.Fatalf("a pending comment must tell its author why: %+v", c)
			}
			if !c.Pending && c.PendingReason != "" {
				t.Fatalf("a public comment must not carry a hold reason: %+v", c)
			}
		}
		return
	}
	count := func() (n int) {
		e.db.QueryRow(ctx, `SELECT comment_count FROM posts WHERE id = $1`, pid).Scan(&n)
		return
	}
	held := "Sounds like a fun weekend plan " + e.run
	var c struct {
		ID            string
		Pending       bool
		PendingReason string
	}
	e.ok(bob, addComment, map[string]any{"p": pid, "b": held}, "addComment", &c)
	if c.ID == "" || !c.Pending || c.PendingReason == "" {
		t.Fatalf("a held comment must come back as a saved, pending comment: %+v", c)
	}
	if !has(e.notifications(bob), "not public yet") {
		t.Fatalf("the author was not told the comment is waiting: %v", e.notifications(bob))
	}
	// Its author sees it in the thread. The post's author, staff and the count do not.
	if bodies, pending := thread(bob); !has(bodies, held) || !pending[held] {
		t.Fatalf("the author cannot see their own pending comment: %v", bodies)
	}
	for _, other := range []*user{alice, mod} {
		if bodies, _ := thread(other); has(bodies, held) {
			t.Fatalf("%s sees a comment that is not public yet", other.Username)
		}
	}
	if count() != 0 || has(e.notifications(alice), "commented on your post") {
		t.Fatalf("a pending comment was counted (%d) or announced: %v", count(), e.notifications(alice))
	}
	// The same comment again is the same comment.
	var again struct{ ID string }
	e.ok(bob, addComment, map[string]any{"p": pid, "b": held}, "addComment", &again)
	if again.ID != c.ID {
		t.Fatalf("the same held comment sent twice made two: %s and %s", c.ID, again.ID)
	}
	// Staff pass it: now everyone sees it, it is counted, and the post's author is told.
	var caseID string
	e.db.QueryRow(ctx, `SELECT id FROM moderation_cases WHERE payload->>'pending' = $1`, c.ID).Scan(&caseID)
	var ok bool
	e.ok(mod, `mutation($id:ID!){ decideModerationCase(id:$id, approve:true) }`, map[string]any{"id": caseID}, "decideModerationCase", &ok)
	if bodies, pending := thread(alice); !has(bodies, held) || pending[held] {
		t.Fatalf("an approved comment is not public: %v", bodies)
	}
	if count() != 1 || !has(e.notifications(alice), "commented on your post") {
		t.Fatalf("after approval: count %d, notifications %v", count(), e.notifications(alice))
	}
	// A pending comment its author deletes is simply gone: nothing was counted.
	regret := "Another weekend remark " + e.run
	e.ok(bob, addComment, map[string]any{"p": pid, "b": regret}, "addComment", &c)
	if !c.Pending {
		t.Fatal("expected a pending comment")
	}
	e.fails(alice, "notFound", `mutation($id:ID!){ deleteComment(id:$id) }`, map[string]any{"id": c.ID}) // the post's author cannot even see it
	e.ok(bob, `mutation($id:ID!){ deleteComment(id:$id) }`, map[string]any{"id": c.ID}, "deleteComment", &ok)
	var left int
	e.db.QueryRow(ctx, `SELECT count(*) FROM moderation_cases WHERE payload->>'pending' = $1`, c.ID).Scan(&left)
	if bodies, _ := thread(bob); has(bodies, regret) || count() != 1 || left != 0 {
		t.Fatalf("deleting a pending comment: still listed %v, count %d, cases left %d", has(bodies, regret), count(), left)
	}
	// One that staff refuse leaves its author's view too.
	nope := "Some weekend gossip " + e.run
	e.ok(bob, addComment, map[string]any{"p": pid, "b": nope}, "addComment", &c)
	if !c.Pending {
		t.Fatal("expected a pending comment")
	}
	e.db.QueryRow(ctx, `SELECT id FROM moderation_cases WHERE payload->>'pending' = $1`, c.ID).Scan(&caseID)
	e.ok(mod, `mutation($id:ID!){ decideModerationCase(id:$id, approve:false) }`, map[string]any{"id": caseID}, "decideModerationCase", &ok)
	if bodies, _ := thread(bob); has(bodies, nope) || count() != 1 {
		t.Fatalf("a refused comment: still listed %v, count %d", has(bodies, nope), count())
	}
	// If the post is deleted while a comment on it waits, approving it publishes nothing.
	orphan := "A weekend aside " + e.run
	e.ok(bob, addComment, map[string]any{"p": pid, "b": orphan}, "addComment", &c)
	if !c.Pending {
		t.Fatal("expected a pending comment")
	}
	e.ok(alice, `mutation($id:ID!){ deletePost(id:$id) }`, map[string]any{"id": pid}, "deletePost", &ok)
	e.db.QueryRow(ctx, `SELECT id FROM moderation_cases WHERE payload->>'pending' = $1`, c.ID).Scan(&caseID)
	e.ok(mod, `mutation($id:ID!){ decideModerationCase(id:$id, approve:true) }`, map[string]any{"id": caseID}, "decideModerationCase", &ok)
	var st string
	e.db.QueryRow(ctx, `SELECT status FROM comments WHERE id = $1`, c.ID).Scan(&st)
	if st != "removed" {
		t.Fatalf("a comment approved after its post was deleted is %s", st)
	}
}
