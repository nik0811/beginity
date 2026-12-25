package app

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/beginity/backend/graph/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ---------- stories (long-form articles) ----------

// storyVisible (alias st): published and author visible to viewer, or own story.
const storyVisible = `(st.author_id = $1 OR (st.status = 'published'
  AND EXISTS (SELECT 1 FROM users su JOIN profiles sp ON sp.user_id = su.id WHERE su.id = st.author_id AND su.account_status = 'active'
              AND (sp.profile_visibility = 'public' OR EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = st.author_id) OR (cr.sender_id = st.author_id AND cr.recipient_id = $1)))))
  AND NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = $1 AND b.blocked_id = st.author_id) OR (b.blocker_id = st.author_id AND b.blocked_id = $1))))
  AND st.status <> 'removed'`

const storySelect = `
SELECT st.id, ` + summaryCols + `, st.title, st.excerpt, st.body, st.category, st.cover_media_id, st.status, st.featured, st.word_count,
       EXISTS (SELECT 1 FROM saved_items s WHERE s.user_id = $1 AND s.target_type = 'story' AND s.target_id = st.id),
       st.published_at, st.updated_at
FROM stories st JOIN profiles ap ON ap.user_id = st.author_id
WHERE ` + storyVisible

func (a *App) scanStories(rows pgx.Rows, viewer uuid.UUID) ([]*model.Story, []time.Time, []uuid.UUID, error) {
	defer rows.Close()
	out := []*model.Story{}
	var times []time.Time
	var ids []uuid.UUID
	for rows.Next() {
		var s model.Story
		var id, author uuid.UUID
		var uname, name, headline string
		var avatar, cover *uuid.UUID
		var verified bool
		var words int
		var published *time.Time
		var updated time.Time
		if err := rows.Scan(&id, &author, &uname, &name, &headline, &avatar, &verified, &s.Title, &s.Excerpt, &s.Body, &s.Category, &cover,
			&s.Status, &s.Featured, &words, &s.Saved, &published, &updated); err != nil {
			return nil, nil, nil, err
		}
		s.ID, s.Author = id.String(), a.scanSummary(author, uname, name, headline, avatar, verified)
		s.Cover = a.image(cover, "w1600")
		if cover != nil {
			c := cover.String()
			s.CoverMediaID = &c
		}
		s.ReadMinutes = int32(max(1, (words+199)/200))
		s.CanEdit = author == viewer
		s.PublishedAt, s.UpdatedAt = tsp(published), ts(updated)
		out = append(out, &s)
		t := updated
		if published != nil {
			t = *published
		}
		times = append(times, t)
		ids = append(ids, id)
	}
	return out, times, ids, rows.Err()
}

func (a *App) Stories(ctx context.Context, tab model.StoryTab, p *model.PageInput) (*model.StoryPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	if tab == model.StoryTabFeatured {
		// Ranked: editor-featured first, then saves in the last 30 days, then recency.
		rows, err := a.DB.Query(ctx, storySelect+` AND st.status = 'published'
			ORDER BY st.featured DESC,
			  (SELECT count(*) FROM saved_items s WHERE s.target_type = 'story' AND s.target_id = st.id AND s.created_at > now() - interval '30 days') DESC,
			  st.published_at DESC, st.id DESC
			LIMIT `+itoa(pg.limit+1)+` OFFSET `+itoa(pg.off), v)
		if err != nil {
			return nil, err
		}
		items, _, _, err := a.scanStories(rows, v)
		if err != nil {
			return nil, err
		}
		out := &model.StoryPage{Items: items}
		if len(items) > pg.limit {
			out.Items, out.NextCursor = items[:pg.limit], offCursor(pg.off+pg.limit)
		}
		return out, nil
	}
	return a.queryStories(ctx, v, "st.status = 'published'", "st.published_at", pg)
}

func (a *App) queryStories(ctx context.Context, v uuid.UUID, extra, timeCol string, pg page, args ...any) (*model.StoryPage, error) {
	cond, kargs := pg.keyset(timeCol, "st.id", len(args)+2)
	rows, err := a.DB.Query(ctx, storySelect+" AND "+extra+" AND "+cond+" ORDER BY "+timeCol+" DESC, st.id DESC LIMIT "+itoa(pg.limit+1),
		append(append([]any{v}, args...), kargs...)...)
	if err != nil {
		return nil, err
	}
	items, times, ids, err := a.scanStories(rows, v)
	if err != nil {
		return nil, err
	}
	out := &model.StoryPage{Items: items}
	if len(items) > pg.limit {
		out.Items, out.NextCursor = items[:pg.limit], cursor(times[pg.limit-1], ids[pg.limit-1])
	}
	return out, nil
}

// UserStories lists a member's published stories, newest first.
func (a *App) UserStories(ctx context.Context, username string, p *model.PageInput) (*model.StoryPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	return a.queryStories(ctx, v, "st.status = 'published' AND lower(ap.username) = lower($2)", "st.published_at", pg, strings.TrimPrefix(username, "@"))
}

func (a *App) MyStories(ctx context.Context, p *model.PageInput) (*model.StoryPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	return a.queryStories(ctx, v, "st.author_id = $1", "st.updated_at", pg)
}

func (a *App) Story(ctx context.Context, id string) (*model.Story, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	rows, err := a.DB.Query(ctx, storySelect+" AND st.id = $2", v, sid)
	if err != nil {
		return nil, err
	}
	items, _, _, err := a.scanStories(rows, v)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

func (a *App) SaveStory(ctx context.Context, in model.StoryInput) (*model.Story, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "story", held("saveStory", "", in), in.Title, in.Excerpt, in.Body); err != nil {
		return nil, err
	}
	title, err := cleanText("title", in.Title, 5, 140)
	if err != nil {
		return nil, err
	}
	excerpt, err := cleanText("excerpt", in.Excerpt, 10, 300)
	if err != nil {
		return nil, err
	}
	category, err := cleanText("category", in.Category, 2, 40)
	if err != nil {
		return nil, err
	}
	var body []string
	words := 0
	for _, para := range in.Body {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		if utf8.RuneCountInString(para) > 5000 {
			return nil, invalid("body", "Each paragraph must be at most 5,000 characters.")
		}
		words += len(strings.Fields(para))
		body = append(body, para)
	}
	if len(body) == 0 || len(body) > 200 {
		return nil, invalid("body", "Write between 1 and 200 paragraphs.")
	}
	var cover *uuid.UUID
	if in.CoverMediaID != nil {
		c, err := parseID(*in.CoverMediaID)
		if err != nil {
			return nil, invalid("coverMediaId", "Upload a cover image first.")
		}
		var ok bool
		if err := a.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published' AND kind IN ('image','banner'))`, c, v).Scan(&ok); err != nil {
			return nil, err
		}
		if !ok {
			return nil, invalid("coverMediaId", "Upload a cover image first.")
		}
		cover = &c
	}
	if err := a.requireProfile(ctx, a.DB, v); err != nil {
		return nil, err
	}
	var id uuid.UUID
	if in.ID == nil {
		if err := a.rate(ctx, "story:"+v.String(), 20, 24*time.Hour); err != nil {
			return nil, err
		}
		err = a.DB.QueryRow(ctx, `INSERT INTO stories (author_id, title, excerpt, body, category, cover_media_id, word_count) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			v, title, excerpt, body, category, cover, words).Scan(&id)
	} else {
		if id, err = parseID(*in.ID); err != nil {
			return nil, err
		}
		var tag interface{ RowsAffected() int64 }
		tag, err = a.DB.Exec(ctx, `UPDATE stories SET title = $3, excerpt = $4, body = $5, category = $6, cover_media_id = $7, word_count = $8, updated_at = now()
			WHERE id = $1 AND author_id = $2 AND status <> 'removed'`, id, v, title, excerpt, body, category, cover, words)
		if err == nil && tag.RowsAffected() == 0 {
			return nil, errNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	return a.Story(ctx, id.String())
}

func (a *App) setStoryStatus(ctx context.Context, id string, publish bool) (*model.Story, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	q := `UPDATE stories SET status = 'published', published_at = COALESCE(published_at, now()), updated_at = now() WHERE id = $1 AND author_id = $2 AND status <> 'removed'`
	if !publish {
		q = `UPDATE stories SET status = 'draft', published_at = NULL, updated_at = now() WHERE id = $1 AND author_id = $2 AND status <> 'removed'`
	}
	tag, err := a.DB.Exec(ctx, q, sid, v)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errNotFound
	}
	return a.Story(ctx, id)
}

func (a *App) PublishStory(ctx context.Context, id string) (*model.Story, error) {
	return a.setStoryStatus(ctx, id, true)
}

func (a *App) UnpublishStory(ctx context.Context, id string) (*model.Story, error) {
	return a.setStoryStatus(ctx, id, false)
}

func (a *App) DeleteStory(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	sid, err := parseID(id)
	if err != nil {
		return false, err
	}
	tag, err := a.DB.Exec(ctx, `UPDATE stories SET status = 'removed', updated_at = now() WHERE id = $1 AND author_id = $2 AND status <> 'removed'`, sid, v)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, errNotFound
	}
	return true, nil
}

// ---------- groups ----------

// groupVisible (alias g): open groups, or groups the viewer belongs to / was invited to.
const groupVisible = `g.status = 'active' AND (g.access = 'open' OR EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = $1))`

const groupSelect = `
SELECT g.id, g.name, g.description, g.access, g.created_at,
       (SELECT count(*) FROM group_members gm WHERE gm.group_id = g.id AND gm.status = 'active'),
       (SELECT role FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = $1),
       (SELECT status FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = $1)
FROM groups g WHERE ` + groupVisible

func (a *App) loadGroups(ctx context.Context, v uuid.UUID, extra, order string, pg page, args ...any) ([]*model.Group, error) {
	rows, err := a.DB.Query(ctx, groupSelect+" AND "+extra+" ORDER BY "+order+" LIMIT "+itoa(pg.limit+1)+" OFFSET "+itoa(pg.off), append([]any{v}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*model.Group{}
	for rows.Next() {
		var g model.Group
		var id uuid.UUID
		var access string
		var created time.Time
		if err := rows.Scan(&id, &g.Name, &g.Description, &access, &created, &g.MemberCount, &g.MyRole, &g.MyStatus); err != nil {
			return nil, err
		}
		g.ID, g.CreatedAt = id.String(), ts(created)
		g.Access = model.GroupAccess(strings.ToUpper(access))
		g.Members = []*model.GroupMember{}
		out = append(out, &g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, g := range out {
		// Members are listed to members, or to anyone for open groups.
		if g.Access != model.GroupAccessOpen && (g.MyStatus == nil || *g.MyStatus != "active") {
			continue
		}
		mrows, err := a.DB.Query(ctx, `SELECT `+summaryCols+`, gm.role, gm.status FROM group_members gm JOIN profiles ap ON ap.user_id = gm.user_id
			JOIN users u ON u.id = gm.user_id WHERE gm.group_id = $1 AND u.account_status = 'active' AND (gm.status = 'active' OR $2::boolean)
			ORDER BY CASE gm.role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, ap.display_name LIMIT 200`,
			uuid.MustParse(g.ID), g.MyRole != nil && (*g.MyRole == "owner" || *g.MyRole == "admin"))
		if err != nil {
			return nil, err
		}
		for mrows.Next() {
			var id uuid.UUID
			var uname, name, headline, role, status string
			var avatar *uuid.UUID
			var verified bool
			if err := mrows.Scan(&id, &uname, &name, &headline, &avatar, &verified, &role, &status); err != nil {
				mrows.Close()
				return nil, err
			}
			g.Members = append(g.Members, &model.GroupMember{Profile: a.scanSummary(id, uname, name, headline, avatar, verified), Role: role, Status: status})
		}
		mrows.Close()
	}
	return out, nil
}

func (a *App) Groups(ctx context.Context, f model.GroupFilter, p *model.PageInput) (*model.GroupPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	where, order := "EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = $1)", "g.created_at DESC, g.id"
	if f == model.GroupFilterDiscover {
		where = "g.access = 'open' AND NOT EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = g.id AND gm.user_id = $1 AND gm.status = 'active')"
		order = "(SELECT count(*) FROM group_members gm WHERE gm.group_id = g.id AND gm.status = 'active') DESC, g.created_at DESC, g.id"
	}
	gs, err := a.loadGroups(ctx, v, where, order, pg)
	if err != nil {
		return nil, err
	}
	out := &model.GroupPage{Items: gs}
	if len(gs) > pg.limit {
		out.Items, out.NextCursor = gs[:pg.limit], offCursor(pg.off+pg.limit)
	}
	return out, nil
}

func (a *App) Group(ctx context.Context, id string) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	gid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	gs, err := a.loadGroups(ctx, v, "g.id = $2", "g.id", page{limit: 1}, gid)
	if err != nil || len(gs) == 0 {
		return nil, err
	}
	return gs[0], nil
}

func groupFields(in model.GroupInput) (string, string, string, error) {
	name, err := cleanText("name", in.Name, 3, 60)
	if err != nil {
		return "", "", "", err
	}
	desc, err := optText("description", in.Description, 500)
	if err != nil {
		return "", "", "", err
	}
	access := "open"
	if in.Access == model.GroupAccessInviteOnly {
		access = "invite_only"
	}
	return name, desc, access, nil
}

func (a *App) invite(ctx context.Context, tx pgx.Tx, v, gid uuid.UUID, groupName string, ids []string) error {
	if len(ids) > 100 {
		return invalid("memberIds", "Invite at most 100 people at a time.")
	}
	for _, s := range ids {
		uid, err := uuid.Parse(s)
		if err != nil || uid == v {
			return invalid("memberIds", "Choose people on Beginity.")
		}
		tag, err := tx.Exec(ctx, `INSERT INTO group_members (group_id, user_id, role, status, invited_by)
			SELECT $1, $2, 'member', 'invited', $3
			WHERE EXISTS (SELECT 1 FROM users u JOIN profiles p ON p.user_id = u.id WHERE u.id = $2 AND u.account_status = 'active')
			  AND NOT EXISTS (SELECT 1 FROM blocks WHERE (blocker_id = $2 AND blocked_id = $3) OR (blocker_id = $3 AND blocked_id = $2))
			ON CONFLICT DO NOTHING`, gid, uid, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			if err := notify(ctx, tx, uid, v, "group", displayName(ctx, tx, v)+" invited you to "+groupName, "/groups/"+gid.String(), "ginv:"+gid.String()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) CreateGroup(ctx context.Context, in model.GroupInput) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "group", held("createGroup", "", in), in.Name, in.Description); err != nil {
		return nil, err
	}
	name, desc, access, err := groupFields(in)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "group:"+v.String(), 10, 24*time.Hour); err != nil {
		return nil, err
	}
	var gid uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO groups (name, description, access, created_by) VALUES ($1,$2,$3,$4) RETURNING id`, name, desc, access, v).Scan(&gid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO group_members (group_id, user_id, role) VALUES ($1,$2,'owner')`, gid, v); err != nil {
			return err
		}
		return a.invite(ctx, tx, v, gid, name, in.MemberIds)
	})
	if err != nil {
		return nil, err
	}
	return a.Group(ctx, gid.String())
}

func (a *App) groupRole(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, v, gid uuid.UUID) (string, error) {
	var role string
	err := q.QueryRow(ctx, `SELECT gm.role FROM group_members gm JOIN groups g ON g.id = gm.group_id WHERE gm.group_id = $1 AND gm.user_id = $2 AND gm.status = 'active' AND g.status = 'active'`, gid, v).Scan(&role)
	if noRows(err) {
		return "", errNotFound
	}
	return role, err
}

func (a *App) UpdateGroup(ctx context.Context, id string, in model.GroupInput) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "group", held("updateGroup", id, in), in.Name, in.Description); err != nil {
		return nil, err
	}
	gid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	name, desc, access, err := groupFields(in)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		role, err := a.groupRole(ctx, tx, v, gid)
		if err != nil {
			return err
		}
		if role == "member" {
			return errForbidden
		}
		if _, err := tx.Exec(ctx, `UPDATE groups SET name = $2, description = $3, access = $4, updated_at = now() WHERE id = $1`, gid, name, desc, access); err != nil {
			return err
		}
		return a.invite(ctx, tx, v, gid, name, in.MemberIds)
	})
	if err != nil {
		return nil, err
	}
	return a.Group(ctx, id)
}

func (a *App) JoinGroup(ctx context.Context, id string) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	gid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE group_members SET status = 'active', joined_at = now() WHERE group_id = $1 AND user_id = $2 AND status = 'invited'
			AND EXISTS (SELECT 1 FROM groups WHERE id = $1 AND status = 'active')`, gid, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		tag, err = tx.Exec(ctx, `INSERT INTO group_members (group_id, user_id) SELECT id, $2 FROM groups WHERE id = $1 AND status = 'active' AND access = 'open'
			AND NOT EXISTS (SELECT 1 FROM blocks b JOIN group_members o ON o.group_id = $1 AND o.role = 'owner'
			                WHERE (b.blocker_id = o.user_id AND b.blocked_id = $2) OR (b.blocker_id = $2 AND b.blocked_id = o.user_id))
			ON CONFLICT DO NOTHING`, gid, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var member bool
			_ = tx.QueryRow(ctx, `SELECT `+groupMember("$2"), v, gid).Scan(&member)
			if !member {
				return errNotFound
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.Group(ctx, id)
}

func (a *App) LeaveGroup(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	gid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM group_members WHERE group_id = $1 AND user_id = $2 FOR UPDATE`, gid, v).Scan(&role); err != nil {
			return errNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_id = $2`, gid, v); err != nil {
			return err
		}
		if role != "owner" {
			return nil
		}
		// Hand ownership to the longest-standing admin or member; close empty groups.
		tag, err := tx.Exec(ctx, `UPDATE group_members SET role = 'owner' WHERE (group_id, user_id) = (
			SELECT group_id, user_id FROM group_members WHERE group_id = $1 AND status = 'active'
			ORDER BY CASE role WHEN 'admin' THEN 0 ELSE 1 END, joined_at LIMIT 1)`, gid)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			_, err = tx.Exec(ctx, `UPDATE groups SET status = 'removed' WHERE id = $1`, gid)
		}
		return err
	})
	return err == nil, err
}

func (a *App) InviteToGroup(ctx context.Context, id string, userIds []string) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	gid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		role, err := a.groupRole(ctx, tx, v, gid)
		if err != nil {
			return err
		}
		var name, access string
		if err := tx.QueryRow(ctx, `SELECT name, access FROM groups WHERE id = $1`, gid).Scan(&name, &access); err != nil {
			return err
		}
		if access == "invite_only" && role == "member" {
			return errForbidden
		}
		return a.invite(ctx, tx, v, gid, name, userIds)
	})
	if err != nil {
		return nil, err
	}
	return a.Group(ctx, id)
}

func (a *App) RemoveGroupMember(ctx context.Context, id, userID string) (*model.Group, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	gid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	uid, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		role, err := a.groupRole(ctx, tx, v, gid)
		if err != nil {
			return err
		}
		if role == "member" {
			return errForbidden
		}
		tag, err := tx.Exec(ctx, `DELETE FROM group_members WHERE group_id = $1 AND user_id = $2 AND role <> 'owner' AND ($3 = 'owner' OR role = 'member')`, gid, uid, role)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.Group(ctx, id)
}
