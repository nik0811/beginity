package app_test

import (
	"strings"
	"testing"

	"github.com/beginity/backend/internal/grant"
)

const publishQ = `mutation($i:PublishMediaInput!){ publishMedia(input:$i){ id kind title visibility audienceGroupIds audienceUserIds playGrant mediaBaseUrl poster { url } durationMs canEdit } }`

type mediaView struct {
	ID, Kind, Title, Visibility, PlayGrant, MediaBaseURL string
	AudienceGroupIds, AudienceUserIds                    []string
	Poster                                               *struct{ URL string }
	DurationMs                                           int
	CanEdit                                              bool
}

func (e *env) canSeeMedia(u *user, id string) bool {
	r := e.q(u, `query($id:ID!){ mediaItem(id:$id){ id } }`, map[string]any{"id": id})
	if len(r.Errors) > 0 {
		e.t.Fatalf("mediaItem: %+v", r.Errors)
	}
	return string(r.Data["mediaItem"]) != "null"
}

func TestMediaPublishingAndAudiences(t *testing.T) {
	e := setup(t)
	owner, friend, member, named, stranger := e.user("owner"), e.user("friend"), e.user("member"), e.user("named"), e.user("stranger")
	e.connect(owner, friend)
	var g struct{ ID string }
	e.ok(owner, `mutation{ createGroup(input:{name:"Investors circle", access:INVITE_ONLY}){ id } }`, nil, "createGroup", &g)
	e.ok(owner, `mutation($g:ID!,$u:ID!){ inviteToGroup(id:$g, userIds:[$u]){ id } }`, map[string]any{"g": g.ID, "u": member.ID}, "", nil)
	e.ok(member, `mutation($g:ID!){ joinGroup(id:$g){ id } }`, map[string]any{"g": g.ID}, "", nil)

	// Receipts: title required for playable media; owner-bound; replay-safe.
	r, _ := e.receipt(owner, "short")
	e.fails(owner, "validation", `mutation($r:String!){ publishMedia(input:{receipt:$r, visibility:PUBLIC}){ id } }`, map[string]any{"r": r})
	e.fails(stranger, "forbidden", `mutation($r:String!){ publishMedia(input:{receipt:$r, title:"Stolen", visibility:PUBLIC}){ id } }`, map[string]any{"r": r})
	// A core-direction grant is never accepted as a receipt.
	coreGrant, _, _ := e.app.Grants.Issue(grant.Claims{Subject: owner.ID, Scope: grant.ScopePlay, AssetID: owner.ID}, 60e9)
	e.fails(owner, "validation", `mutation($r:String!){ publishMedia(input:{receipt:$r, title:"Nope", visibility:PUBLIC}){ id } }`, map[string]any{"r": coreGrant})

	publish := func(kind, vis string, extra map[string]any) mediaView {
		rc, _ := e.receipt(owner, kind)
		in := map[string]any{"receipt": rc, "title": "My " + kind + " " + vis, "visibility": vis}
		for k, v := range extra {
			in[k] = v
		}
		var m mediaView
		e.ok(owner, publishQ, map[string]any{"i": in}, "publishMedia", &m)
		return m
	}
	pub := publish("short", "PUBLIC", nil)
	if pub.Poster == nil || !strings.Contains(pub.Poster.URL, "/poster?g=") || pub.DurationMs != 42000 || pub.PlayGrant == "" || !pub.CanEdit {
		t.Fatalf("published media %+v", pub)
	}
	// The play grant is bound to this viewer and this asset only.
	pg, err := e.grants.Verify(pub.PlayGrant)
	if err != nil || pg.Subject != owner.ID || pg.AssetID != pub.ID || pg.Scope != grant.ScopePlay {
		t.Fatalf("play grant %+v %v", pg, err)
	}
	conns := publish("video", "CONNECTIONS", nil)
	grp := publish("podcast", "GROUPS", map[string]any{"audienceGroupIds": []string{g.ID}})
	ppl := publish("video", "PEOPLE", map[string]any{"audienceUserIds": []string{named.ID}})
	priv := publish("short", "PRIVATE", nil)
	e.fails(owner, "validation", publishQ, map[string]any{"i": map[string]any{"receipt": func() string { r, _ := e.receipt(owner, "short"); return r }(), "title": "Bad", "visibility": "GROUPS"}})
	// Audience groups must be groups the owner belongs to.
	var other struct{ ID string }
	e.ok(stranger, `mutation{ createGroup(input:{name:"Stranger group", access:INVITE_ONLY}){ id } }`, nil, "createGroup", &other)
	e.fails(owner, "validation", publishQ, map[string]any{"i": map[string]any{"receipt": func() string { r, _ := e.receipt(owner, "short"); return r }(), "title": "Bad", "visibility": "GROUPS", "audienceGroupIds": []string{other.ID}}})

	want := map[string]map[string]bool{
		"public":      {"owner": true, "friend": true, "member": true, "named": true, "stranger": true},
		"connections": {"owner": true, "friend": true, "member": false, "named": false, "stranger": false},
		"groups":      {"owner": true, "friend": false, "member": true, "named": false, "stranger": false},
		"people":      {"owner": true, "friend": false, "member": false, "named": true, "stranger": false},
		"private":     {"owner": true, "friend": false, "member": false, "named": false, "stranger": false},
	}
	ids := map[string]string{"public": pub.ID, "connections": conns.ID, "groups": grp.ID, "people": ppl.ID, "private": priv.ID}
	users := map[string]*user{"owner": owner, "friend": friend, "member": member, "named": named, "stranger": stranger}
	matrix := map[string]map[string]bool{}
	for mk, mid := range ids {
		matrix[mk] = map[string]bool{}
		for uk, u := range users {
			got := e.canSeeMedia(u, mid)
			matrix[mk][uk] = got
			if got != want[mk][uk] {
				t.Errorf("%s media seen by %s = %v, want %v", mk, uk, got, want[mk][uk])
			}
		}
	}
	// Audience lists are visible only to the owner.
	var asNamed mediaView
	e.ok(named, `query($id:ID!){ mediaItem(id:$id){ audienceUserIds canEdit } }`, map[string]any{"id": ppl.ID}, "mediaItem", &asNamed)
	if len(asNamed.AudienceUserIds) != 0 || asNamed.CanEdit {
		t.Fatalf("audience leaked: %+v", asNamed)
	}
	// Feeds respect visibility.
	var feed struct{ Items []struct{ ID string } }
	e.ok(stranger, `{ mediaFeed(kind:VIDEO){ items { id } } }`, nil, "mediaFeed", &feed)
	for _, it := range feed.Items {
		if it.ID == conns.ID || it.ID == ppl.ID {
			t.Fatal("restricted video in stranger's feed")
		}
	}
	e.ok(member, `query($u:String!){ userMedia(username:$u, kind:PODCAST){ items { id } } }`, map[string]any{"u": owner.Username}, "userMedia", &feed)
	if len(feed.Items) != 1 || feed.Items[0].ID != grp.ID {
		t.Fatalf("member podcast list %+v", feed)
	}
	// Owner narrows the audience; access changes immediately.
	e.ok(owner, `mutation($id:ID!){ updateMedia(id:$id, input:{visibility:PRIVATE}){ id } }`, map[string]any{"id": pub.ID}, "", nil)
	if e.canSeeMedia(stranger, pub.ID) {
		t.Fatal("visibility change not enforced")
	}
	e.fails(stranger, "notFound", `mutation($id:ID!){ updateMedia(id:$id, input:{title:"pwned"}){ id } }`, map[string]any{"id": conns.ID})
	e.fails(stranger, "notFound", `mutation($id:ID!){ deleteMedia(id:$id) }`, map[string]any{"id": conns.ID})
	// Views are counted once per viewer and only for visible media.
	e.ok(friend, `mutation($id:ID!){ recordMediaView(id:$id) }`, map[string]any{"id": conns.ID}, "", nil)
	e.ok(friend, `mutation($id:ID!){ recordMediaView(id:$id) }`, map[string]any{"id": conns.ID}, "", nil)
	e.fails(stranger, "notFound", `mutation($id:ID!){ recordMediaView(id:$id) }`, map[string]any{"id": conns.ID})
	var vc struct{ ViewCount int }
	e.ok(owner, `query($id:ID!){ mediaItem(id:$id){ viewCount } }`, map[string]any{"id": conns.ID}, "mediaItem", &vc)
	if vc.ViewCount != 1 {
		t.Fatalf("views %d", vc.ViewCount)
	}
	// Attachments: only own media; deletion queues media-service removal.
	e.fails(stranger, "validation", `mutation($m:ID!){ createPost(input:{body:"look", audience:PUBLIC, mediaId:$m}){ id } }`, map[string]any{"m": conns.ID})
	var post struct{ Media struct{ ID string } }
	e.ok(owner, `mutation($m:ID!){ createPost(input:{body:"New talk", audience:CONNECTIONS, mediaId:$m}){ media { id } } }`, map[string]any{"m": conns.ID}, "createPost", &post)
	if post.Media.ID != conns.ID {
		t.Fatal("attachment missing")
	}
	e.ok(owner, `mutation($id:ID!){ deleteMedia(id:$id) }`, map[string]any{"id": conns.ID}, "", nil)
	var outbox int
	e.db.QueryRow(t.Context(), `SELECT count(*) FROM media_outbox WHERE asset_id = $1 AND action = 'delete'`, conns.ID).Scan(&outbox)
	if outbox != 1 || e.canSeeMedia(friend, conns.ID) {
		t.Fatal("deletion not queued or still visible")
	}
	record(t, map[string]any{"matrix": matrix, "audienceListsOwnerOnly": true, "viewsDeduplicated": true})
}

func TestStoriesLifecycle(t *testing.T) {
	e := setup(t)
	alice, bob := e.user("alice"), e.user("bob")
	in := map[string]any{"title": "From 0 to 10K users", "excerpt": "The unglamorous experiments that worked.", "category": "Founder Story",
		"body": []string{"First paragraph with real words in it.", "  ", "Second paragraph."}}
	e.fails(alice, "validation", `mutation{ saveStory(input:{title:"Hi", excerpt:"short", category:"x", body:[]}){ id } }`, nil)
	var s struct {
		ID, Status  string
		ReadMinutes int
		Body        []string
		CanEdit     bool
	}
	e.ok(alice, `mutation($i:StoryInput!){ saveStory(input:$i){ id status readMinutes body canEdit } }`, map[string]any{"i": in}, "saveStory", &s)
	if s.Status != "draft" || len(s.Body) != 2 || !s.CanEdit || s.ReadMinutes != 1 {
		t.Fatalf("draft %+v", s)
	}
	r := e.q(bob, `query($id:ID!){ story(id:$id){ id } }`, map[string]any{"id": s.ID})
	if string(r.Data["story"]) != "null" {
		t.Fatal("draft visible to others")
	}
	e.fails(bob, "notFound", `mutation($id:ID!){ publishStory(id:$id){ id } }`, map[string]any{"id": s.ID})
	in["id"] = s.ID
	e.fails(bob, "notFound", `mutation($i:StoryInput!){ saveStory(input:$i){ id } }`, map[string]any{"i": in})
	// Cover must be the author's own image.
	_, foreignAsset := e.receipt(bob, "image")
	in["coverMediaId"] = foreignAsset
	e.fails(alice, "validation", `mutation($i:StoryInput!){ saveStory(input:$i){ id } }`, map[string]any{"i": in})
	rc, _ := e.receipt(alice, "image")
	var img struct{ ID string }
	e.ok(alice, `mutation($r:String!){ publishMedia(input:{receipt:$r, visibility:PUBLIC}){ id } }`, map[string]any{"r": rc}, "publishMedia", &img)
	in["coverMediaId"] = img.ID
	e.ok(alice, `mutation($i:StoryInput!){ saveStory(input:$i){ id } }`, map[string]any{"i": in}, "", nil)
	e.ok(alice, `mutation($id:ID!){ publishStory(id:$id){ status } }`, map[string]any{"id": s.ID}, "", nil)
	var latest struct {
		Items []struct {
			ID    string
			Cover *struct{ URL string }
		}
	}
	e.ok(bob, `{ stories(tab:LATEST){ items { id cover { url } } } }`, nil, "stories", &latest)
	if len(latest.Items) == 0 || latest.Items[0].ID != s.ID || latest.Items[0].Cover == nil {
		t.Fatalf("latest %+v", latest)
	}
	e.ok(bob, `mutation($id:ID!){ setSaved(targetType:STORY, targetId:$id, saved:true) }`, map[string]any{"id": s.ID}, "", nil)
	var featured struct{ Items []struct{ ID string } }
	e.ok(bob, `{ stories(tab:FEATURED){ items { id } } }`, nil, "stories", &featured)
	if len(featured.Items) == 0 {
		t.Fatal("featured empty")
	}
	e.ok(alice, `mutation($id:ID!){ unpublishStory(id:$id){ status } }`, map[string]any{"id": s.ID}, "", nil)
	r = e.q(bob, `query($id:ID!){ story(id:$id){ id } }`, map[string]any{"id": s.ID})
	if string(r.Data["story"]) != "null" {
		t.Fatal("unpublished story still visible")
	}
	var mine struct{ Items []struct{ ID, Status string } }
	e.ok(alice, `{ myStories { items { id status } } }`, nil, "myStories", &mine)
	if len(mine.Items) != 1 || mine.Items[0].Status != "draft" {
		t.Fatalf("my stories %+v", mine)
	}
	e.ok(alice, `mutation($id:ID!){ deleteStory(id:$id) }`, map[string]any{"id": s.ID}, "", nil)
	e.ok(alice, `{ myStories { items { id status } } }`, nil, "myStories", &mine)
	if len(mine.Items) != 0 {
		t.Fatal("deleted story listed")
	}
	record(t, map[string]any{"draftPrivate": true, "coverOwnershipEnforced": true, "publishUnpublishDelete": true})
}

func TestGroupsMembershipAndRoles(t *testing.T) {
	e := setup(t)
	owner, invitee, outsider, joiner := e.user("owner"), e.user("invitee"), e.user("outsider"), e.user("joiner")
	var g struct {
		ID, Access string
		MyRole     *string
		Members    []struct{ Status string }
	}
	e.fails(owner, "validation", `mutation{ createGroup(input:{name:"x", access:OPEN}){ id } }`, nil)
	e.ok(owner, `mutation($u:ID!){ createGroup(input:{name:"Seed founders", description:"Private circle", access:INVITE_ONLY, memberIds:[$u]}){ id access myRole members { status } } }`,
		map[string]any{"u": invitee.ID}, "createGroup", &g)
	if g.Access != "INVITE_ONLY" || *g.MyRole != "owner" || len(g.Members) != 2 {
		t.Fatalf("group %+v", g)
	}
	if !has(e.notifications(invitee), "invited you to Seed founders") {
		t.Fatal("invite not notified")
	}
	// Outsider can't see or join an invite-only group.
	r := e.q(outsider, `query($g:ID!){ group(id:$g){ id } }`, map[string]any{"g": g.ID})
	if string(r.Data["group"]) != "null" {
		t.Fatal("invite-only group visible to outsider")
	}
	e.fails(outsider, "notFound", `mutation($g:ID!){ joinGroup(id:$g){ id } }`, map[string]any{"g": g.ID})
	// Invitee sees it as invited, member list hidden until joined.
	var asInvitee struct {
		MyStatus string
		Members  []struct{ Status string }
	}
	e.ok(invitee, `query($g:ID!){ group(id:$g){ myStatus members { status } } }`, map[string]any{"g": g.ID}, "group", &asInvitee)
	if asInvitee.MyStatus != "invited" || len(asInvitee.Members) != 0 {
		t.Fatalf("invitee view %+v", asInvitee)
	}
	e.ok(invitee, `mutation($g:ID!){ joinGroup(id:$g){ id } }`, map[string]any{"g": g.ID}, "", nil)
	// Members can't invite into invite-only groups, edit, or remove others.
	e.fails(invitee, "forbidden", `mutation($g:ID!,$u:ID!){ inviteToGroup(id:$g, userIds:[$u]){ id } }`, map[string]any{"g": g.ID, "u": outsider.ID})
	e.fails(invitee, "forbidden", `mutation($g:ID!){ updateGroup(id:$g, input:{name:"Taken over", access:OPEN}){ id } }`, map[string]any{"g": g.ID})
	e.fails(invitee, "forbidden", `mutation($g:ID!,$u:ID!){ removeGroupMember(id:$g, userId:$u){ id } }`, map[string]any{"g": g.ID, "u": owner.ID})
	// Open groups: discoverable and joinable.
	var open struct{ ID string }
	e.ok(owner, `mutation{ createGroup(input:{name:"Climate open circle", access:OPEN}){ id } }`, nil, "createGroup", &open)
	var disc struct{ Items []struct{ ID string } }
	e.ok(joiner, `{ groups(filter:DISCOVER){ items { id } } }`, nil, "groups", &disc)
	found := false
	for _, it := range disc.Items {
		if it.ID == open.ID {
			found = true
		}
		if it.ID == g.ID {
			t.Fatal("invite-only group in discover")
		}
	}
	if !found {
		t.Fatal("open group not discoverable")
	}
	e.ok(joiner, `mutation($g:ID!){ joinGroup(id:$g){ id } }`, map[string]any{"g": open.ID}, "", nil)
	var mine struct{ Items []struct{ ID string } }
	e.ok(joiner, `{ groups(filter:MINE){ items { id } } }`, nil, "groups", &mine)
	if len(mine.Items) != 1 {
		t.Fatalf("mine %+v", mine)
	}
	// Owner leaves: ownership transfers; empty group closes.
	e.ok(owner, `mutation($g:ID!){ leaveGroup(id:$g) }`, map[string]any{"g": g.ID}, "", nil)
	var after struct{ MyRole string }
	e.ok(invitee, `query($g:ID!){ group(id:$g){ myRole } }`, map[string]any{"g": g.ID}, "group", &after)
	if after.MyRole != "owner" {
		t.Fatalf("ownership not transferred: %+v", after)
	}
	e.ok(invitee, `mutation($g:ID!){ leaveGroup(id:$g) }`, map[string]any{"g": g.ID}, "", nil)
	var status string
	e.db.QueryRow(t.Context(), `SELECT status FROM groups WHERE id = $1`, g.ID).Scan(&status)
	if status != "removed" {
		t.Fatal("empty group not closed")
	}
	record(t, map[string]any{"inviteOnlyHidden": true, "memberCannotManage": true, "ownershipTransfer": true})
}

func TestMessagingPolicyIdempotencyAndReadState(t *testing.T) {
	e := setup(t)
	alice, bob, carol, eve := e.user("alice"), e.user("bob"), e.user("carol"), e.user("eve")
	// Bob only accepts messages from connections.
	e.ok(bob, `mutation{ updateSettings(input:{messagesFrom:"connections"}){ messagesFrom } }`, nil, "", nil)
	e.fails(alice, "forbidden", `mutation($u:ID!){ startConversation(userId:$u){ id } }`, map[string]any{"u": bob.ID})
	e.connect(alice, bob)
	var c struct {
		ID, Title string
		Members   []struct{ ID string }
	}
	e.ok(alice, `mutation($u:ID!){ startConversation(userId:$u){ id title members { id } } }`, map[string]any{"u": bob.ID}, "startConversation", &c)
	if c.Title != bob.Name || len(c.Members) != 2 {
		t.Fatalf("conversation %+v", c)
	}
	var again struct{ ID string }
	e.ok(bob, `mutation($u:ID!){ startConversation(userId:$u){ id } }`, map[string]any{"u": alice.ID}, "startConversation", &again)
	if again.ID != c.ID {
		t.Fatal("direct conversation duplicated")
	}
	// Idempotent send with a client id (retry after a lost response).
	var m1, m2 struct{ ID string }
	e.ok(alice, `mutation($c:ID!){ sendMessage(conversationId:$c, body:"Hi Bob", clientId:"client-0001"){ id } }`, map[string]any{"c": c.ID}, "sendMessage", &m1)
	e.ok(alice, `mutation($c:ID!){ sendMessage(conversationId:$c, body:"Hi Bob", clientId:"client-0001"){ id } }`, map[string]any{"c": c.ID}, "sendMessage", &m2)
	if m1.ID != m2.ID {
		t.Fatal("retry duplicated the message")
	}
	var v struct{ UnreadMessages int }
	e.ok(bob, `{ viewer { unreadMessages } }`, nil, "viewer", &v)
	if v.UnreadMessages != 1 || !has(e.notifications(bob), "sent you a message") {
		t.Fatalf("unread %+v", v)
	}
	// Outsiders can't read, send to, or mark the conversation.
	e.fails(carol, "notFound", `query($c:ID!){ messages(conversationId:$c){ items { id } } }`, map[string]any{"c": c.ID})
	e.fails(carol, "notFound", `mutation($c:ID!){ sendMessage(conversationId:$c, body:"intrude"){ id } }`, map[string]any{"c": c.ID})
	e.fails(carol, "notFound", `mutation($c:ID!){ markConversationRead(id:$c) }`, map[string]any{"c": c.ID})
	r := e.q(carol, `query($c:ID!){ conversation(id:$c){ id } }`, map[string]any{"c": c.ID})
	if string(r.Data["conversation"]) != "null" {
		t.Fatal("outsider sees conversation")
	}
	e.ok(bob, `mutation($c:ID!){ markConversationRead(id:$c) }`, map[string]any{"c": c.ID}, "", nil)
	e.ok(bob, `{ viewer { unreadMessages } }`, nil, "viewer", &v)
	if v.UnreadMessages != 0 {
		t.Fatal("read state not cleared")
	}
	var page struct {
		Items []struct {
			Body   string
			FromMe bool
		}
	}
	e.ok(bob, `query($c:ID!){ messages(conversationId:$c){ items { body fromMe } } }`, map[string]any{"c": c.ID}, "messages", &page)
	if len(page.Items) != 1 || page.Items[0].FromMe {
		t.Fatalf("messages %+v", page)
	}
	// Policy applies until the recipient replies: Eve (stranger) can't open a chat with Bob.
	e.fails(eve, "forbidden", `mutation($u:ID!){ startConversation(userId:$u){ id } }`, map[string]any{"u": bob.ID})
	// Blocking stops messages in an existing conversation.
	e.ok(bob, `mutation($u:ID!){ block(userId:$u) }`, map[string]any{"u": alice.ID}, "", nil)
	e.fails(alice, "forbidden", `mutation($c:ID!){ sendMessage(conversationId:$c, body:"still there?"){ id } }`, map[string]any{"c": c.ID})
	e.fails(alice, "validation", `mutation($c:ID!){ sendMessage(conversationId:$c, body:"  "){ id } }`, map[string]any{"c": c.ID})
	record(t, map[string]any{"connectionsOnlyPolicy": true, "idempotentSend": true, "outsiderAccess": "notFound", "blockStopsMessages": true})
}
