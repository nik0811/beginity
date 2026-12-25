package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/beginity/backend/internal/grant"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const mediaSelect = `
SELECT m.id, m.kind, ` + summaryCols + `, m.title, m.description, m.category, m.show_name, m.episode_number, m.visibility,
       m.duration_ms, m.view_count, m.created_at,
       EXISTS (SELECT 1 FROM saved_items s WHERE s.user_id = $1 AND s.target_type = 'media' AND s.target_id = m.id)
FROM media_items m JOIN profiles ap ON ap.user_id = m.owner_id`

func (a *App) scanMedia(ctx context.Context, viewer uuid.UUID, rows pgx.Rows) ([]*model.MediaItem, []time.Time, []uuid.UUID, error) {
	defer rows.Close()
	items := []*model.MediaItem{}
	var times []time.Time
	var ids, owned []uuid.UUID
	for rows.Next() {
		var m model.MediaItem
		var id, owner uuid.UUID
		var kind, vis, uname, name, headline string
		var avatar *uuid.UUID
		var verified bool
		var created time.Time
		var dur *int64
		var views int64
		if err := rows.Scan(&id, &kind, &owner, &uname, &name, &headline, &avatar, &verified, &m.Title, &m.Description, &m.Category,
			&m.ShowName, &m.EpisodeNumber, &vis, &dur, &views, &created, &m.Saved); err != nil {
			return nil, nil, nil, err
		}
		m.ID, m.Kind, m.Visibility = id.String(), model.MediaKind(strings.ToUpper(kind)), model.MediaVisibility(strings.ToUpper(vis))
		m.Owner = a.scanSummary(owner, uname, name, headline, avatar, verified)
		if dur != nil {
			d := int(*dur)
			m.DurationMs = &d
		}
		m.ViewCount, m.CreatedAt = int(views), ts(created)
		m.CanEdit = owner == viewer
		m.MediaBaseURL = a.MediaBaseURL
		m.PlayGrant = a.playGrant(viewer, id)
		m.AudienceGroupIds, m.AudienceUserIds = []string{}, []string{}
		switch kind {
		case "short", "video":
			m.Poster = a.image(&id, "poster")
		case "image":
			m.Image = a.image(&id, "w800")
		case "avatar":
			m.Image = a.image(&id, "s512")
		case "banner":
			m.Image = a.image(&id, "w1600")
		}
		if owner == viewer {
			owned = append(owned, id)
		}
		items = append(items, &m)
		times = append(times, created)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	// Audience lists are visible to the owner only.
	if len(owned) > 0 {
		byID := map[string]*model.MediaItem{}
		for _, m := range items {
			byID[m.ID] = m
		}
		rows, err := a.DB.Query(ctx, `SELECT media_id, 'g', group_id FROM media_audience_groups WHERE media_id = ANY($1)
			UNION ALL SELECT media_id, 'p', user_id FROM media_audience_people WHERE media_id = ANY($1)`, owned)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var mid, tid uuid.UUID
			var t string
			if err := rows.Scan(&mid, &t, &tid); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			if t == "g" {
				byID[mid.String()].AudienceGroupIds = append(byID[mid.String()].AudienceGroupIds, tid.String())
			} else {
				byID[mid.String()].AudienceUserIds = append(byID[mid.String()].AudienceUserIds, tid.String())
			}
		}
		rows.Close()
	}
	return items, times, ids, nil
}

// mediaByIDs loads media; checkVisibility=false is only for attachments whose
// container (post, story, startup) was already authorized.
func (a *App) mediaByIDs(ctx context.Context, viewer uuid.UUID, ids []uuid.UUID, checkVisibility bool) (map[uuid.UUID]*model.MediaItem, error) {
	cond := "m.status = 'published'"
	if checkVisibility {
		cond = mediaVisible
	}
	rows, err := a.DB.Query(ctx, mediaSelect+" WHERE m.id = ANY($2) AND "+cond, viewer, ids)
	if err != nil {
		return nil, err
	}
	items, _, mids, err := a.scanMedia(ctx, viewer, rows)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]*model.MediaItem{}
	for i, m := range items {
		out[mids[i]] = m
	}
	return out, nil
}

func (a *App) queryMedia(ctx context.Context, viewer uuid.UUID, extra string, pg page, args ...any) (*model.MediaPage, error) {
	cond, kargs := pg.keyset("m.created_at", "m.id", len(args)+2)
	rows, err := a.DB.Query(ctx, mediaSelect+" WHERE "+mediaVisible+" AND "+extra+" AND "+cond+
		" ORDER BY m.created_at DESC, m.id DESC LIMIT "+itoa(pg.limit+1), append(append([]any{viewer}, args...), kargs...)...)
	if err != nil {
		return nil, err
	}
	items, times, ids, err := a.scanMedia(ctx, viewer, rows)
	if err != nil {
		return nil, err
	}
	out := &model.MediaPage{Items: items}
	if len(items) > pg.limit {
		out.Items = items[:pg.limit]
		out.NextCursor = cursor(times[pg.limit-1], ids[pg.limit-1])
	}
	return out, nil
}

func playableKind(k model.MediaKind) (string, error) {
	switch k {
	case model.MediaKindShort, model.MediaKindVideo, model.MediaKindPodcast:
		return strings.ToLower(string(k)), nil
	}
	return "", invalid("kind", "Only shorts, videos and podcasts are listed.")
}

func (a *App) MediaFeed(ctx context.Context, kind model.MediaKind, category *string, p *model.PageInput) (*model.MediaPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	k, err := playableKind(kind)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	extra := "m.kind = $2"
	args := []any{k}
	if category != nil && strings.TrimSpace(*category) != "" {
		cat, err := cleanText("category", *category, 1, 40)
		if err != nil {
			return nil, err
		}
		extra += " AND m.category = $3"
		args = append(args, cat)
	}
	return a.queryMedia(ctx, v, extra, pg, args...)
}

func (a *App) UserMedia(ctx context.Context, username string, kind model.MediaKind, p *model.PageInput) (*model.MediaPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	k, err := playableKind(kind)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	return a.queryMedia(ctx, v, "m.kind = $2 AND lower(ap.username) = lower($3)", pg, k, strings.TrimPrefix(username, "@"))
}

func (a *App) MediaItem(ctx context.Context, id string) (*model.MediaItem, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	mid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	m, err := a.mediaByIDs(ctx, v, []uuid.UUID{mid}, true)
	if err != nil {
		return nil, err
	}
	return m[mid], nil
}

type audienceIn struct {
	vis    string
	groups []string
	people []string
}

func (a *App) setAudience(ctx context.Context, tx pgx.Tx, viewer, media uuid.UUID, in audienceIn) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_audience_groups WHERE media_id = $1`, media); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_audience_people WHERE media_id = $1`, media); err != nil {
		return err
	}
	switch in.vis {
	case "groups":
		if len(in.groups) == 0 || len(in.groups) > 20 {
			return invalid("audience", "Choose between 1 and 20 groups.")
		}
		for _, g := range in.groups {
			gid, err := uuid.Parse(g)
			if err != nil {
				return invalid("audience", "Choose groups you belong to.")
			}
			tag, err := tx.Exec(ctx, `INSERT INTO media_audience_groups (media_id, group_id)
				SELECT $1, $2 WHERE EXISTS (SELECT 1 FROM group_members WHERE group_id = $2 AND user_id = $3 AND status = 'active') ON CONFLICT DO NOTHING`, media, gid, viewer)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return invalid("audience", "Choose groups you belong to.")
			}
		}
	case "people":
		if len(in.people) == 0 || len(in.people) > 100 {
			return invalid("audience", "Choose between 1 and 100 people.")
		}
		for _, p := range in.people {
			pid, err := uuid.Parse(p)
			if err != nil || pid == viewer {
				return invalid("audience", "Choose people on Beginity.")
			}
			tag, err := tx.Exec(ctx, `INSERT INTO media_audience_people (media_id, user_id)
				SELECT $1, $2 WHERE EXISTS (SELECT 1 FROM users WHERE id = $2 AND account_status = 'active') ON CONFLICT DO NOTHING`, media, pid)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return invalid("audience", "Choose people on Beginity.")
			}
		}
	default:
		if len(in.groups)+len(in.people) > 0 {
			return invalid("audience", "Audience lists apply only to Groups or People visibility.")
		}
	}
	return nil
}

func (a *App) PublishMedia(ctx context.Context, in model.PublishMediaInput) (*model.MediaItem, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "media", held("publishMedia", "", in), in.Title, in.Description, in.ShowName); err != nil {
		return nil, err
	}
	c, err := a.verifyReceipt(ctx, v, in.Receipt, "short", "video", "podcast", "image", "avatar", "banner")
	if err != nil {
		return nil, err
	}
	// What the models made of the picture, video or recording itself; see moderation_ai.go.
	if err := a.screenVisual(ctx, v, c, "media", held("publishMedia", "", in)); err != nil {
		return nil, err
	}
	playable := c.Kind == "short" || c.Kind == "video" || c.Kind == "podcast"
	title, err := optText("title", in.Title, 120)
	if err != nil {
		return nil, err
	}
	if playable && len([]rune(title)) < 3 {
		return nil, invalid("title", "Add a title of at least 3 characters.")
	}
	desc, err := optText("description", in.Description, 2000)
	if err != nil {
		return nil, err
	}
	cat, err := optText("category", in.Category, 40)
	if err != nil {
		return nil, err
	}
	show, err := optText("showName", in.ShowName, 80)
	if err != nil {
		return nil, err
	}
	if in.EpisodeNumber != nil && (*in.EpisodeNumber < 1 || *in.EpisodeNumber > 100000) {
		return nil, invalid("episodeNumber", "Episode number is out of range.")
	}
	vis := strings.ToLower(string(in.Visibility))
	if !playable && vis != "public" {
		return nil, invalid("visibility", "Images inherit the visibility of the post or page they appear on.")
	}
	if err := a.rate(ctx, "publish:"+v.String(), 60, time.Hour); err != nil {
		return nil, err
	}
	var id uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		if id, err = registerMedia(ctx, tx, v, c, vis, title); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE media_items SET title = $2, description = $3, category = $4, show_name = $5, episode_number = $6, visibility = $7
			WHERE id = $1 AND status = 'published'`, id, title, desc, cat, show, in.EpisodeNumber, vis); err != nil {
			if isCheck(err) {
				return invalid("title", "Add a title of at least 3 characters.")
			}
			return err
		}
		return a.setAudience(ctx, tx, v, id, audienceIn{vis, in.AudienceGroupIds, in.AudienceUserIds})
	})
	if err != nil {
		return nil, err
	}
	m, err := a.mediaByIDs(ctx, v, []uuid.UUID{id}, false)
	if err != nil {
		return nil, err
	}
	return m[id], nil
}

func (a *App) UpdateMedia(ctx context.Context, id string, in model.UpdateMediaInput) (*model.MediaItem, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "media", held("updateMedia", id, in), in.Title, in.Description); err != nil {
		return nil, err
	}
	mid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var kind, title, desc, cat, vis string
		if err := tx.QueryRow(ctx, `SELECT kind, title, description, category, visibility FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published' FOR UPDATE`, mid, v).
			Scan(&kind, &title, &desc, &cat, &vis); err != nil {
			return errNotFound
		}
		if in.Title != nil {
			if title, err = cleanText("title", *in.Title, 3, 120); err != nil {
				return err
			}
		}
		if in.Description != nil {
			if desc, err = cleanText("description", *in.Description, 0, 2000); err != nil {
				return err
			}
		}
		if in.Category != nil {
			if cat, err = cleanText("category", *in.Category, 0, 40); err != nil {
				return err
			}
		}
		if in.Visibility != nil {
			if kind != "short" && kind != "video" && kind != "podcast" {
				return invalid("visibility", "Images inherit the visibility of where they appear.")
			}
			vis = strings.ToLower(string(*in.Visibility))
		}
		if _, err := tx.Exec(ctx, `UPDATE media_items SET title = $2, description = $3, category = $4, visibility = $5, updated_at = now() WHERE id = $1`, mid, title, desc, cat, vis); err != nil {
			return err
		}
		if in.Visibility != nil || in.AudienceGroupIds != nil || in.AudienceUserIds != nil {
			return a.setAudience(ctx, tx, v, mid, audienceIn{vis, in.AudienceGroupIds, in.AudienceUserIds})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.MediaItem(ctx, id)
}

func (a *App) DeleteMedia(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	mid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published')`, mid, v).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errNotFound
		}
		return a.queueMediaDeletion(ctx, tx, mid, v)
	})
	return err == nil, err
}

func (a *App) RecordMediaView(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	mid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items m JOIN profiles ap ON ap.user_id = m.owner_id WHERE m.id = $2 AND `+mediaVisible+`)`, v, mid).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errNotFound
		}
		tag, err := tx.Exec(ctx, `INSERT INTO media_views (media_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, mid, v)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE media_items SET view_count = view_count + 1 WHERE id = $1`, mid)
		return err
	})
	return err == nil, err
}

// ProcessMediaOutbox deletes removed assets in the media service (owner-scoped
// manage grants). Safe to run on every API replica: rows are claimed with SKIP LOCKED.
func (a *App) ProcessMediaOutbox(ctx context.Context, client *http.Client, internalURL string) (int, error) {
	done := 0
	for {
		var id int64
		var asset, owner uuid.UUID
		var attempts int
		err := a.tx(ctx, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `SELECT id, asset_id, owner_id, attempts FROM media_outbox WHERE done_at IS NULL AND run_after <= now()
				ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &asset, &owner, &attempts)
			if err != nil {
				return err
			}
			g, _, err := a.Grants.Issue(grant.Claims{Subject: owner.String(), Scope: grant.ScopeManage, AssetID: asset.String()}, 5*time.Minute)
			if err != nil {
				return err
			}
			req, _ := http.NewRequestWithContext(ctx, "DELETE", fmt.Sprintf("%s/v1/assets/%s", internalURL, asset), nil)
			req.Header.Set("Authorization", "Bearer "+g)
			res, herr := client.Do(req)
			if herr == nil {
				res.Body.Close()
			}
			if herr == nil && (res.StatusCode == 204 || res.StatusCode == 404) {
				_, err = tx.Exec(ctx, `UPDATE media_outbox SET done_at = now() WHERE id = $1`, id)
				done++
				return err
			}
			msg := "status"
			if herr != nil {
				msg = herr.Error()
			} else {
				msg = fmt.Sprintf("status %d", res.StatusCode)
			}
			delay := time.Duration(1<<min(attempts, 10)) * 30 * time.Second
			_, err = tx.Exec(ctx, `UPDATE media_outbox SET attempts = attempts + 1, last_error = $2, run_after = now() + $3::interval WHERE id = $1`, id, truncate(msg, 300), delay.String())
			return err
		})
		if noRows(err) {
			return done, nil
		}
		if err != nil {
			return done, err
		}
	}
}
