package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/beginity/backend/internal/places"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ---------- search & discovery ----------

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(strings.ToLower(q)) + "%"
}

func (a *App) Search(ctx context.Context, query string, p *model.PageInput) (*model.SearchResults, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	q := strings.TrimSpace(query)
	if len([]rune(q)) < 2 || len([]rune(q)) > 80 {
		return nil, invalid("query", "Search for 2 to 80 characters.")
	}
	if err := a.rate(ctx, "search:"+v.String(), 120, time.Minute); err != nil {
		return nil, err
	}
	pat := likePattern(strings.TrimPrefix(q, "@"))
	out := &model.SearchResults{}
	pp, err := a.listProfiles(ctx, v, `pr.user_id <> $1 AND (pr.search_text LIKE $2 OR EXISTS (SELECT 1 FROM unnest(pr.skills || pr.interests) t WHERE lower(t) LIKE $2))`,
		"similarity(pr.search_text, $3) DESC, pr.display_name", page{limit: 10}, pat, strings.ToLower(q))
	if err != nil {
		return nil, err
	}
	out.People = pp.Items
	rows, err := a.DB.Query(ctx, `SELECT s.id, s.slug, s.name, s.tagline, s.logo_media_id, s.verified FROM startups s
		WHERE $1::uuid IS NOT NULL AND s.status = 'published' AND lower(s.name || ' ' || s.tagline) LIKE $2 ORDER BY s.follower_count DESC LIMIT 10`, v, pat)
	if err != nil {
		return nil, err
	}
	out.Startups = []*model.StartupSummary{}
	for rows.Next() {
		var s model.StartupSummary
		var id uuid.UUID
		var logo *uuid.UUID
		if err := rows.Scan(&id, &s.Slug, &s.Name, &s.Tagline, &logo, &s.Verified); err != nil {
			rows.Close()
			return nil, err
		}
		s.ID, s.Logo = id.String(), a.image(logo, "s128")
		out.Startups = append(out.Startups, &s)
	}
	rows.Close()
	posts, err := a.queryPosts(ctx, v, `p.audience <> 'group' AND (lower(p.body) LIKE $2 OR lower(COALESCE(p.topic, '')) LIKE $2)`, page{limit: 10}, pat)
	if err != nil {
		return nil, err
	}
	out.Posts = posts.Items
	stories, err := a.queryStories(ctx, v, "st.status = 'published' AND lower(st.title || ' ' || st.excerpt) LIKE $2", "st.published_at", page{limit: 10}, pat)
	if err != nil {
		return nil, err
	}
	out.Stories = stories.Items
	if out.Groups, err = a.loadGroups(ctx, v, "g.access = 'open' AND lower(g.name) LIKE $2", "g.created_at DESC", page{limit: 9}, pat); err != nil {
		return nil, err
	}
	return out, nil
}

const notInNetwork = `pr.user_id <> $1
  AND NOT EXISTS (SELECT 1 FROM connection_requests c WHERE c.status IN ('pending','accepted') AND ((c.sender_id = $1 AND c.recipient_id = pr.user_id) OR (c.sender_id = pr.user_id AND c.recipient_id = $1)))
  AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = $1 AND b.blocked_id = pr.user_id)
  AND pr.onboarding_completed_at IS NOT NULL`

// suggestionPool picks who "People you may know" is ranked from. Ranking every member for
// every request does not survive growth: with 100,000 members it took four seconds, on
// every page, because the list sits in the side column. The pool is bounded instead:
//
//   - mutual: the people the viewer's connections are connected to, most shared first;
//   - fresh:  the newest public members the viewer does not follow yet.
//
// Both are read off indexes (connection_requests by sender and by recipient,
// profiles_discover_idx), so the cost no longer depends on how many members there are.
// The OFFSET 0 in "does not follow yet" is deliberate: it keeps that test a single index
// lookup per candidate. Without it the planner may turn the test into a join that re-reads
// the viewer's whole follow list for every candidate (200 ms for someone following 5,000).
const suggestionPool = `
WITH conn AS (
  SELECT CASE WHEN sender_id = $1 THEN recipient_id ELSE sender_id END AS uid
  FROM connection_requests WHERE status = 'accepted' AND (sender_id = $1 OR recipient_id = $1)
), mutual AS (
  SELECT fof.uid, count(*) AS n FROM (
    SELECT c2.recipient_id AS uid FROM conn JOIN connection_requests c2 ON c2.sender_id = conn.uid AND c2.status = 'accepted'
    UNION ALL
    SELECT c2.sender_id FROM conn JOIN connection_requests c2 ON c2.recipient_id = conn.uid AND c2.status = 'accepted'
  ) fof
  WHERE fof.uid <> $1 AND fof.uid NOT IN (SELECT uid FROM conn)
  GROUP BY fof.uid ORDER BY count(*) DESC, fof.uid LIMIT 300
), fresh AS (
  SELECT np.user_id AS uid FROM profiles np
  WHERE np.onboarding_completed_at IS NOT NULL AND np.profile_visibility = 'public' AND np.user_id <> $1
    AND NOT EXISTS (SELECT 1 FROM follows nf WHERE nf.follower_id = $1 AND nf.followee_id = np.user_id OFFSET 0)
  ORDER BY np.created_at DESC, np.user_id LIMIT 500
)`

func (a *App) SuggestedPeople(ctx context.Context, p *model.PageInput) (*model.ProfilePage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	// Rank within the pool: mutual connections, then shared skills/interests, then newest.
	return a.listProfilesWith(ctx, v, suggestionPool, notInNetwork+` AND NOT EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = $1 AND f.followee_id = pr.user_id)
		AND pr.profile_visibility = 'public'
		AND pr.user_id IN (SELECT uid FROM mutual UNION ALL SELECT uid FROM fresh)`,
		`COALESCE((SELECT m.n FROM mutual m WHERE m.uid = pr.user_id), 0) DESC,
		 cardinality(ARRAY(SELECT unnest(pr.skills || pr.interests) INTERSECT SELECT unnest((SELECT mine.skills || mine.interests FROM profiles mine WHERE mine.user_id = $1)))) DESC,
		 pr.created_at DESC, pr.user_id`, pg)
}

func (a *App) Matches(ctx context.Context) ([]*model.Match, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	var mine struct {
		kind, loc                string
		cofounder, investing     bool
		radius                   string
		skills, interests, goals []string
	}
	err = a.DB.QueryRow(ctx, `SELECT pr.member_type, lower(pr.location_label), COALESCE(s.open_to_cofounder, true), COALESCE(s.open_to_investing, false),
		COALESCE(s.location_radius, 'Global'), pr.skills, pr.interests, pr.goals
		FROM profiles pr LEFT JOIN user_settings s ON s.user_id = pr.user_id WHERE pr.user_id = $1`, v).
		Scan(&mine.kind, &mine.loc, &mine.cofounder, &mine.investing, &mine.radius, &mine.skills, &mine.interests, &mine.goals)
	if noRows(err) {
		return []*model.Match{}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := a.DB.Query(ctx, `SELECT pr.user_id, pr.member_type, lower(pr.location_label), COALESCE(s.open_to_cofounder, true), COALESCE(s.open_to_investing, false),
		ARRAY(SELECT lower(x) FROM unnest(pr.skills) x INTERSECT SELECT lower(y) FROM unnest($2::text[]) y),
		ARRAY(SELECT lower(x) FROM unnest(pr.interests) x INTERSECT SELECT lower(y) FROM unnest($3::text[]) y)
		FROM profiles pr JOIN users u ON u.id = pr.user_id LEFT JOIN user_settings s ON s.user_id = pr.user_id
		WHERE u.account_status = 'active' AND `+notInNetwork+` AND pr.profile_visibility = 'public'
		  AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = pr.user_id AND b.blocked_id = $1)
		  AND NOT EXISTS (SELECT 1 FROM match_decisions d WHERE d.user_id = $1 AND d.candidate_id = pr.user_id)
		LIMIT 500`, v, mine.skills, mine.interests)
	if err != nil {
		return nil, err
	}
	type cand struct {
		id      uuid.UUID
		score   int
		reasons []string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var kind, loc string
		var cof, inv bool
		var skills, interests []string
		if err := rows.Scan(&c.id, &kind, &loc, &cof, &inv, &skills, &interests); err != nil {
			rows.Close()
			return nil, err
		}
		if len(interests) > 0 {
			c.score += min(30, 10*len(interests))
			c.reasons = append(c.reasons, "Shared focus: "+strings.Join(interests[:min(3, len(interests))], ", "))
		}
		if len(skills) > 0 {
			c.score += min(20, 7*len(skills))
			c.reasons = append(c.reasons, "Overlapping skills: "+strings.Join(skills[:min(3, len(skills))], ", "))
		}
		if mine.cofounder && cof && (kind == "Founder" || kind == "Builder" || kind == "Aspiring Founder") {
			c.score += 25
			c.reasons = append(c.reasons, "Both open to co-founder matches")
		}
		if (mine.investing && (kind == "Founder" || kind == "Aspiring Founder")) || (inv && (mine.kind == "Founder" || mine.kind == "Aspiring Founder")) {
			c.score += 20
			c.reasons = append(c.reasons, "Investor and founder fit")
		}
		if mine.kind == "Founder" && kind == "Builder" || mine.kind == "Builder" && kind == "Founder" {
			c.score += 10
			c.reasons = append(c.reasons, "Complementary roles: "+mine.kind+" and "+kind)
		}
		if loc != "" && loc == mine.loc {
			c.score += 15
			c.reasons = append(c.reasons, "Same location")
		} else if mine.radius == "Local" {
			c.score -= 15
		}
		if c.score >= 20 {
			cands = append(cands, c)
		}
	}
	rows.Close()
	// top 10 by score
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && cands[j].score > cands[j-1].score; j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	if len(cands) > 10 {
		cands = cands[:10]
	}
	out := []*model.Match{}
	for _, c := range cands {
		p, err := a.profileByID(ctx, v, c.id)
		if err != nil {
			return nil, err
		}
		if p != nil {
			out = append(out, &model.Match{Profile: p, Score: int32(min(99, c.score)), Reasons: c.reasons})
		}
	}
	return out, nil
}

func (a *App) DecideMatch(ctx context.Context, userID string, d model.MatchDecision) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	t, err := a.target(ctx, v, userID)
	if err != nil {
		return false, err
	}
	dec := strings.ToLower(string(d))
	if _, err := a.DB.Exec(ctx, `INSERT INTO match_decisions (user_id, candidate_id, decision) VALUES ($1,$2,$3)
		ON CONFLICT (user_id, candidate_id) DO UPDATE SET decision = EXCLUDED.decision, created_at = now()`, v, t, dec); err != nil {
		return false, err
	}
	if d == model.MatchDecisionConnect {
		if _, err := a.RequestConnection(ctx, userID); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (a *App) ResetMatches(ctx context.Context) (int32, error) {
	v, err := me(ctx)
	if err != nil {
		return 0, err
	}
	tag, err := a.DB.Exec(ctx, `DELETE FROM match_decisions WHERE user_id = $1 AND decision = 'pass'`, v)
	return int32(tag.RowsAffected()), err
}

// ---------- settings ----------

func (a *App) Settings(ctx context.Context) (*model.Settings, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	var s model.Settings
	var vis *string
	var showFollowers *bool
	err = a.DB.QueryRow(ctx, `SELECT u.email, p.profile_visibility, p.followers_visible,
		COALESCE(s.messages_from,'everyone'), COALESCE(s.notify_connections,true), COALESCE(s.notify_opportunities,true), COALESCE(s.notify_messages,true),
		COALESCE(s.notify_engagement,true), COALESCE(s.weekly_digest,false), COALESCE(s.open_to_cofounder,true), COALESCE(s.open_to_investing,false),
		COALESCE(s.location_radius,'Global'), COALESCE(s.theme,'system')
		FROM users u LEFT JOIN profiles p ON p.user_id = u.id LEFT JOIN user_settings s ON s.user_id = u.id WHERE u.id = $1`, v).
		Scan(&s.Email, &vis, &showFollowers, &s.MessagesFrom, &s.NotifyConnections, &s.NotifyOpportunities, &s.NotifyMessages, &s.NotifyEngagement,
			&s.WeeklyDigest, &s.OpenToCofounder, &s.OpenToInvesting, &s.LocationRadius, &s.Theme)
	if err != nil {
		return nil, err
	}
	s.ProfileVisible = vis == nil || *vis == "public"
	s.ShowFollowers = showFollowers == nil || *showFollowers
	return &s, nil
}

func (a *App) UpdateSettings(ctx context.Context, in model.SettingsInput) (*model.Settings, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if in.MessagesFrom != nil && *in.MessagesFrom != "everyone" && *in.MessagesFrom != "connections" {
		return nil, invalid("messagesFrom", "Choose everyone or connections.")
	}
	if in.LocationRadius != nil && !map[string]bool{"Local": true, "Country": true, "Global": true}[*in.LocationRadius] {
		return nil, invalid("locationRadius", "Choose Local, Country or Global.")
	}
	if in.Theme != nil && !map[string]bool{"system": true, "light": true, "dark": true}[*in.Theme] {
		return nil, invalid("theme", "Choose system, light or dark.")
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if in.ProfileVisible != nil || in.ShowFollowers != nil {
			if err := a.requireProfile(ctx, tx, v); err != nil {
				return err
			}
			var vis *string
			if in.ProfileVisible != nil {
				s := "connections"
				if *in.ProfileVisible {
					s = "public"
				}
				vis = &s
			}
			if _, err := tx.Exec(ctx, `UPDATE profiles SET profile_visibility = COALESCE($2, profile_visibility), followers_visible = COALESCE($3, followers_visible) WHERE user_id = $1`,
				v, vis, in.ShowFollowers); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO user_settings (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, v)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE user_settings SET
			messages_from = COALESCE($2, messages_from), notify_connections = COALESCE($3, notify_connections),
			notify_opportunities = COALESCE($4, notify_opportunities), notify_messages = COALESCE($5, notify_messages),
			notify_engagement = COALESCE($6, notify_engagement), weekly_digest = COALESCE($7, weekly_digest),
			open_to_cofounder = COALESCE($8, open_to_cofounder), open_to_investing = COALESCE($9, open_to_investing),
			location_radius = COALESCE($10, location_radius), theme = COALESCE($11, theme), updated_at = now() WHERE user_id = $1`,
			v, in.MessagesFrom, in.NotifyConnections, in.NotifyOpportunities, in.NotifyMessages, in.NotifyEngagement, in.WeeklyDigest,
			in.OpenToCofounder, in.OpenToInvesting, in.LocationRadius, in.Theme)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.Settings(ctx)
}

// ---------- data export & account deletion ----------

// ExportMyData returns everything the account created or controls, as JSON.
func (a *App) ExportMyData(ctx context.Context) (string, error) {
	v, err := me(ctx)
	if err != nil {
		return "", err
	}
	if err := a.rate(ctx, "export:"+v.String(), 5, 24*time.Hour); err != nil {
		return "", err
	}
	sections := map[string]string{
		"account":       `SELECT id, email, email_verified_at, created_at FROM users WHERE id = $1`,
		"profile":       `SELECT username, display_name, headline, biography, location_label, member_type, goals, skills, interests, experience, profile_visibility, followers_visible, created_at FROM profiles WHERE user_id = $1`,
		"settings":      `SELECT * FROM user_settings WHERE user_id = $1`,
		"sessions":      `SELECT id, device_label, created_at, last_seen_at, revoked_at FROM sessions WHERE user_id = $1`,
		"following":     `SELECT followee_id, created_at FROM follows WHERE follower_id = $1`,
		"followers":     `SELECT follower_id, created_at FROM follows WHERE followee_id = $1`,
		"connections":   `SELECT sender_id, recipient_id, status, created_at FROM connection_requests WHERE sender_id = $1 OR recipient_id = $1`,
		"blocks":        `SELECT blocked_id, created_at FROM blocks WHERE blocker_id = $1`,
		"posts":         `SELECT id, body, topic, audience, group_id, media_id, status, created_at, edited_at FROM posts WHERE author_id = $1`,
		"comments":      `SELECT id, post_id, parent_id, body, status, created_at FROM comments WHERE author_id = $1`,
		"likes":         `SELECT post_id, created_at FROM post_reactions WHERE user_id = $1`,
		"saved":         `SELECT target_type, target_id, created_at FROM saved_items WHERE user_id = $1`,
		"media":         `SELECT id, kind, title, description, category, visibility, status, created_at FROM media_items WHERE owner_id = $1`,
		"stories":       `SELECT id, title, excerpt, body, category, status, published_at, updated_at FROM stories WHERE author_id = $1`,
		"groups":        `SELECT group_id, role, status, joined_at FROM group_members WHERE user_id = $1`,
		"messages_sent": `SELECT conversation_id, body, created_at FROM messages WHERE sender_id = $1`,
		"startups":      `SELECT s.id, s.slug, s.name, sm.role FROM startup_members sm JOIN startups s ON s.id = sm.startup_id WHERE sm.user_id = $1`,
		"applications":  `SELECT opportunity_id, pitch, status, created_at, updated_at FROM applications WHERE applicant_id = $1`,
		"reports_filed": `SELECT target_type, target_id, reason, details, status, created_at FROM reports WHERE reporter_id = $1`,
		"notifications": `SELECT kind, text, href, read_at, created_at FROM notifications WHERE user_id = $1`,
	}
	out := map[string]any{"exportedAt": ts(a.now()), "format": "beginity-export-v1"}
	for name, q := range sections {
		var raw []byte
		if err := a.DB.QueryRow(ctx, `SELECT COALESCE(json_agg(t), '[]'::json) FROM (`+q+`) t`, v).Scan(&raw); err != nil {
			return "", fmt.Errorf("export %s: %w", name, err)
		}
		out[name] = json.RawMessage(raw)
	}
	// The phone number is stored encrypted, so it is added here in readable form.
	var phoneCipher []byte
	var phoneCountry *string
	var phoneVerified bool
	err = a.DB.QueryRow(ctx, `SELECT phone_e164_ciphertext, phone_country, phone_verified_at IS NOT NULL FROM profiles WHERE user_id = $1`, v).Scan(&phoneCipher, &phoneCountry, &phoneVerified)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("export phone: %w", err)
	}
	if len(phoneCipher) > 0 {
		if phone, err := a.openPhone(v, phoneCipher); err == nil {
			out["phone"] = map[string]any{"number": phone, "country": phoneCountry, "verified": phoneVerified}
		}
	}
	_, _ = a.DB.Exec(ctx, `INSERT INTO data_exports (user_id) VALUES ($1)`, v)
	a.audit(ctx, v, "account.export", "user", v.String(), "completed")
	b, err := json.Marshal(out)
	return string(b), err
}

// DeleteAccount: revokes all sessions, removes the profile and personal data,
// queues every media asset for deletion in the media service, and leaves
// other people's conversations intact with the sender shown as "Former member".
func (a *App) DeleteAccount(ctx context.Context, confirmEmail string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var email string
		if err := tx.QueryRow(ctx, `SELECT email FROM users WHERE id = $1 FOR UPDATE`, v).Scan(&email); err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(confirmEmail), email) {
			return invalid("confirmEmail", "Type your account email to confirm.")
		}
		// Startups where this user is the only founder are closed.
		stmts := []string{
			`UPDATE startups SET status = 'removed' WHERE id IN (SELECT startup_id FROM startup_members sm WHERE sm.user_id = $1 AND sm.role = 'founder'
			   AND NOT EXISTS (SELECT 1 FROM startup_members o WHERE o.startup_id = sm.startup_id AND o.role = 'founder' AND o.user_id <> $1))`,
			`INSERT INTO media_outbox (asset_id, owner_id, action) SELECT id, owner_id, 'delete' FROM media_items WHERE owner_id = $1 AND status = 'published'`,
			`UPDATE media_items SET status = 'removed' WHERE owner_id = $1`,
			`UPDATE posts SET status = 'removed' WHERE author_id = $1`,
			`UPDATE comments SET status = 'removed' WHERE author_id = $1`,
			`UPDATE stories SET status = 'removed' WHERE author_id = $1`,
			`DELETE FROM follows WHERE follower_id = $1 OR followee_id = $1`,
			`DELETE FROM connection_requests WHERE sender_id = $1 OR recipient_id = $1`,
			`DELETE FROM group_members WHERE user_id = $1`,
			`DELETE FROM startup_members WHERE user_id = $1`,
			`DELETE FROM saved_items WHERE user_id = $1`,
			`DELETE FROM match_decisions WHERE user_id = $1 OR candidate_id = $1`,
			`DELETE FROM notifications WHERE user_id = $1 OR actor_id = $1`,
			`UPDATE applications SET status = 'withdrawn', pitch = '[withdrawn: account deleted]' WHERE applicant_id = $1`,
			`UPDATE messages SET body = '[message from a deleted account]' WHERE sender_id = $1`,
			`UPDATE sessions SET revoked_at = now(), revoked_reason = 'account_deleted' WHERE user_id = $1 AND revoked_at IS NULL`,
			`UPDATE biometric_devices SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`,
			`DELETE FROM user_settings WHERE user_id = $1`,
			// Uploads still waiting for staff, or refused, exist only in the media service.
			`INSERT INTO media_outbox (asset_id, owner_id, action) SELECT media_id, author_id, 'delete' FROM moderation_cases
			   WHERE author_id = $1 AND media_id IS NOT NULL AND media_purged_at IS NULL AND status IN ('open', 'blocked', 'rejected')`,
			`DELETE FROM moderation_cases WHERE author_id = $1`,
			`DELETE FROM profiles WHERE user_id = $1`,
			`UPDATE users SET account_status = 'deleted', deleted_at = now(), email = 'deleted+' || id || '@deleted.invalid', updated_at = now() WHERE id = $1`,
		}
		for _, s := range stmts {
			if _, err := tx.Exec(ctx, s, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	a.audit(ctx, v, "account.delete", "user", v.String(), "completed")
	return true, nil
}

// ---------- reports & moderation ----------

var reportTables = map[model.ReportTarget]string{
	model.ReportTargetUser: "users", model.ReportTargetPost: "posts", model.ReportTargetComment: "comments", model.ReportTargetStory: "stories",
	model.ReportTargetMedia: "media_items", model.ReportTargetStartup: "startups", model.ReportTargetOpportunity: "opportunities",
	model.ReportTargetGroup: "groups", model.ReportTargetMessage: "messages",
}

func (a *App) Report(ctx context.Context, t model.ReportTarget, targetID string, reason model.ReportReason, details *string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	id, err := parseID(targetID)
	if err != nil {
		return false, err
	}
	d, err := optText("details", details, 2000)
	if err != nil {
		return false, err
	}
	if err := a.rate(ctx, "report:"+v.String(), 30, 24*time.Hour); err != nil {
		return false, err
	}
	table, ok := reportTables[t]
	if !ok {
		return false, invalid("targetType", "Unknown target.")
	}
	var exists bool
	q := `SELECT EXISTS (SELECT 1 FROM ` + table + ` WHERE id = $1)`
	if t == model.ReportTargetMessage { // only messages the reporter received
		q = `SELECT EXISTS (SELECT 1 FROM messages m JOIN conversation_members cm ON cm.conversation_id = m.conversation_id AND cm.user_id = $2 WHERE m.id = $1)`
		if err := a.DB.QueryRow(ctx, q, id, v).Scan(&exists); err != nil {
			return false, err
		}
	} else if err := a.DB.QueryRow(ctx, q, id).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, errNotFound
	}
	_, err = a.DB.Exec(ctx, `INSERT INTO reports (reporter_id, target_type, target_id, reason, details) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (reporter_id, target_type, target_id) DO UPDATE SET reason = EXCLUDED.reason, details = EXCLUDED.details, status = 'open'`,
		v, strings.ToLower(string(t)), id, strings.ToLower(string(reason)), d)
	return err == nil, err
}

func (a *App) requireModerator(ctx context.Context, v uuid.UUID) error {
	var role string
	if err := a.DB.QueryRow(ctx, `SELECT role FROM users WHERE id = $1 AND account_status = 'active'`, v).Scan(&role); err != nil {
		return err
	}
	if role != "moderator" && role != "admin" {
		return errForbidden
	}
	return nil
}

func (a *App) ReportsQueue(ctx context.Context, p *model.PageInput) (*model.ReportPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.requireModerator(ctx, v); err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	cond, kargs := pg.keyset("r.created_at", "r.id", 2)
	rows, err := a.DB.Query(ctx, `SELECT r.id, `+summaryCols+`, r.target_type, r.target_id, r.reason, r.details, r.status, r.created_at
		FROM reports r JOIN profiles ap ON ap.user_id = r.reporter_id WHERE r.status = 'open' AND $1::uuid IS NOT NULL AND `+cond+`
		ORDER BY r.created_at DESC, r.id DESC LIMIT `+itoa(pg.limit+1), append([]any{v}, kargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &model.ReportPage{Items: []*model.Report{}}
	var lastT time.Time
	var lastID uuid.UUID
	for rows.Next() {
		var r model.Report
		var id, uid, tid uuid.UUID
		var uname, name, headline string
		var avatar *uuid.UUID
		var verified bool
		var created time.Time
		if err := rows.Scan(&id, &uid, &uname, &name, &headline, &avatar, &verified, &r.TargetType, &tid, &r.Reason, &r.Details, &r.Status, &created); err != nil {
			return nil, err
		}
		if len(out.Items) == pg.limit {
			out.NextCursor = cursor(lastT, lastID)
			break
		}
		r.ID, r.TargetID, r.CreatedAt, r.Reporter = id.String(), tid.String(), ts(created), a.scanSummary(uid, uname, name, headline, avatar, verified)
		out.Items = append(out.Items, &r)
		lastT, lastID = created, id
	}
	return out, rows.Err()
}

func (a *App) ResolveReport(ctx context.Context, id string, action model.ModerationAction) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	if err := a.requireModerator(ctx, v); err != nil {
		return false, err
	}
	rid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var t string
		var target uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT target_type, target_id FROM reports WHERE id = $1 AND status = 'open' FOR UPDATE`, rid).Scan(&t, &target); err != nil {
			return errNotFound
		}
		status := "dismissed"
		if action == model.ModerationActionRemoveContent {
			status = "actioned"
			q := map[string]string{
				"post":        `UPDATE posts SET status = 'removed' WHERE id = $1`,
				"comment":     `UPDATE comments SET status = 'removed' WHERE id = $1`,
				"story":       `UPDATE stories SET status = 'removed' WHERE id = $1`,
				"media":       `UPDATE media_items SET status = 'removed' WHERE id = $1`,
				"startup":     `UPDATE startups SET status = 'removed' WHERE id = $1`,
				"opportunity": `UPDATE opportunities SET status = 'removed' WHERE id = $1`,
				"group":       `UPDATE groups SET status = 'removed' WHERE id = $1`,
				"message":     `UPDATE messages SET body = '[removed by moderation]' WHERE id = $1`,
				"user":        `UPDATE users SET account_status = 'suspended' WHERE id = $1 AND role = 'member'`,
			}[t]
			if _, err := tx.Exec(ctx, q, target); err != nil {
				return err
			}
			if t == "user" {
				if _, err := tx.Exec(ctx, `UPDATE sessions SET revoked_at = now(), revoked_reason = 'revoked_by_user' WHERE user_id = $1 AND revoked_at IS NULL`, target); err != nil {
					return err
				}
			}
			if t == "media" {
				if _, err := tx.Exec(ctx, `INSERT INTO media_outbox (asset_id, owner_id, action) SELECT id, owner_id, 'delete' FROM media_items WHERE id = $1`, target); err != nil {
					return err
				}
			}
		}
		// Resolve every open report on the same target.
		_, err := tx.Exec(ctx, `UPDATE reports SET status = $3, resolved_by = $2, resolved_at = now() WHERE target_type = $4 AND target_id = $1 AND status = 'open'`, target, v, status, t)
		return err
	})
	if err == nil {
		a.audit(ctx, v, "moderation."+strings.ToLower(string(action)), "report", rid.String(), "completed")
	}
	return err == nil, err
}

// Places finds towns and cities by name for the location pickers; see the places package.
// It needs a session, so the list cannot be harvested anonymously, and is limited per member
// generously enough for a search on every keystroke.
func (a *App) Places(ctx context.Context, query string) ([]string, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "places:"+v.String(), 300, time.Minute); err != nil {
		return nil, err
	}
	return places.Search(truncate(query, 80), 20), nil
}
