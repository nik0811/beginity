package app

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{1,38}[a-z0-9])$`)
	stages = map[string]bool{"Idea": true, "Pre-seed": true, "Seed": true, "Series A": true, "Series B+": true, "Bootstrapped": true}
	webRe  = regexp.MustCompile(`^https://[a-z0-9.-]+\.[a-z]{2,}(/[^\s]*)?$`)

	kindToDB = map[model.OpportunityKind]string{model.OpportunityKindCoFounder: "Co-founder", model.OpportunityKindHiring: "Hiring",
		model.OpportunityKindInvestment: "Investment", model.OpportunityKindCollaboration: "Collaboration"}
	kindFromDB = map[string]model.OpportunityKind{}
)

func init() {
	for k, v := range kindToDB {
		kindFromDB[v] = k
	}
}

// startupVisible (alias s): published, or the viewer is on the team.
const startupVisible = `(s.status = 'published' OR EXISTS (SELECT 1 FROM startup_members sm WHERE sm.startup_id = s.id AND sm.user_id = $1)) AND s.status <> 'removed'`

// opportunityVisible (aliases o, s): open on a published startup, or the
// viewer is on the team, or the viewer applied.
const opportunityVisible = `o.status <> 'removed' AND s.status <> 'removed' AND ((o.status = 'open' AND s.status = 'published')
  OR EXISTS (SELECT 1 FROM startup_members sm WHERE sm.startup_id = s.id AND sm.user_id = $1)
  OR EXISTS (SELECT 1 FROM applications ap2 WHERE ap2.opportunity_id = o.id AND ap2.applicant_id = $1))`

func (a *App) startupRole(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, v, sid uuid.UUID) (string, error) {
	var role string
	err := q.QueryRow(ctx, `SELECT sm.role FROM startup_members sm JOIN startups s ON s.id = sm.startup_id WHERE sm.startup_id = $1 AND sm.user_id = $2 AND s.status <> 'removed'`, sid, v).Scan(&role)
	if noRows(err) {
		return "", errNotFound
	}
	return role, err
}

func canManage(role string) bool { return role == "founder" || role == "admin" }

// StartupOpportunities lists every opportunity of a startup, drafts and closed
// ones included, for its founders and admins.
func (a *App) StartupOpportunities(ctx context.Context, startupID string) ([]*model.Opportunity, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(startupID)
	if err != nil {
		return nil, errNotFound
	}
	role, err := a.startupRole(ctx, a.DB, v, sid)
	if err != nil || !canManage(role) {
		return nil, errNotFound
	}
	ops, err := a.queryOpportunities(ctx, v, "o.startup_id = $2", page{limit: 100}, sid)
	if err != nil {
		return nil, err
	}
	return ops.Items, nil
}

func (a *App) loadStartups(ctx context.Context, v uuid.UUID, where, order string, pg page, full bool, args ...any) ([]*model.Startup, error) {
	rows, err := a.DB.Query(ctx, `
		SELECT s.id, s.slug, s.name, s.tagline, s.description, s.stage, s.location, s.team_size, s.industries, s.website,
		       s.logo_media_id, s.cover_media_id, s.status, s.verified, s.follower_count, s.created_at,
		       EXISTS (SELECT 1 FROM startup_follows f WHERE f.startup_id = s.id AND f.user_id = $1),
		       (SELECT role FROM startup_members sm WHERE sm.startup_id = s.id AND sm.user_id = $1)
		FROM startups s WHERE `+startupVisible+` AND `+where+` ORDER BY `+order+` LIMIT `+itoa(pg.limit+1)+` OFFSET `+itoa(pg.off),
		append([]any{v}, args...)...)
	if err != nil {
		return nil, err
	}
	out := []*model.Startup{}
	var ids []uuid.UUID
	for rows.Next() {
		var s model.Startup
		var id uuid.UUID
		var logo, cover *uuid.UUID
		var created time.Time
		if err := rows.Scan(&id, &s.Slug, &s.Name, &s.Tagline, &s.Description, &s.Stage, &s.Location, &s.TeamSize, &s.Industries, &s.Website,
			&logo, &cover, &s.Status, &s.Verified, &s.FollowerCount, &created, &s.Following, &s.MyRole); err != nil {
			rows.Close()
			return nil, err
		}
		s.ID, s.CreatedAt = id.String(), ts(created)
		s.Logo, s.Cover = a.image(logo, "s512"), a.image(cover, "w1600")
		if logo != nil {
			l := logo.String()
			s.LogoMediaID = &l
		}
		if cover != nil {
			c := cover.String()
			s.CoverMediaID = &c
		}
		s.Members, s.Updates, s.OpenOpportunities = []*model.StartupMember{}, []*model.StartupUpdate{}, []*model.Opportunity{}
		out = append(out, &s)
		ids = append(ids, id)
	}
	rows.Close()
	if !full || len(ids) == 0 {
		return out, rows.Err()
	}
	byID := map[uuid.UUID]*model.Startup{}
	for i, s := range out {
		byID[ids[i]] = s
	}
	mrows, err := a.DB.Query(ctx, `SELECT sm.startup_id, `+summaryCols+`, sm.role, sm.title FROM startup_members sm JOIN profiles ap ON ap.user_id = sm.user_id
		JOIN users u ON u.id = sm.user_id WHERE sm.startup_id = ANY($1) AND u.account_status = 'active'
		ORDER BY CASE sm.role WHEN 'founder' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END, sm.added_at`, ids)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var sid, uid uuid.UUID
		var uname, name, headline, role, title string
		var avatar *uuid.UUID
		var verified bool
		if err := mrows.Scan(&sid, &uid, &uname, &name, &headline, &avatar, &verified, &role, &title); err != nil {
			mrows.Close()
			return nil, err
		}
		byID[sid].Members = append(byID[sid].Members, &model.StartupMember{Profile: a.scanSummary(uid, uname, name, headline, avatar, verified), Role: role, Title: title})
	}
	mrows.Close()
	urows, err := a.DB.Query(ctx, `SELECT u.startup_id, u.id, u.title, u.body, u.created_at, `+summaryCols+`
		FROM (SELECT *, row_number() OVER (PARTITION BY startup_id ORDER BY created_at DESC) rn FROM startup_updates WHERE startup_id = ANY($1)) u
		JOIN profiles ap ON ap.user_id = u.author_id WHERE u.rn <= 20 ORDER BY u.created_at DESC`, ids)
	if err != nil {
		return nil, err
	}
	for urows.Next() {
		var sid, id, uid uuid.UUID
		var up model.StartupUpdate
		var created time.Time
		var uname, name, headline string
		var avatar *uuid.UUID
		var verified bool
		if err := urows.Scan(&sid, &id, &up.Title, &up.Body, &created, &uid, &uname, &name, &headline, &avatar, &verified); err != nil {
			urows.Close()
			return nil, err
		}
		up.ID, up.CreatedAt, up.Author = id.String(), ts(created), a.scanSummary(uid, uname, name, headline, avatar, verified)
		byID[sid].Updates = append(byID[sid].Updates, &up)
	}
	urows.Close()
	for i, s := range out {
		ops, err := a.queryOpportunities(ctx, v, "o.startup_id = $2 AND o.status = 'open'", page{limit: 20}, ids[i])
		if err != nil {
			return nil, err
		}
		s.OpenOpportunities = ops.Items
	}
	return out, nil
}

func (a *App) Startup(ctx context.Context, slug string) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	ss, err := a.loadStartups(ctx, v, "s.slug = lower($2)", "s.id", page{limit: 1}, true, strings.TrimSpace(slug))
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	return ss[0], nil
}

func (a *App) startupByID(ctx context.Context, v, id uuid.UUID) (*model.Startup, error) {
	ss, err := a.loadStartups(ctx, v, "s.id = $2", "s.id", page{limit: 1}, true, id)
	if err != nil {
		return nil, err
	}
	if len(ss) == 0 {
		return nil, errNotFound
	}
	return ss[0], nil
}

func (a *App) Startups(ctx context.Context, p *model.PageInput) (*model.StartupPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	ss, err := a.loadStartups(ctx, v, "s.status = 'published'", "s.follower_count DESC, s.created_at DESC, s.id", pg, false)
	if err != nil {
		return nil, err
	}
	out := &model.StartupPage{Items: ss}
	if len(ss) > pg.limit {
		out.Items, out.NextCursor = ss[:pg.limit], offCursor(pg.off+pg.limit)
	}
	return out, nil
}

func (a *App) MyStartups(ctx context.Context) ([]*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	return a.loadStartups(ctx, v, "EXISTS (SELECT 1 FROM startup_members sm WHERE sm.startup_id = s.id AND sm.user_id = $1)", "s.created_at DESC", page{limit: 50}, true)
}

func (a *App) ownedImage(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, v uuid.UUID, id *string, field string, kinds string) (*uuid.UUID, error) {
	if id == nil || *id == "" {
		return nil, nil
	}
	m, err := uuid.Parse(*id)
	if err != nil {
		return nil, invalid(field, "Upload the image first.")
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published' AND kind = ANY($3))`, m, v, strings.Split(kinds, ",")).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, invalid(field, "Upload the image first.")
	}
	return &m, nil
}

func (a *App) SaveStartup(ctx context.Context, in model.StartupInput) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "startup", held("saveStartup", "", in), in.Name, in.Tagline, in.Description); err != nil {
		return nil, err
	}
	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	if !slugRe.MatchString(slug) {
		return nil, invalid("slug", "Use 3–40 lowercase letters, numbers or hyphens.")
	}
	var holds string
	if in.ID != nil {
		if err := a.DB.QueryRow(ctx, `SELECT slug FROM startups WHERE id::text = $1`, *in.ID).Scan(&holds); err != nil && !noRows(err) {
			return nil, err
		}
	}
	if why, err := a.nameUnavailable(ctx, v, slug, holds, "address"); err != nil {
		return nil, err
	} else if why != "" {
		return nil, invalid("slug", why)
	}
	name, err := cleanText("name", in.Name, 2, 60)
	if err != nil {
		return nil, err
	}
	tagline, err := cleanText("tagline", in.Tagline, 5, 120)
	if err != nil {
		return nil, err
	}
	desc, err := optText("description", in.Description, 4000)
	if err != nil {
		return nil, err
	}
	if !stages[in.Stage] {
		return nil, invalid("stage", "Choose a stage.")
	}
	loc, err := optText("location", in.Location, 120)
	if err != nil {
		return nil, err
	}
	team := int32(1)
	if in.TeamSize != nil {
		if *in.TeamSize < 1 || *in.TeamSize > 100000 {
			return nil, invalid("teamSize", "Team size must be at least 1.")
		}
		team = *in.TeamSize
	}
	inds, err := cleanList("industries", in.Industries, 8, 40)
	if err != nil {
		return nil, err
	}
	web := ""
	if in.Website != nil && strings.TrimSpace(*in.Website) != "" {
		web = strings.TrimSpace(*in.Website)
		if !webRe.MatchString(strings.ToLower(web)) || len(web) > 200 {
			return nil, invalid("website", "Use a full https:// address.")
		}
	}
	var id uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		logo, err := a.ownedImage(ctx, tx, v, in.LogoMediaID, "logoMediaId", "avatar,image")
		if err != nil {
			return err
		}
		cover, err := a.ownedImage(ctx, tx, v, in.CoverMediaID, "coverMediaId", "banner,image")
		if err != nil {
			return err
		}
		if in.ID == nil {
			if err := a.rate(ctx, "startup:"+v.String(), 5, 24*time.Hour); err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `INSERT INTO startups (slug, name, tagline, description, stage, location, team_size, industries, website, logo_media_id, cover_media_id, created_by)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`, slug, name, tagline, desc, in.Stage, loc, team, inds, web, logo, cover, v).Scan(&id)
			if isUnique(err, "startups_slug_uq") {
				return invalid("slug", "That address is taken.")
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO startup_members (startup_id, user_id, role, title) VALUES ($1,$2,'founder','Founder')`, id, v); err != nil {
				return err
			}
			var cid uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO conversations (kind, title, startup_id) VALUES ('team', $1, $2) RETURNING id`, name+" team", id).Scan(&cid); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO conversation_members (conversation_id, user_id) VALUES ($1,$2)`, cid, v)
			return err
		}
		if id, err = parseID(*in.ID); err != nil {
			return err
		}
		role, err := a.startupRole(ctx, tx, v, id)
		if err != nil {
			return err
		}
		if !canManage(role) {
			return errForbidden
		}
		// Keep existing images when another admin edits without re-uploading.
		_, err = tx.Exec(ctx, `UPDATE startups SET slug = $2, name = $3, tagline = $4, description = $5, stage = $6, location = $7, team_size = $8,
			industries = $9, website = $10, logo_media_id = CASE WHEN $11::text IS NULL THEN logo_media_id ELSE $12 END,
			cover_media_id = CASE WHEN $13::text IS NULL THEN cover_media_id ELSE $14 END, updated_at = now() WHERE id = $1`,
			id, slug, name, tagline, desc, in.Stage, loc, team, inds, web, in.LogoMediaID, logo, in.CoverMediaID, cover)
		if isUnique(err, "startups_slug_uq") {
			return invalid("slug", "That address is taken.")
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE conversations SET title = $2 WHERE startup_id = $1`, id, name+" team")
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.startupByID(ctx, v, id)
}

func (a *App) SetStartupStatus(ctx context.Context, id string, status model.PublishStatus) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	role, err := a.startupRole(ctx, a.DB, v, sid)
	if err != nil {
		return nil, err
	}
	if !canManage(role) {
		return nil, errForbidden
	}
	st := "draft"
	if status == model.PublishStatusPublished {
		st = "published"
	}
	if _, err := a.DB.Exec(ctx, `UPDATE startups SET status = $2, updated_at = now() WHERE id = $1 AND status <> 'removed'`, sid, st); err != nil {
		return nil, err
	}
	return a.startupByID(ctx, v, sid)
}

func (a *App) AddStartupMember(ctx context.Context, startupID, userID string, role model.StartupRole, title *string) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(startupID)
	if err != nil {
		return nil, err
	}
	uid, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	t, err := optText("title", title, 60)
	if err != nil {
		return nil, err
	}
	r := strings.ToLower(string(role))
	err = a.tx(ctx, func(tx pgx.Tx) error {
		my, err := a.startupRole(ctx, tx, v, sid)
		if err != nil {
			return err
		}
		if !canManage(my) || (r == "founder" && my != "founder") {
			return errForbidden
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT `+activeUser("$2")+` AND NOT EXISTS (SELECT 1 FROM blocks WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))`, v, uid).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errNotFound
		}
		if _, err := tx.Exec(ctx, `INSERT INTO startup_members (startup_id, user_id, role, title) VALUES ($1,$2,$3,$4)
			ON CONFLICT (startup_id, user_id) DO UPDATE SET role = EXCLUDED.role, title = EXCLUDED.title`, sid, uid, r, t); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO conversation_members (conversation_id, user_id) SELECT id, $2 FROM conversations WHERE startup_id = $1 ON CONFLICT DO NOTHING`, sid, uid); err != nil {
			return err
		}
		var slug, name string
		_ = tx.QueryRow(ctx, `SELECT slug, name FROM startups WHERE id = $1`, sid).Scan(&slug, &name)
		return notify(ctx, tx, uid, v, "connection", displayName(ctx, tx, v)+" added you to "+name, "/startups/"+slug, "")
	})
	if err != nil {
		return nil, err
	}
	return a.startupByID(ctx, v, sid)
}

func (a *App) RemoveStartupMember(ctx context.Context, startupID, userID string) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(startupID)
	if err != nil {
		return nil, err
	}
	uid, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		my, err := a.startupRole(ctx, tx, v, sid)
		if err != nil {
			return err
		}
		if uid != v && !canManage(my) {
			return errForbidden
		}
		var theirs string
		if err := tx.QueryRow(ctx, `SELECT role FROM startup_members WHERE startup_id = $1 AND user_id = $2 FOR UPDATE`, sid, uid).Scan(&theirs); err != nil {
			return errNotFound
		}
		if theirs == "founder" {
			if my != "founder" {
				return errForbidden
			}
			var founders int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM startup_members WHERE startup_id = $1 AND role = 'founder'`, sid).Scan(&founders); err != nil {
				return err
			}
			if founders <= 1 {
				return conflict("A startup needs at least one founder.")
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM startup_members WHERE startup_id = $1 AND user_id = $2`, sid, uid); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM conversation_members WHERE user_id = $2 AND conversation_id IN (SELECT id FROM conversations WHERE startup_id = $1)`, sid, uid)
		return err
	})
	if err != nil {
		return nil, err
	}
	if uid == v {
		return &model.Startup{ID: sid.String(), Members: []*model.StartupMember{}, Updates: []*model.StartupUpdate{}, OpenOpportunities: []*model.Opportunity{}, Industries: []string{}}, nil
	}
	return a.startupByID(ctx, v, sid)
}

func (a *App) PostStartupUpdate(ctx context.Context, startupID, title, body string) (*model.StartupUpdate, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "startup_update", submission{Op: "postStartupUpdate", ID: startupID, Title: title, Body: body}, title, body); err != nil {
		return nil, err
	}
	sid, err := parseID(startupID)
	if err != nil {
		return nil, err
	}
	t, err := cleanText("title", title, 3, 120)
	if err != nil {
		return nil, err
	}
	b, err := cleanText("body", body, 1, 4000)
	if err != nil {
		return nil, err
	}
	role, err := a.startupRole(ctx, a.DB, v, sid)
	if err != nil {
		return nil, err
	}
	if !canManage(role) {
		return nil, errForbidden
	}
	var id uuid.UUID
	var created time.Time
	if err := a.DB.QueryRow(ctx, `INSERT INTO startup_updates (startup_id, author_id, title, body) VALUES ($1,$2,$3,$4) RETURNING id, created_at`, sid, v, t, b).Scan(&id, &created); err != nil {
		return nil, err
	}
	me, err := a.profileByID(ctx, v, v)
	if err != nil {
		return nil, err
	}
	return &model.StartupUpdate{ID: id.String(), Title: t, Body: b, CreatedAt: ts(created),
		Author: &model.ProfileSummary{ID: me.ID, Username: me.Username, Name: me.Name, Headline: me.Headline, Avatar: me.Avatar, Verified: me.Verified}}, nil
}

func (a *App) SetFollowStartup(ctx context.Context, startupID string, following bool) (*model.Startup, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	sid, err := parseID(startupID)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM startups WHERE id = $1 AND status = 'published')`, sid).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errNotFound
		}
		if following {
			tag, err := tx.Exec(ctx, `INSERT INTO startup_follows (startup_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, sid, v)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE startups SET follower_count = follower_count + 1 WHERE id = $1`, sid)
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM startup_follows WHERE startup_id = $1 AND user_id = $2`, sid, v)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE startups SET follower_count = follower_count - 1 WHERE id = $1 AND follower_count > 0`, sid)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.startupByID(ctx, v, sid)
}

// ---------- opportunities ----------

func (a *App) queryOpportunities(ctx context.Context, v uuid.UUID, extra string, pg page, args ...any) (*model.OpportunityPage, error) {
	cond, kargs := pg.keyset("COALESCE(o.opened_at, o.created_at)", "o.id", len(args)+2)
	rows, err := a.DB.Query(ctx, `
		SELECT o.id, s.id, s.slug, s.name, s.tagline, s.logo_media_id, s.verified, s.stage,
		       o.title, o.kind, o.location, o.compensation, o.summary, o.requirements, o.status, o.application_count, o.opened_at, o.created_at,
		       EXISTS (SELECT 1 FROM startup_members sm WHERE sm.startup_id = s.id AND sm.user_id = $1 AND sm.role IN ('founder','admin')),
		       EXISTS (SELECT 1 FROM saved_items si WHERE si.user_id = $1 AND si.target_type = 'opportunity' AND si.target_id = o.id),
		       COALESCE(o.opened_at, o.created_at)
		FROM opportunities o JOIN startups s ON s.id = o.startup_id
		WHERE `+opportunityVisible+` AND `+extra+` AND `+cond+`
		ORDER BY COALESCE(o.opened_at, o.created_at) DESC, o.id DESC LIMIT `+itoa(pg.limit+1), append(append([]any{v}, args...), kargs...)...)
	if err != nil {
		return nil, err
	}
	out := &model.OpportunityPage{Items: []*model.Opportunity{}}
	var times []time.Time
	var ids []uuid.UUID
	for rows.Next() {
		var o model.Opportunity
		var id, sid uuid.UUID
		var ss model.StartupSummary
		var logo *uuid.UUID
		var kind string
		var opened *time.Time
		var created, sortT time.Time
		if err := rows.Scan(&id, &sid, &ss.Slug, &ss.Name, &ss.Tagline, &logo, &ss.Verified, &o.Stage, &o.Title, &kind, &o.Location, &o.Compensation,
			&o.Summary, &o.Requirements, &o.Status, &o.ApplicationCount, &opened, &created, &o.CanManage, &o.Saved, &sortT); err != nil {
			rows.Close()
			return nil, err
		}
		ss.ID, ss.Logo = sid.String(), a.image(logo, "s128")
		o.ID, o.Startup, o.Kind, o.OpenedAt, o.CreatedAt = id.String(), &ss, kindFromDB[kind], tsp(opened), ts(created)
		out.Items = append(out.Items, &o)
		times = append(times, sortT)
		ids = append(ids, id)
	}
	rows.Close()
	if len(out.Items) > pg.limit {
		out.Items, out.NextCursor = out.Items[:pg.limit], cursor(times[pg.limit-1], ids[pg.limit-1])
		ids = ids[:pg.limit]
	}
	if len(ids) > 0 {
		apps, err := a.queryApplications(ctx, v, "a.opportunity_id = ANY($2) AND a.applicant_id = $1", page{limit: 50}, ids)
		if err != nil {
			return nil, err
		}
		for _, ap := range apps.Items {
			for _, o := range out.Items {
				if o.ID == ap.OpportunityID {
					o.MyApplication = ap
				}
			}
		}
	}
	return out, nil
}

func (a *App) Opportunities(ctx context.Context, kind *model.OpportunityKind, p *model.PageInput) (*model.OpportunityPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	if kind != nil {
		return a.queryOpportunities(ctx, v, "o.status = 'open' AND s.status = 'published' AND o.kind = $2", pg, kindToDB[*kind])
	}
	return a.queryOpportunities(ctx, v, "o.status = 'open' AND s.status = 'published'", pg)
}

func (a *App) Opportunity(ctx context.Context, id string) (*model.Opportunity, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	oid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	pg, err := a.queryOpportunities(ctx, v, "o.id = $2", page{limit: 1}, oid)
	if err != nil || len(pg.Items) == 0 {
		return nil, err
	}
	return pg.Items[0], nil
}

func (a *App) SaveOpportunity(ctx context.Context, in model.OpportunityInput) (*model.Opportunity, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "opportunity", held("saveOpportunity", "", in), in.Title, in.Summary, in.Requirements, in.Compensation); err != nil {
		return nil, err
	}
	sid, err := parseID(in.StartupID)
	if err != nil {
		return nil, err
	}
	title, err := cleanText("title", in.Title, 5, 120)
	if err != nil {
		return nil, err
	}
	summary, err := cleanText("summary", in.Summary, 20, 4000)
	if err != nil {
		return nil, err
	}
	loc, err := optText("location", in.Location, 120)
	if err != nil {
		return nil, err
	}
	comp, err := optText("compensation", in.Compensation, 120)
	if err != nil {
		return nil, err
	}
	reqs, err := cleanList("requirements", in.Requirements, 20, 200)
	if err != nil {
		return nil, err
	}
	kind, ok := kindToDB[in.Kind]
	if !ok {
		return nil, invalid("kind", "Choose a type.")
	}
	var id uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		role, err := a.startupRole(ctx, tx, v, sid)
		if err != nil {
			return err
		}
		if !canManage(role) {
			return errForbidden
		}
		if in.ID == nil {
			if err := a.rate(ctx, "opp:"+v.String(), 20, 24*time.Hour); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO opportunities (startup_id, created_by, title, kind, location, compensation, summary, requirements)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, sid, v, title, kind, loc, comp, summary, reqs).Scan(&id)
		}
		if id, err = parseID(*in.ID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE opportunities SET title = $3, kind = $4, location = $5, compensation = $6, summary = $7, requirements = $8, updated_at = now()
			WHERE id = $1 AND startup_id = $2 AND status <> 'removed'`, id, sid, title, kind, loc, comp, summary, reqs)
		if err == nil && tag.RowsAffected() == 0 {
			return errNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.Opportunity(ctx, id.String())
}

func (a *App) SetOpportunityStatus(ctx context.Context, id string, status model.OpportunityStatus) (*model.Opportunity, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	oid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	st := strings.ToLower(string(status))
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var sid uuid.UUID
		var startupStatus string
		if err := tx.QueryRow(ctx, `SELECT o.startup_id, s.status FROM opportunities o JOIN startups s ON s.id = o.startup_id WHERE o.id = $1 AND o.status <> 'removed' FOR UPDATE OF o`, oid).Scan(&sid, &startupStatus); err != nil {
			return errNotFound
		}
		role, err := a.startupRole(ctx, tx, v, sid)
		if err != nil {
			return err
		}
		if !canManage(role) {
			return errForbidden
		}
		if st == "open" && startupStatus != "published" {
			return conflict("Publish the startup page before opening opportunities.")
		}
		_, err = tx.Exec(ctx, `UPDATE opportunities SET status = $2, opened_at = CASE WHEN $2 = 'open' THEN COALESCE(opened_at, now()) ELSE opened_at END, updated_at = now() WHERE id = $1`, oid, st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.Opportunity(ctx, id)
}

// ---------- applications ----------

var appStatusToDB = map[model.ApplicationStatus]string{model.ApplicationStatusSubmitted: "submitted", model.ApplicationStatusInReview: "in_review",
	model.ApplicationStatusInterview: "interview", model.ApplicationStatusDeclined: "declined", model.ApplicationStatusAccepted: "accepted", model.ApplicationStatusWithdrawn: "withdrawn"}

func (a *App) queryApplications(ctx context.Context, v uuid.UUID, extra string, pg page, args ...any) (*model.ApplicationPage, error) {
	cond, kargs := pg.keyset("a.created_at", "a.id", len(args)+2)
	rows, err := a.DB.Query(ctx, `
		SELECT a.id, o.id, o.title, s.id, s.slug, s.name, s.tagline, s.logo_media_id, s.verified,
		       ap.user_id, ap.username, ap.display_name, ap.headline, ap.avatar_media_id, ap.verified, a.pitch, a.status, a.created_at, a.updated_at
		FROM applications a JOIN opportunities o ON o.id = a.opportunity_id JOIN startups s ON s.id = o.startup_id JOIN profiles ap ON ap.user_id = a.applicant_id
		WHERE $1::uuid IS NOT NULL AND `+extra+` AND `+cond+` ORDER BY a.created_at DESC, a.id DESC LIMIT `+itoa(pg.limit+1), append(append([]any{v}, args...), kargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &model.ApplicationPage{Items: []*model.Application{}}
	var lastT time.Time
	var lastID uuid.UUID
	for rows.Next() {
		var x model.Application
		var id, oid, sid, uid uuid.UUID
		var ss model.StartupSummary
		var logo, avatar *uuid.UUID
		var uname, name, headline, status string
		var verified bool
		var created, updated time.Time
		if err := rows.Scan(&id, &oid, &x.OpportunityTitle, &sid, &ss.Slug, &ss.Name, &ss.Tagline, &logo, &ss.Verified,
			&uid, &uname, &name, &headline, &avatar, &verified, &x.Pitch, &status, &created, &updated); err != nil {
			return nil, err
		}
		if len(out.Items) == pg.limit {
			out.NextCursor = cursor(lastT, lastID)
			break
		}
		ss.ID, ss.Logo = sid.String(), a.image(logo, "s128")
		x.ID, x.OpportunityID, x.Startup, x.CreatedAt, x.UpdatedAt = id.String(), oid.String(), &ss, ts(created), ts(updated)
		x.Applicant = a.scanSummary(uid, uname, name, headline, avatar, verified)
		x.Status = model.ApplicationStatus(strings.ToUpper(status))
		out.Items = append(out.Items, &x)
		lastT, lastID = created, id
	}
	return out, rows.Err()
}

func (a *App) MyApplications(ctx context.Context, p *model.PageInput) (*model.ApplicationPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	return a.queryApplications(ctx, v, "a.applicant_id = $1", pg)
}

func (a *App) OpportunityApplications(ctx context.Context, opportunityID string, p *model.PageInput) (*model.ApplicationPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	oid, err := parseID(opportunityID)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	var sid uuid.UUID
	if err := a.DB.QueryRow(ctx, `SELECT startup_id FROM opportunities WHERE id = $1 AND status <> 'removed'`, oid).Scan(&sid); err != nil {
		return nil, errNotFound
	}
	role, err := a.startupRole(ctx, a.DB, v, sid)
	if err != nil || !canManage(role) {
		return nil, errNotFound
	}
	return a.queryApplications(ctx, v, "a.opportunity_id = $2 AND a.status <> 'withdrawn'", pg, oid)
}

func (a *App) application(ctx context.Context, v, id uuid.UUID) (*model.Application, error) {
	pg, err := a.queryApplications(ctx, v, "a.id = $2", page{limit: 1}, id)
	if err != nil || len(pg.Items) == 0 {
		return nil, errNotFound
	}
	return pg.Items[0], nil
}

func (a *App) ApplyToOpportunity(ctx context.Context, opportunityID, pitch string) (*model.Application, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	oid, err := parseID(opportunityID)
	if err != nil {
		return nil, err
	}
	text, err := cleanText("pitch", pitch, 20, 2000)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "apply:"+v.String(), 30, 24*time.Hour); err != nil {
		return nil, err
	}
	var id uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		var sid uuid.UUID
		var title string
		if err := tx.QueryRow(ctx, `SELECT o.startup_id, o.title FROM opportunities o JOIN startups s ON s.id = o.startup_id
			WHERE o.id = $1 AND o.status = 'open' AND s.status = 'published' FOR UPDATE OF o`, oid).Scan(&sid, &title); err != nil {
			return errNotFound
		}
		if _, err := a.startupRole(ctx, tx, v, sid); err == nil {
			return &Error{Kind: "forbidden", Message: "You're on this startup's team."}
		}
		var founders []uuid.UUID
		rows, err := tx.Query(ctx, `SELECT user_id FROM startup_members WHERE startup_id = $1 AND role IN ('founder','admin')`, sid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var u uuid.UUID
			if err := rows.Scan(&u); err != nil {
				rows.Close()
				return err
			}
			founders = append(founders, u)
		}
		rows.Close()
		for _, f := range founders {
			if b, err := a.blockedEither(ctx, tx, v, f); err != nil || b {
				if b {
					return errNotFound
				}
				return err
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO applications (opportunity_id, applicant_id, pitch) VALUES ($1,$2,$3)
			ON CONFLICT (opportunity_id, applicant_id) DO UPDATE SET pitch = EXCLUDED.pitch, status = 'submitted', updated_at = now()
			WHERE applications.status = 'withdrawn' RETURNING id`, oid, v, text).Scan(&id)
		if noRows(err) {
			return conflict("You've already applied to this opportunity.")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE opportunities SET application_count = (SELECT count(*) FROM applications WHERE opportunity_id = $1 AND status <> 'withdrawn') WHERE id = $1`, oid); err != nil {
			return err
		}
		name := displayName(ctx, tx, v)
		for _, f := range founders {
			if err := notify(ctx, tx, f, v, "opportunity", name+" applied to "+title, "/opportunities/"+oid.String(), "apply:"+id.String()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.application(ctx, v, id)
}

func (a *App) WithdrawApplication(ctx context.Context, id string) (*model.Application, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	aid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var oid uuid.UUID
		err := tx.QueryRow(ctx, `UPDATE applications SET status = 'withdrawn', updated_at = now() WHERE id = $1 AND applicant_id = $2
			AND status NOT IN ('withdrawn','accepted','declined') RETURNING opportunity_id`, aid, v).Scan(&oid)
		if noRows(err) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE opportunities SET application_count = (SELECT count(*) FROM applications WHERE opportunity_id = $1 AND status <> 'withdrawn') WHERE id = $1`, oid)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.application(ctx, v, aid)
}

func (a *App) SetApplicationStatus(ctx context.Context, id string, status model.ApplicationStatus) (*model.Application, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	aid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	if status == model.ApplicationStatusSubmitted || status == model.ApplicationStatusWithdrawn {
		return nil, invalid("status", "Choose in review, interview, accepted or declined.")
	}
	st := appStatusToDB[status]
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var sid, applicant, oid uuid.UUID
		var title, cur string
		if err := tx.QueryRow(ctx, `SELECT o.startup_id, a.applicant_id, o.title, a.status, o.id FROM applications a JOIN opportunities o ON o.id = a.opportunity_id
			WHERE a.id = $1 FOR UPDATE OF a`, aid).Scan(&sid, &applicant, &title, &cur, &oid); err != nil {
			return errNotFound
		}
		role, err := a.startupRole(ctx, tx, v, sid)
		if err != nil || !canManage(role) {
			return errNotFound
		}
		if cur == "withdrawn" {
			return conflict("The applicant withdrew this application.")
		}
		if _, err := tx.Exec(ctx, `UPDATE applications SET status = $2, updated_at = now() WHERE id = $1`, aid, st); err != nil {
			return err
		}
		label := map[string]string{"in_review": "is being reviewed", "interview": "moved to interview", "declined": "was not selected", "accepted": "was accepted"}[st]
		return notify(ctx, tx, applicant, v, "opportunity", "Your application to "+title+" "+label, "/opportunities/"+oid.String(), "appst:"+aid.String()+":"+st)
	})
	if err != nil {
		return nil, err
	}
	return a.application(ctx, v, aid)
}
