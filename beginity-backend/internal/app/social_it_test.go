package app_test

import (
	"strings"
	"testing"
)

const profileQ = `query($u:String!){ profile(username:$u){ id username bio skills followerCount followingCount relationship{ isSelf following followsYou connection blocked } } }`

type profileView struct {
	ID, Username, Bio string
	Skills            []string
	FollowerCount     *int
	FollowingCount    *int
	Relationship      struct {
		IsSelf, Following, FollowsYou, Blocked bool
		Connection                             string
	}
}

func TestProfilesOnboardingAndPrivacy(t *testing.T) {
	e := setup(t)
	alice, bob, carol := e.user("alice"), e.user("bob"), e.user("carol")

	// Validation and uniqueness.
	e.fails(bob, "validation", `mutation{ upsertProfile(input:{username:"Bad Name!", name:"B"}){ id } }`, nil)
	e.fails(bob, "validation", `mutation($u:String!){ upsertProfile(input:{username:$u, name:"Bob"}){ id } }`, map[string]any{"u": alice.Username})
	e.fails(bob, "validation", `mutation{ upsertProfile(input:{username:"admin", name:"Bob"}){ id } }`, nil)
	e.fails(bob, "validation", `mutation($u:String!){ upsertProfile(input:{username:$u, name:"Bob", memberType:"Wizard"}){ id } }`, map[string]any{"u": bob.Username})
	e.fails(nil, "unauthorized", `{ myProfile { id } }`, nil)

	// Onboarding progress persists and only moves forward (resumable).
	e.ok(alice, `mutation{ saveOnboardingProgress(step:3) }`, nil, "", nil)
	e.ok(alice, `mutation{ saveOnboardingProgress(step:1) }`, nil, "", nil)
	var mine struct {
		OnboardingStep      int
		OnboardingCompleted bool
	}
	e.ok(alice, `{ myProfile { onboardingStep onboardingCompleted } }`, nil, "myProfile", &mine)
	if mine.OnboardingStep != 3 || !mine.OnboardingCompleted {
		t.Fatalf("onboarding %+v", mine)
	}

	// Alice goes private and hides followers.
	e.ok(alice, `mutation{ updateMedia: updateSettings(input:{profileVisible:false, showFollowers:false}){ profileVisible } }`, nil, "", nil)
	e.ok(alice, `mutation($i:ProfileInput!){ upsertProfile(input:$i){ id } }`, map[string]any{"i": map[string]any{"username": alice.Username, "name": "Alice", "bio": "secret bio", "skills": []string{"Go"}}}, "", nil)
	var asBob profileView
	e.ok(bob, profileQ, map[string]any{"u": alice.Username}, "profile", &asBob)
	if asBob.Bio != "" || len(asBob.Skills) != 0 || asBob.FollowerCount != nil {
		t.Fatalf("private profile leaked to a stranger: %+v", asBob)
	}
	e.fails(bob, "forbidden", `query($u:String!){ followers(username:$u){ items { id } } }`, map[string]any{"u": alice.Username})
	e.connect(alice, carol)
	var asCarol profileView
	e.ok(carol, profileQ, map[string]any{"u": alice.Username}, "profile", &asCarol)
	if asCarol.Bio != "secret bio" || asCarol.Relationship.Connection != "CONNECTED" {
		t.Fatalf("connection should see private profile: %+v", asCarol)
	}
	var self profileView
	e.ok(alice, profileQ, map[string]any{"u": alice.Username}, "profile", &self)
	if !self.Relationship.IsSelf || self.Relationship.Connection != "SELF" || self.FollowerCount == nil {
		t.Fatalf("self view %+v", self)
	}

	// Profile images require the uploader's own receipt of the right kind.
	r, _ := e.receipt(alice, "avatar")
	e.fails(bob, "forbidden", `mutation($r:String!){ setProfileImage(kind:AVATAR, receipt:$r){ id } }`, map[string]any{"r": r})
	e.fails(alice, "validation", `mutation($r:String!){ setProfileImage(kind:BANNER, receipt:$r){ id } }`, map[string]any{"r": r})
	e.fails(alice, "validation", `mutation{ setProfileImage(kind:AVATAR, receipt:"bgg1.forged.sig"){ id } }`, nil)
	var withAvatar struct{ Avatar struct{ URL string } }
	e.ok(alice, `mutation($r:String!){ setProfileImage(kind:AVATAR, receipt:$r){ avatar { url } } }`, map[string]any{"r": r}, "setProfileImage", &withAvatar)
	if !strings.HasPrefix(withAvatar.Avatar.URL, "https://media.test/v1/img/") || !strings.Contains(withAvatar.Avatar.URL, "/s512?g=bgg1.") {
		t.Fatalf("avatar url %q", withAvatar.Avatar.URL)
	}
	// Replacing the avatar queues the old asset for deletion in the media service.
	r2, _ := e.receipt(alice, "avatar")
	e.ok(alice, `mutation($r:String!){ setProfileImage(kind:AVATAR, receipt:$r){ id } }`, map[string]any{"r": r2}, "", nil)
	var queued int
	e.db.QueryRow(t.Context(), `SELECT count(*) FROM media_outbox WHERE owner_id = $1`, alice.ID).Scan(&queued)
	if queued != 1 {
		t.Fatalf("old avatar not queued for deletion: %d", queued)
	}
	record(t, map[string]any{"privateProfileHiddenFromStranger": true, "connectionSeesPrivate": true, "receiptOwnershipEnforced": true})
}

func TestNetworkFollowConnectBlock(t *testing.T) {
	e := setup(t)
	alice, bob, mallory := e.user("alice"), e.user("bob"), e.user("mallory")

	e.ok(bob, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID}, "", nil)
	e.ok(bob, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID}, "", nil) // idempotent
	var p profileView
	e.ok(alice, profileQ, map[string]any{"u": alice.Username}, "profile", &p)
	if *p.FollowerCount != 1 {
		t.Fatalf("followers %d", *p.FollowerCount)
	}
	e.fails(alice, "validation", `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID})
	e.fails(alice, "notFound", `mutation{ follow(userId:"00000000-0000-0000-0000-000000000000"){ following } }`, nil)

	// Request → incoming → accept; mutual requests auto-accept.
	var rel struct{ Connection string }
	e.ok(alice, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": bob.ID}, "requestConnection", &rel)
	if rel.Connection != "REQUESTED" {
		t.Fatal(rel)
	}
	var net struct{ Incoming, Outgoing, Connections []struct{ ID string } }
	e.ok(bob, `{ network { incoming { id } outgoing { id } connections { id } } }`, nil, "network", &net)
	if len(net.Incoming) != 1 || net.Incoming[0].ID != alice.ID {
		t.Fatalf("incoming %+v", net)
	}
	e.ok(bob, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": alice.ID}, "requestConnection", &rel)
	if rel.Connection != "CONNECTED" {
		t.Fatalf("mutual request should connect: %v", rel)
	}
	if !has(e.notifications(alice), "accepted your connection request") || !has(e.notifications(alice), "started following you") {
		t.Fatalf("alice notifications %v", e.notifications(alice))
	}
	// Mallory can't accept a request that doesn't exist / wasn't sent to her.
	e.fails(mallory, "notFound", `mutation($u:ID!){ respondToConnection(userId:$u, accept:true){ connection } }`, map[string]any{"u": alice.ID})

	// Block: severs follows and connections; blocked user can't see or act.
	e.ok(mallory, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID}, "", nil)
	e.ok(alice, `mutation($u:ID!){ block(userId:$u) }`, map[string]any{"u": mallory.ID}, "", nil)
	r := e.q(mallory, profileQ, map[string]any{"u": alice.Username})
	if string(r.Data["profile"]) != "null" {
		t.Fatalf("blocked user still sees blocker's profile: %s", r.Data["profile"])
	}
	e.fails(mallory, "notFound", `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID})
	e.fails(mallory, "notFound", `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": alice.ID})
	e.fails(mallory, "forbidden", `mutation($u:ID!){ startConversation(userId:$u){ id } }`, map[string]any{"u": alice.ID})
	pid := e.post(alice, "Public thoughts", "PUBLIC", nil)
	if e.canSeePost(mallory, pid) {
		t.Fatal("blocked user sees blocker's public post")
	}
	mpid := e.post(mallory, "Mallory post", "PUBLIC", nil)
	if e.canSeePost(alice, mpid) {
		t.Fatal("blocker sees blocked user's post")
	}
	var ap profileView
	e.ok(alice, profileQ, map[string]any{"u": mallory.Username}, "profile", &ap)
	if !ap.Relationship.Blocked || ap.Relationship.FollowsYou {
		t.Fatalf("block did not sever follow: %+v", ap.Relationship)
	}
	e.ok(alice, `mutation($u:ID!){ unblock(userId:$u) }`, map[string]any{"u": mallory.ID}, "", nil)
	if !e.canSeePost(mallory, pid) {
		t.Fatal("unblock did not restore visibility")
	}
	// Remove connection.
	e.ok(alice, `mutation($u:ID!){ removeConnection(userId:$u){ connection } }`, map[string]any{"u": bob.ID}, "removeConnection", &rel)
	if rel.Connection != "NONE" {
		t.Fatal(rel)
	}
	record(t, map[string]any{"mutualRequestAutoAccepts": true, "blockSeversAndHides": true, "foreignRespond": "notFound"})
}

// The visibility matrix every post surface obeys.
func TestPostVisibilityMatrix(t *testing.T) {
	e := setup(t)
	author, friend, member, stranger := e.user("author"), e.user("friend"), e.user("member"), e.user("stranger")
	e.connect(author, friend)
	var g struct{ ID string }
	e.ok(author, `mutation($i:GroupInput!){ createGroup(input:$i){ id } }`, map[string]any{"i": map[string]any{"name": "Climate founders", "access": "INVITE_ONLY", "memberIds": []string{member.ID}}}, "createGroup", &g)
	e.ok(member, `mutation($g:ID!){ joinGroup(id:$g){ id } }`, map[string]any{"g": g.ID}, "", nil)

	public := e.post(author, "Public post", "PUBLIC", nil)
	conns := e.post(author, "Connections only", "CONNECTIONS", nil)
	group := e.post(author, "Group only", "GROUP", &g.ID)
	e.fails(stranger, "validation", `mutation($g:ID!){ createPost(input:{body:"x", audience:GROUP, groupId:$g}){ id } }`, map[string]any{"g": g.ID})

	want := map[string]map[string]bool{
		"public":      {"author": true, "friend": true, "member": true, "stranger": true},
		"connections": {"author": true, "friend": true, "member": false, "stranger": false},
		"group":       {"author": true, "friend": false, "member": true, "stranger": false},
	}
	posts := map[string]string{"public": public, "connections": conns, "group": group}
	users := map[string]*user{"author": author, "friend": friend, "member": member, "stranger": stranger}
	matrix := map[string]map[string]bool{}
	for pk, pid := range posts {
		matrix[pk] = map[string]bool{}
		for uk, u := range users {
			got := e.canSeePost(u, pid)
			matrix[pk][uk] = got
			if got != want[pk][uk] {
				t.Errorf("%s post seen by %s = %v, want %v", pk, uk, got, want[pk][uk])
			}
		}
	}
	// Hidden posts can't be liked, commented, saved or enumerated through comments.
	e.fails(stranger, "notFound", `mutation($p:ID!){ setLiked(postId:$p, liked:true){ id } }`, map[string]any{"p": conns})
	e.fails(stranger, "notFound", `mutation($p:ID!){ addComment(postId:$p, body:"hi"){ id } }`, map[string]any{"p": group})
	e.fails(stranger, "notFound", `query($p:ID!){ comments(postId:$p){ items { id } } }`, map[string]any{"p": conns})
	e.fails(stranger, "notFound", `mutation($p:ID!){ setSaved(targetType:POST, targetId:$p, saved:true) }`, map[string]any{"p": conns})
	// Group posts only through groupPosts, only for members.
	e.fails(stranger, "notFound", `query($g:ID!){ groupPosts(groupId:$g){ items { id } } }`, map[string]any{"g": g.ID})
	var gp struct{ Items []struct{ ID string } }
	e.ok(member, `query($g:ID!){ groupPosts(groupId:$g){ items { id } } }`, map[string]any{"g": g.ID}, "groupPosts", &gp)
	if len(gp.Items) != 1 || gp.Items[0].ID != group {
		t.Fatalf("group posts %+v", gp)
	}
	// Private profile: public posts are visible to connections only.
	e.ok(author, `mutation{ updateSettings(input:{profileVisible:false}){ profileVisible } }`, nil, "", nil)
	if e.canSeePost(stranger, public) || !e.canSeePost(friend, public) {
		t.Fatal("private profile's public post visibility wrong")
	}
	record(t, map[string]any{"matrix": matrix, "privateAuthorPublicPost": "connections only"})
}

func TestPostsCommentsLikesFeedsSaved(t *testing.T) {
	e := setup(t)
	alice, bob, carol := e.user("alice"), e.user("bob"), e.user("carol")
	e.ok(bob, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID}, "", nil)

	e.fails(alice, "validation", `mutation{ createPost(input:{body:"   ", audience:PUBLIC}){ id } }`, nil)
	e.fails(alice, "validation", `mutation($b:String!){ createPost(input:{body:$b, audience:PUBLIC}){ id } }`, map[string]any{"b": strings.Repeat("x", 3001)})
	e.fails(alice, "validation", `mutation{ createPost(input:{body:"x", audience:PUBLIC, topic:"x"}){ id } }`, nil)

	var p struct {
		ID, Topic string
		CanEdit   bool
	}
	e.ok(alice, `mutation($b:String!){ createPost(input:{body:$b, audience:PUBLIC, topic:"Climate Tech"}){ id topic canEdit } }`,
		map[string]any{"b": "Shipping our pilot with @" + carol.Username + " this week"}, "createPost", &p)
	if !p.CanEdit || p.Topic != "Climate Tech" {
		t.Fatalf("post %+v", p)
	}
	if !has(e.notifications(carol), "mentioned you") {
		t.Fatal("mention not notified")
	}
	// Likes: idempotent, counted, notified once.
	for i := 0; i < 3; i++ {
		e.ok(bob, `mutation($p:ID!){ setLiked(postId:$p, liked:true){ likeCount } }`, map[string]any{"p": p.ID}, "", nil)
	}
	var liked struct {
		LikeCount int
		Liked     bool
	}
	e.ok(bob, `query($p:ID!){ post(id:$p){ likeCount liked } }`, map[string]any{"p": p.ID}, "post", &liked)
	if liked.LikeCount != 1 || !liked.Liked {
		t.Fatalf("likes %+v", liked)
	}
	e.ok(bob, `mutation($p:ID!){ setLiked(postId:$p, liked:false){ likeCount } }`, map[string]any{"p": p.ID}, "setLiked", &liked)
	if liked.LikeCount != 0 {
		t.Fatalf("unlike %+v", liked)
	}
	// Comments, replies, deletion rules.
	var c1, c2, c3 struct{ ID string }
	e.ok(bob, `mutation($p:ID!){ addComment(postId:$p, body:"Congrats!"){ id } }`, map[string]any{"p": p.ID}, "addComment", &c1)
	e.ok(alice, `mutation($p:ID!,$c:ID!){ addComment(postId:$p, body:"Thank you", parentId:$c){ id } }`, map[string]any{"p": p.ID, "c": c1.ID}, "addComment", &c2)
	e.ok(carol, `mutation($p:ID!){ addComment(postId:$p, body:"Nice"){ id } }`, map[string]any{"p": p.ID}, "addComment", &c3)
	if !has(e.notifications(bob), "replied to your comment") || !has(e.notifications(alice), "commented on your post") {
		t.Fatal("comment notifications missing")
	}
	e.fails(carol, "notFound", `mutation($c:ID!){ deleteComment(id:$c) }`, map[string]any{"c": c1.ID}) // not author, not post owner
	e.ok(alice, `mutation($c:ID!){ deleteComment(id:$c) }`, map[string]any{"c": c3.ID}, "", nil)       // post owner moderates
	e.fails(carol, "notFound", `mutation($p:ID!){ editPost(id:$p, body:"hacked"){ id } }`, map[string]any{"p": p.ID})
	e.fails(carol, "notFound", `mutation($p:ID!){ deletePost(id:$p) }`, map[string]any{"p": p.ID})
	var after struct {
		CommentCount int
		Body         string
		EditedAt     *string
	}
	e.ok(alice, `mutation($p:ID!){ editPost(id:$p, body:"Shipping our pilot this week"){ commentCount body editedAt } }`, map[string]any{"p": p.ID}, "editPost", &after)
	if after.CommentCount != 2 || after.EditedAt == nil {
		t.Fatalf("after edit %+v", after)
	}
	var cpage struct {
		Items []struct {
			ID        string
			ParentID  *string
			CanDelete bool
		}
	}
	e.ok(bob, `query($p:ID!){ comments(postId:$p){ items { id parentId canDelete } } }`, map[string]any{"p": p.ID}, "comments", &cpage)
	if len(cpage.Items) != 2 || cpage.Items[1].ParentID == nil || !cpage.Items[0].CanDelete || cpage.Items[1].CanDelete {
		t.Fatalf("comments %+v", cpage)
	}

	// Feeds: following includes followed author; topics aggregate; topic filter.
	var feed struct{ Items []struct{ ID string } }
	e.ok(bob, `{ feed(tab:FOLLOWING){ items { id } } }`, nil, "feed", &feed)
	if len(feed.Items) == 0 || feed.Items[0].ID != p.ID {
		t.Fatalf("following feed %+v", feed)
	}
	var carolFollowing struct{ Items []struct{ ID string } }
	e.ok(carol, `{ feed(tab:FOLLOWING){ items { id } } }`, nil, "feed", &carolFollowing)
	for _, it := range carolFollowing.Items {
		if it.ID == p.ID {
			t.Fatal("unfollowed author in following feed")
		}
	}
	var topics []struct {
		Label     string
		PostCount int
	}
	e.ok(bob, `{ topics { label postCount } }`, nil, "topics", &topics)
	if !func() bool {
		for _, tp := range topics {
			if tp.Label == "Climate Tech" {
				return true
			}
		}
		return false
	}() {
		t.Fatalf("topics %+v", topics)
	}
	var tpage struct{ Items []struct{ ID string } }
	e.ok(bob, `{ topicPosts(topic:"climate tech"){ items { id } } }`, nil, "topicPosts", &tpage)
	if len(tpage.Items) == 0 {
		t.Fatal("topic posts empty")
	}

	// Several tags in one topic: stored as a clean list, and each tag trends
	// and filters on its own.
	var tagged struct{ ID, Topic string }
	e.ok(alice, `mutation{ createPost(input:{body:"tags", audience:PUBLIC, topic:"#Seed  Round #AI, ai ,Climate Tech"}){ id topic } }`, nil, "createPost", &tagged)
	if tagged.Topic != "Seed Round, AI, Climate Tech" {
		t.Fatalf("stored topic %q", tagged.Topic)
	}
	e.ok(bob, `{ topics { label postCount } }`, nil, "topics", &topics)
	counts := map[string]int{}
	for _, tp := range topics {
		counts[tp.Label] = tp.PostCount
	}
	if counts["Seed Round"] != 1 || counts["AI"] != 1 || counts["Climate Tech"] != 2 {
		t.Fatalf("tag counts %+v", topics)
	}
	for _, q := range []string{"ai", "seed round", "#Seed Round", "Climate Tech"} {
		var page struct{ Items []struct{ ID string } }
		e.ok(bob, `query($t:String!){ topicPosts(topic:$t){ items { id } } }`, map[string]any{"t": q}, "topicPosts", &page)
		found := false
		for _, it := range page.Items {
			found = found || it.ID == tagged.ID
		}
		if !found {
			t.Fatalf("post missing from topic %q", q)
		}
	}
	var partial struct{ Items []struct{ ID string } }
	e.ok(bob, `{ topicPosts(topic:"seed"){ items { id } } }`, nil, "topicPosts", &partial)
	if len(partial.Items) != 0 {
		t.Fatal("part of a tag matched a topic")
	}
	e.fails(alice, "validation", `mutation{ createPost(input:{body:"x", audience:PUBLIC, topic:"aa, bb, cc, dd, ee, ff"}){ id } }`, nil)
	e.fails(alice, "validation", `mutation{ createPost(input:{body:"x", audience:PUBLIC, topic:"ai, b"}){ id } }`, nil)
	e.ok(alice, `mutation($id:ID!){ editPost(id:$id, body:"tags", topic:"#growth #Growth"){ id topic } }`, map[string]any{"id": tagged.ID}, "editPost", &tagged)
	if tagged.Topic != "growth" {
		t.Fatalf("edited topic %q", tagged.Topic)
	}

	// Pagination: 25 posts over pages of 10, no duplicates, no gaps.
	for i := 0; i < 25; i++ {
		e.post(carol, "update number "+strings.Repeat("i", i+1), "PUBLIC", nil)
	}
	seen := map[string]bool{}
	var after2 *string
	pages := 0
	for {
		var pg struct {
			Items      []struct{ ID string }
			NextCursor *string
		}
		e.ok(carol, `query($a:String){ userPosts(username:"`+carol.Username+`", page:{first:10, after:$a}){ items { id } nextCursor } }`, map[string]any{"a": after2}, "userPosts", &pg)
		pages++
		for _, it := range pg.Items {
			if seen[it.ID] {
				t.Fatal("duplicate across pages")
			}
			seen[it.ID] = true
		}
		if pg.NextCursor == nil {
			break
		}
		after2 = pg.NextCursor
	}
	if len(seen) != 25 || pages != 3 {
		t.Fatalf("pagination: %d items in %d pages", len(seen), pages)
	}
	e.fails(carol, "validation", `{ feed(tab:FOR_YOU, page:{first:500}){ items { id } } }`, nil)
	e.fails(carol, "validation", `{ feed(tab:FOR_YOU, page:{after:"garbage!"}){ items { id } } }`, nil)

	// Saved items: save, list, unsave; deleted content drops out.
	e.ok(bob, `mutation($p:ID!){ setSaved(targetType:POST, targetId:$p, saved:true) }`, map[string]any{"p": p.ID}, "", nil)
	var saved struct{ Items []struct{ Type string } }
	e.ok(bob, `{ saved { items { type post { id } } } }`, nil, "saved", &saved)
	if len(saved.Items) != 1 {
		t.Fatalf("saved %+v", saved)
	}
	e.ok(alice, `mutation($p:ID!){ deletePost(id:$p) }`, map[string]any{"p": p.ID}, "", nil)
	e.ok(bob, `{ saved { items { type } } }`, nil, "saved", &saved)
	if len(saved.Items) != 0 || e.canSeePost(bob, p.ID) {
		t.Fatal("deleted post still visible/saved")
	}
	record(t, map[string]any{"likesIdempotent": true, "commentRules": "author or post owner", "pagination": "25 items / 3 pages, no duplicates", "mentionNotified": true})
}

// Connecting makes two people follow each other; either can unfollow and stay
// connected; ending the connection ends both follows.
func TestConnectionFollows(t *testing.T) {
	e := setup(t)
	alice, bob, carol, dan := e.user("alice"), e.user("bob"), e.user("carol"), e.user("dan")
	view := func(as, of *user) profileView {
		t.Helper()
		var p profileView
		e.ok(as, profileQ, map[string]any{"u": of.Username}, "profile", &p)
		return p
	}
	inFollowing := func(u *user, postID string) bool {
		t.Helper()
		var feed struct{ Items []struct{ ID string } }
		e.ok(u, `{ feed(tab:FOLLOWING){ items { id } } }`, nil, "feed", &feed)
		for _, it := range feed.Items {
			if it.ID == postID {
				return true
			}
		}
		return false
	}

	// A pending request follows nobody.
	e.ok(alice, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": bob.ID}, "", nil)
	if p := view(alice, bob); p.Relationship.Following || p.Relationship.FollowsYou {
		t.Fatalf("pending request created a follow: %+v", p.Relationship)
	}

	// Accepting: both follow each other, the accepted mutation says so, and
	// no "started following you" notification is added on top.
	var rel struct {
		Connection            string
		Following, FollowsYou bool
	}
	e.ok(bob, `mutation($u:ID!){ respondToConnection(userId:$u, accept:true){ connection following followsYou } }`, map[string]any{"u": alice.ID}, "respondToConnection", &rel)
	if rel.Connection != "CONNECTED" || !rel.Following || !rel.FollowsYou {
		t.Fatalf("accept should follow both ways: %+v", rel)
	}
	pa, pb := view(bob, alice), view(alice, bob)
	if !pa.Relationship.Following || !pa.Relationship.FollowsYou || *pa.FollowerCount != 1 || *pa.FollowingCount != 1 ||
		!pb.Relationship.Following || !pb.Relationship.FollowsYou || *pb.FollowerCount != 1 || *pb.FollowingCount != 1 {
		t.Fatalf("after accept: alice %+v, bob %+v", pa, pb)
	}
	if has(e.notifications(alice), "started following you") || has(e.notifications(bob), "started following you") {
		t.Fatalf("connecting sent a follow notification: %v / %v", e.notifications(alice), e.notifications(bob))
	}
	post := e.post(alice, "Shipping the beta on Friday", "PUBLIC", nil)
	if !inFollowing(bob, post) {
		t.Fatal("a connection's post is missing from the Following tab")
	}

	// Unfollowing a connection keeps the connection and hides their posts.
	e.ok(bob, `mutation($u:ID!){ unfollow(userId:$u){ connection following followsYou } }`, map[string]any{"u": alice.ID}, "unfollow", &rel)
	if rel.Connection != "CONNECTED" || rel.Following || !rel.FollowsYou {
		t.Fatalf("unfollow while connected: %+v", rel)
	}
	if inFollowing(bob, post) {
		t.Fatal("unfollowed connection still in the Following tab")
	}
	if !e.canSeePost(bob, post) {
		t.Fatal("unfollowing a connection must not hide their posts elsewhere")
	}

	// Ending the connection ends the follows in both directions.
	e.ok(alice, `mutation($u:ID!){ removeConnection(userId:$u){ connection following followsYou } }`, map[string]any{"u": bob.ID}, "removeConnection", &rel)
	if rel.Connection != "NONE" || rel.Following || rel.FollowsYou {
		t.Fatalf("after removing the connection: %+v", rel)
	}
	if p := view(bob, alice); *p.FollowerCount != 0 || *p.FollowingCount != 0 {
		t.Fatalf("follow counts after removal: %+v", p)
	}

	// Mutual requests connect at once and follow both ways too.
	e.ok(carol, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": dan.ID}, "", nil)
	e.ok(dan, `mutation($u:ID!){ requestConnection(userId:$u){ connection following followsYou } }`, map[string]any{"u": carol.ID}, "requestConnection", &rel)
	if rel.Connection != "CONNECTED" || !rel.Following || !rel.FollowsYou {
		t.Fatalf("mutual request: %+v", rel)
	}

	// Withdrawing a pending request leaves an existing follow alone.
	e.ok(alice, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": dan.ID}, "", nil)
	e.ok(alice, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": dan.ID}, "", nil)
	e.ok(alice, `mutation($u:ID!){ removeConnection(userId:$u){ connection following } }`, map[string]any{"u": dan.ID}, "removeConnection", &rel)
	if rel.Connection != "NONE" || !rel.Following {
		t.Fatalf("withdrawing a request dropped the follow: %+v", rel)
	}

	// Declining follows nobody.
	e.ok(bob, `mutation($u:ID!){ requestConnection(userId:$u){ connection } }`, map[string]any{"u": carol.ID}, "", nil)
	e.ok(carol, `mutation($u:ID!){ respondToConnection(userId:$u, accept:false){ connection following followsYou } }`, map[string]any{"u": bob.ID}, "respondToConnection", &rel)
	if rel.Following || rel.FollowsYou {
		t.Fatalf("declined request created a follow: %+v", rel)
	}
}
