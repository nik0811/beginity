package app_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const startupQ = `mutation($i:StartupInput!){ saveStartup(input:$i){ id slug status myRole members { role profile { id } } } }`

type startupView struct {
	ID, Slug, Status string
	MyRole           *string
	FollowerCount    int
	Following        bool
	Members          []struct {
		Role    string
		Profile struct{ ID string }
	}
	OpenOpportunities []struct{ ID string }
}

func TestStartupsOpportunitiesApplications(t *testing.T) {
	e := setup(t)
	founder, admin, applicant, outsider := e.user("founder"), e.user("admin"), e.user("applicant"), e.user("outsider")
	slug := "solarlink-" + e.run
	in := map[string]any{"slug": slug, "name": "SolarLink", "tagline": "Rooftop solar for small businesses", "stage": "Seed",
		"industries": []string{"Climate", "Energy"}, "website": "https://solarlink.example.com", "teamSize": 6}

	e.fails(founder, "validation", startupQ, map[string]any{"i": map[string]any{"slug": "Bad Slug", "name": "X1", "tagline": "tagline ok", "stage": "Seed"}})
	e.fails(founder, "validation", startupQ, map[string]any{"i": map[string]any{"slug": slug, "name": "X1", "tagline": "tagline ok", "stage": "Unicorn"}})
	e.fails(founder, "validation", startupQ, map[string]any{"i": map[string]any{"slug": slug, "name": "X1", "tagline": "tagline ok", "stage": "Seed", "website": "http://insecure.example.com"}})
	var s startupView
	e.ok(founder, startupQ, map[string]any{"i": in}, "saveStartup", &s)
	if s.Status != "draft" || *s.MyRole != "founder" || len(s.Members) != 1 {
		t.Fatalf("startup %+v", s)
	}
	e.fails(outsider, "validation", startupQ, map[string]any{"i": in}) // slug taken
	// Drafts are invisible to outsiders.
	r := e.q(outsider, `query($s:String!){ startup(slug:$s){ id } }`, map[string]any{"s": slug})
	if string(r.Data["startup"]) != "null" {
		t.Fatal("draft startup visible")
	}
	// Only founders/admins edit; admins can't appoint founders.
	in["id"] = s.ID
	in["tagline"] = "Hijacked tagline here"
	e.fails(outsider, "notFound", startupQ, map[string]any{"i": in})
	e.ok(founder, `mutation($s:ID!,$u:ID!){ addStartupMember(startupId:$s, userId:$u, role:ADMIN, title:"COO"){ id } }`, map[string]any{"s": s.ID, "u": admin.ID}, "", nil)
	e.fails(admin, "forbidden", `mutation($s:ID!,$u:ID!){ addStartupMember(startupId:$s, userId:$u, role:FOUNDER){ id } }`, map[string]any{"s": s.ID, "u": outsider.ID})
	e.fails(founder, "conflict", `mutation($s:ID!,$u:ID!){ removeStartupMember(startupId:$s, userId:$u){ id } }`, map[string]any{"s": s.ID, "u": founder.ID})
	// Team conversation includes the new admin.
	var convs struct {
		Items []struct {
			Kind    string
			Members []struct{ ID string }
		}
	}
	e.ok(admin, `{ conversations { items { kind members { id } } } }`, nil, "conversations", &convs)
	if len(convs.Items) != 1 || convs.Items[0].Kind != "team" || len(convs.Items[0].Members) != 2 {
		t.Fatalf("team conversation %+v", convs)
	}
	// Opportunities: only managers create; can't open before the startup is published.
	opp := map[string]any{"startupId": s.ID, "title": "Founding engineer", "kind": "HIRING", "summary": "Build the platform that schedules installs across cities.",
		"requirements": []string{"Go", "Postgres"}, "location": "Remote", "compensation": "Equity + salary"}
	e.fails(outsider, "notFound", `mutation($i:OpportunityInput!){ saveOpportunity(input:$i){ id } }`, map[string]any{"i": opp})
	var o struct{ ID, Status string }
	e.ok(admin, `mutation($i:OpportunityInput!){ saveOpportunity(input:$i){ id status } }`, map[string]any{"i": opp}, "saveOpportunity", &o)
	e.fails(admin, "conflict", `mutation($o:ID!){ setOpportunityStatus(id:$o, status:OPEN){ id } }`, map[string]any{"o": o.ID})
	e.ok(founder, `mutation($s:ID!){ setStartupStatus(id:$s, status:PUBLISHED){ status } }`, map[string]any{"s": s.ID}, "", nil)
	e.ok(admin, `mutation($o:ID!){ setOpportunityStatus(id:$o, status:OPEN){ status } }`, map[string]any{"o": o.ID}, "", nil)
	var list struct{ Items []struct{ ID string } }
	e.ok(outsider, `{ opportunities(kind:HIRING){ items { id } } }`, nil, "opportunities", &list)
	if len(list.Items) == 0 {
		t.Fatal("open opportunity not listed")
	}
	// Follow the startup.
	e.ok(outsider, `mutation($s:ID!){ setFollowStartup(startupId:$s, following:true){ followerCount } }`, map[string]any{"s": s.ID}, "", nil)
	e.ok(outsider, `mutation($s:ID!){ setFollowStartup(startupId:$s, following:true){ followerCount } }`, map[string]any{"s": s.ID}, "", nil)
	var pub startupView
	e.ok(outsider, `query($s:String!){ startup(slug:$s){ id followerCount following openOpportunities { id } } }`, map[string]any{"s": slug}, "startup", &pub)
	if pub.FollowerCount != 1 || !pub.Following || len(pub.OpenOpportunities) != 1 {
		t.Fatalf("public startup %+v", pub)
	}
	// Applications.
	e.fails(admin, "forbidden", `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"I am on the team already, but let me apply"){ id } }`, map[string]any{"o": o.ID})
	e.fails(applicant, "validation", `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"too short"){ id } }`, map[string]any{"o": o.ID})
	var app struct{ ID, Status string }
	e.ok(applicant, `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"I built scheduling systems for two logistics startups."){ id status } }`, map[string]any{"o": o.ID}, "applyToOpportunity", &app)
	e.fails(applicant, "conflict", `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"Applying a second time should be rejected."){ id } }`, map[string]any{"o": o.ID})
	if !has(e.notifications(founder), "applied to Founding engineer") || !has(e.notifications(admin), "applied to Founding engineer") {
		t.Fatal("managers not notified")
	}
	// Only managers see applicants and change status.
	e.fails(outsider, "notFound", `query($o:ID!){ opportunityApplications(opportunityId:$o){ items { id } } }`, map[string]any{"o": o.ID})
	e.fails(applicant, "notFound", `mutation($a:ID!){ setApplicationStatus(id:$a, status:ACCEPTED){ id } }`, map[string]any{"a": app.ID})
	var apps struct{ Items []struct{ ID, Pitch string } }
	e.ok(admin, `query($o:ID!){ opportunityApplications(opportunityId:$o){ items { id pitch } } }`, map[string]any{"o": o.ID}, "opportunityApplications", &apps)
	if len(apps.Items) != 1 {
		t.Fatalf("applications %+v", apps)
	}
	e.ok(founder, `mutation($a:ID!){ setApplicationStatus(id:$a, status:INTERVIEW){ status } }`, map[string]any{"a": app.ID}, "", nil)
	if !has(e.notifications(applicant), "moved to interview") {
		t.Fatal("applicant not notified of status")
	}
	var mine struct{ Items []struct{ Status string } }
	e.ok(applicant, `{ myApplications { items { status } } }`, nil, "myApplications", &mine)
	if len(mine.Items) != 1 || mine.Items[0].Status != "INTERVIEW" {
		t.Fatalf("my applications %+v", mine)
	}
	var oview struct {
		MyApplication *struct{ Status string }
		CanManage     bool
	}
	e.ok(applicant, `query($o:ID!){ opportunity(id:$o){ myApplication { status } canManage } }`, map[string]any{"o": o.ID}, "opportunity", &oview)
	if oview.MyApplication == nil || oview.CanManage {
		t.Fatalf("opportunity view %+v", oview)
	}
	// Withdraw then re-apply is allowed; closed opportunities stay visible to applicants only.
	e.ok(applicant, `mutation($a:ID!){ withdrawApplication(id:$a){ status } }`, map[string]any{"a": app.ID}, "", nil)
	e.fails(applicant, "notFound", `mutation($a:ID!){ withdrawApplication(id:$a){ status } }`, map[string]any{"a": app.ID})
	e.ok(applicant, `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"Re-applying with a sharper pitch this time."){ id } }`, map[string]any{"o": o.ID}, "", nil)
	e.ok(founder, `mutation($o:ID!){ setOpportunityStatus(id:$o, status:CLOSED){ status } }`, map[string]any{"o": o.ID}, "", nil)
	if r := e.q(outsider, `query($o:ID!){ opportunity(id:$o){ id } }`, map[string]any{"o": o.ID}); string(r.Data["opportunity"]) != "null" {
		t.Fatal("closed opportunity visible to outsider")
	}
	if r := e.q(applicant, `query($o:ID!){ opportunity(id:$o){ id } }`, map[string]any{"o": o.ID}); string(r.Data["opportunity"]) == "null" {
		t.Fatal("applicant lost access to their closed opportunity")
	}
	e.fails(applicant, "notFound", `mutation($o:ID!){ applyToOpportunity(opportunityId:$o, pitch:"Applying to a closed opportunity fails."){ id } }`, map[string]any{"o": o.ID})
	// Updates by managers only.
	e.fails(outsider, "notFound", `mutation($s:ID!){ postStartupUpdate(startupId:$s, title:"Hack", body:"x"){ id } }`, map[string]any{"s": s.ID})
	e.ok(founder, `mutation($s:ID!){ postStartupUpdate(startupId:$s, title:"We raised our seed", body:"Thank you to everyone."){ id } }`, map[string]any{"s": s.ID}, "", nil)
	record(t, map[string]any{"draftHidden": true, "roles": "founder>admin>member", "applicationsManagerOnly": true, "closedVisibleToApplicantOnly": true})
}

func TestNotificationPreferencesAndReadState(t *testing.T) {
	e := setup(t)
	alice, bob := e.user("alice"), e.user("bob")
	e.ok(alice, `mutation{ updateSettings(input:{notifyEngagement:false}){ notifyEngagement } }`, nil, "", nil)
	p := e.post(alice, "Turned off engagement notifications", "PUBLIC", nil)
	e.ok(bob, `mutation($p:ID!){ setLiked(postId:$p, liked:true){ id } }`, map[string]any{"p": p}, "", nil)
	e.ok(bob, `mutation($u:ID!){ follow(userId:$u){ following } }`, map[string]any{"u": alice.ID}, "", nil)
	n := e.notifications(alice)
	if has(n, "liked your post") || !has(n, "started following you") {
		t.Fatalf("preferences not applied: %v", n)
	}
	var count int
	e.ok(alice, `{ unreadNotificationCount }`, nil, "unreadNotificationCount", &count)
	if count != 1 {
		t.Fatalf("unread %d", count)
	}
	var page struct{ Items []struct{ ID string } }
	e.ok(alice, `{ notifications { items { id } } }`, nil, "notifications", &page)
	e.fails(bob, "notFound", `mutation($n:ID!){ markNotificationRead(id:$n) }`, map[string]any{"n": page.Items[0].ID})
	var marked int
	e.ok(alice, `mutation{ markAllNotificationsRead }`, nil, "markAllNotificationsRead", &marked)
	e.ok(alice, `{ unreadNotificationCount }`, nil, "unreadNotificationCount", &count)
	if marked != 1 || count != 0 {
		t.Fatalf("mark all: %d %d", marked, count)
	}
	record(t, map[string]any{"engagementOptOutRespected": true, "foreignMarkRead": "notFound"})
}

func TestSearchSuggestionsAndMatches(t *testing.T) {
	e := setup(t)
	alice, bob, carol, dave := e.user("alice"), e.user("bob"), e.user("carol"), e.user("dave")
	e.connect(alice, bob)
	word := "battery" + e.run
	public := e.post(carol, "Hiring a hardware lead for "+word+" kiosks", "PUBLIC", nil)
	secret := e.post(carol, "Confidential "+word+" roadmap", "CONNECTIONS", nil)
	var res struct {
		People []struct{ ID string }
		Posts  []struct{ ID string }
	}
	e.ok(alice, `query($q:String!){ search(query:$q){ people { id } posts { id } startups { id } stories { id } groups { id } } }`, map[string]any{"q": word}, "search", &res)
	if len(res.Posts) != 1 || res.Posts[0].ID != public {
		t.Fatalf("search posts %+v", res)
	}
	for _, p := range res.Posts {
		if p.ID == secret {
			t.Fatal("search leaked a connections-only post")
		}
	}
	e.ok(alice, `query($q:String!){ search(query:$q){ people { id } posts { id } } }`, map[string]any{"q": carol.Username}, "search", &res)
	if len(res.People) != 1 || res.People[0].ID != carol.ID {
		t.Fatalf("search people %+v", res.People)
	}
	e.fails(alice, "validation", `{ search(query:"a"){ people { id } } }`, nil)
	// Wildcards are literal, not patterns.
	e.ok(alice, `{ search(query:"%%"){ people { id } } }`, nil, "search", &res)
	if len(res.People) != 0 {
		t.Fatal("LIKE wildcard injection")
	}
	// Suggestions exclude self, connections and blocked users.
	e.ok(alice, `mutation($u:ID!){ block(userId:$u) }`, map[string]any{"u": dave.ID}, "", nil)
	var sug struct{ Items []struct{ ID string } }
	e.ok(alice, `{ suggestedPeople(page:{first:50}){ items { id } } }`, nil, "suggestedPeople", &sug)
	for _, it := range sug.Items {
		if it.ID == alice.ID || it.ID == bob.ID || it.ID == dave.ID {
			t.Fatalf("bad suggestion %s", it.ID)
		}
	}
	// Matches: shared interests (Climate, AI) and co-founder openness score; decisions persist.
	var matches []struct {
		Score   int
		Reasons []string
		Profile struct{ ID string }
	}
	e.ok(carol, `{ matches { score reasons profile { id } } }`, nil, "matches", &matches)
	if len(matches) == 0 || matches[0].Score < 20 || len(matches[0].Reasons) == 0 {
		t.Fatalf("matches %+v", matches)
	}
	target := matches[0].Profile.ID
	e.ok(carol, `mutation($u:ID!){ decideMatch(userId:$u, decision:CONNECT) }`, map[string]any{"u": target}, "", nil)
	var again []struct{ Profile struct{ ID string } }
	e.ok(carol, `{ matches { profile { id } } }`, nil, "matches", &again)
	for _, m := range again {
		if m.Profile.ID == target {
			t.Fatal("decided match shown again")
		}
	}
	var net struct{ Outgoing []struct{ ID string } }
	e.ok(carol, `{ network { outgoing { id } } }`, nil, "network", &net)
	if len(net.Outgoing) != 1 || net.Outgoing[0].ID != target {
		t.Fatalf("connect decision didn't request: %+v", net)
	}
	record(t, map[string]any{"searchRespectsVisibility": true, "wildcardsLiteral": true, "matchTopScore": matches[0].Score, "matchReasons": matches[0].Reasons})
}

func TestSettingsExportAndAccountDeletion(t *testing.T) {
	e := setup(t)
	alice, bob := e.user("alice"), e.user("bob")
	e.fails(alice, "validation", `mutation{ updateSettings(input:{theme:"neon"}){ theme } }`, nil)
	var st struct {
		Theme, LocationRadius, Email string
		OpenToInvesting              bool
	}
	e.ok(alice, `mutation{ updateSettings(input:{theme:"dark", locationRadius:"Local", openToInvesting:true}){ theme locationRadius openToInvesting email } }`, nil, "updateSettings", &st)
	if st.Theme != "dark" || st.LocationRadius != "Local" || !st.OpenToInvesting || st.Email != alice.Email {
		t.Fatalf("settings %+v", st)
	}
	e.connect(alice, bob)
	pid := e.post(alice, "Goodbye post", "PUBLIC", nil)
	e.post(bob, "Bob's own post", "PUBLIC", nil)
	var conv struct{ ID string }
	e.ok(alice, `mutation($u:ID!){ startConversation(userId:$u){ id } }`, map[string]any{"u": bob.ID}, "startConversation", &conv)
	e.ok(alice, `mutation($c:ID!){ sendMessage(conversationId:$c, body:"Last message from Alice"){ id } }`, map[string]any{"c": conv.ID}, "", nil)
	rc, asset := e.receipt(alice, "short")
	e.ok(alice, `mutation($r:String!){ publishMedia(input:{receipt:$r, title:"My demo", visibility:PUBLIC}){ id } }`, map[string]any{"r": rc}, "", nil)

	// Export contains Alice's data and nothing of Bob's.
	var raw string
	e.ok(alice, `{ exportMyData }`, nil, "exportMyData", &raw)
	var exp map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &exp); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"account", "profile", "posts", "messages_sent", "media", "connections", "settings"} {
		if _, ok := exp[k]; !ok {
			t.Fatalf("export missing %s", k)
		}
	}
	if !strings.Contains(string(exp["posts"]), "Goodbye post") || strings.Contains(raw, "Bob's own post") {
		t.Fatal("export content wrong")
	}

	// Deletion requires typing the email; then everything personal is gone.
	e.fails(alice, "validation", `mutation{ deleteAccount(confirmEmail:"wrong@example.com") }`, nil)
	e.ok(alice, `mutation($e:String!){ deleteAccount(confirmEmail:$e) }`, map[string]any{"e": strings.ToUpper(alice.Email)}, "", nil)
	e.fails(alice, "unauthorized", `{ myProfile { id } }`, nil) // sessions revoked
	if r := e.q(bob, profileQ, map[string]any{"u": alice.Username}); string(r.Data["profile"]) != "null" {
		t.Fatal("deleted profile still visible")
	}
	if e.canSeePost(bob, pid) {
		t.Fatal("deleted user's post visible")
	}
	var msgs struct{ Items []struct{ Body string } }
	e.ok(bob, `query($c:ID!){ messages(conversationId:$c){ items { body } } }`, map[string]any{"c": conv.ID}, "messages", &msgs)
	if len(msgs.Items) != 1 || strings.Contains(msgs.Items[0].Body, "Last message") {
		t.Fatalf("deleted user's message content kept: %+v", msgs)
	}
	var email string
	var queued int
	e.db.QueryRow(t.Context(), `SELECT email FROM users WHERE id = $1`, alice.ID).Scan(&email)
	e.db.QueryRow(t.Context(), `SELECT count(*) FROM media_outbox WHERE asset_id = $1`, asset).Scan(&queued)
	if !strings.HasSuffix(email, "@deleted.invalid") || queued != 1 {
		t.Fatalf("email=%s queued=%d", email, queued)
	}
	// The address can register again as a new account.
	again := e.user("alice") // same handle → same email/username, fresh account
	if again.ID == alice.ID {
		t.Fatal("deleted account resurrected")
	}
	record(t, map[string]any{"exportSections": len(exp), "deletionConfirmRequired": true, "sessionsRevoked": true, "mediaQueuedForDeletion": true, "emailReusable": true})
}

func TestReportsAndModeration(t *testing.T) {
	e := setup(t)
	alice, bob, mod := e.user("alice"), e.user("bob"), e.user("mod")
	pid := e.post(bob, "Buy followers cheap!!!", "PUBLIC", nil)
	e.ok(alice, `mutation($p:ID!){ report(targetType:POST, targetId:$p, reason:SPAM, details:"Obvious spam") }`, map[string]any{"p": pid}, "", nil)
	e.ok(alice, `mutation($p:ID!){ report(targetType:POST, targetId:$p, reason:SCAM) }`, map[string]any{"p": pid}, "", nil) // updates, no duplicate
	e.fails(alice, "notFound", `mutation{ report(targetType:POST, targetId:"00000000-0000-0000-0000-000000000000", reason:SPAM) }`, nil)
	// Members can't see the queue or act.
	e.fails(alice, "forbidden", `{ reportsQueue { items { id } } }`, nil)
	e.db.Exec(t.Context(), `UPDATE users SET role = 'moderator' WHERE id = $1`, mod.ID)
	var q struct {
		Items []struct{ ID, Reason, TargetID string }
	}
	e.ok(mod, `{ reportsQueue { items { id reason targetId } } }`, nil, "reportsQueue", &q)
	var rid string
	for _, it := range q.Items {
		if it.TargetID == pid {
			rid = it.ID
			if it.Reason != "scam" {
				t.Fatalf("report not updated: %+v", it)
			}
		}
	}
	if rid == "" {
		t.Fatal("report not queued")
	}
	e.fails(alice, "forbidden", `mutation($r:ID!){ resolveReport(id:$r, action:REMOVE_CONTENT) }`, map[string]any{"r": rid})
	e.ok(mod, `mutation($r:ID!){ resolveReport(id:$r, action:REMOVE_CONTENT) }`, map[string]any{"r": rid}, "", nil)
	if e.canSeePost(alice, pid) || e.canSeePost(bob, pid) {
		t.Fatal("removed post still visible")
	}
	// Suspending a user revokes their sessions.
	e.ok(alice, `mutation($u:ID!){ report(targetType:USER, targetId:$u, reason:HARASSMENT) }`, map[string]any{"u": bob.ID}, "", nil)
	e.ok(mod, `{ reportsQueue { items { id targetId } } }`, nil, "reportsQueue", &q)
	for _, it := range q.Items {
		if it.TargetID == bob.ID {
			e.ok(mod, `mutation($r:ID!){ resolveReport(id:$r, action:REMOVE_CONTENT) }`, map[string]any{"r": it.ID}, "", nil)
		}
	}
	e.fails(bob, "unauthorized", `{ myProfile { id } }`, nil)
	record(t, map[string]any{"queueModeratorOnly": true, "removeContentHides": true, "suspendRevokesSessions": true})
}

// Names that speak for the platform are kept for its admins, addresses the apps use for
// their own pages are kept from everyone, and each refusal says which it is.
func TestReservedNamesAndAddresses(t *testing.T) {
	e := setup(t)
	member, boss := e.user("member"), e.user("boss")
	e.db.Exec(t.Context(), `UPDATE users SET role = 'admin' WHERE id = $1`, boss.ID)
	// The test database is shared: the platform's own page may be left from an earlier run.
	if _, err := e.db.Exec(t.Context(), `DELETE FROM startups WHERE slug = 'beginity'`); err != nil {
		t.Fatal(err)
	}
	page := func(slug string) map[string]any {
		return map[string]any{"i": map[string]any{"slug": slug, "name": "Beginity", "tagline": "Where founders begin", "stage": "Seed"}}
	}
	refused := func(u *user, query string, vars map[string]any, want string) {
		t.Helper()
		r := e.q(u, query, vars)
		if got := fmt.Sprintf("%+v", r.Errors); r.kind() != "validation" || !strings.Contains(got, want) {
			t.Fatalf("expected %q, got %q %s", want, r.kind(), got)
		}
	}
	refused(member, startupQ, page("beginity"), "That address is reserved. Choose another.")
	refused(member, startupQ, page("Bad Slug"), "Use 3–40 lowercase letters, numbers or hyphens.")
	refused(member, startupQ, page("new"), "That address is used by Beginity itself.")
	refused(boss, startupQ, page("new"), "That address is used by Beginity itself.")
	var s startupView
	e.ok(boss, startupQ, page("beginity"), "saveStartup", &s)
	if s.Slug != "beginity" {
		t.Fatalf("slug %q", s.Slug)
	}
	// Whoever holds a reserved address keeps it when they edit the page, admin or not.
	e.db.Exec(t.Context(), `UPDATE users SET role = 'member' WHERE id = $1`, boss.ID)
	edit := page("beginity")
	edit["i"].(map[string]any)["id"] = s.ID
	e.ok(boss, startupQ, edit, "saveStartup", &s)
	refused(boss, startupQ, page("support"), "That address is reserved. Choose another.")

	const profileQ = `mutation($i:ProfileInput!){ upsertProfile(input:$i){ id } }`
	name := func(u string) map[string]any {
		return map[string]any{"i": map[string]any{"username": u, "name": "Test User"}}
	}
	refused(member, profileQ, name("support"), "That username is reserved. Choose another.")
	refused(member, profileQ, name("edit"), "That username is used by Beginity itself.")
	refused(member, profileQ, name("No Spaces"), "Use 3–20 lowercase letters, numbers or underscores.")
	e.ok(member, profileQ, name(member.Username), "", nil)
	if _, err := e.db.Exec(t.Context(), `DELETE FROM startups WHERE slug = 'beginity'`); err != nil {
		t.Fatal(err)
	}
}
