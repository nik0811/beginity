package app

import (
	"context"
	"regexp"
	"strings"

	"github.com/beginity/backend/graph/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ---------- notifications (written in the same transaction as the event) ----------

var prefColumn = map[string]string{
	"connection":  "notify_connections",
	"opportunity": "notify_opportunities",
	"message":     "notify_messages",
	"engagement":  "notify_engagement",
	"mention":     "notify_engagement",
	"group":       "notify_connections",
}

// notify inserts a notification unless the recipient is the actor, has blocked
// the actor, or has turned that category off. dedupe collapses repeats.
func notify(ctx context.Context, tx pgx.Tx, user, actor uuid.UUID, kind, text, href, dedupe string) error {
	if user == actor {
		return nil
	}
	pref := prefColumn[kind]
	cond := "TRUE"
	if pref != "" {
		cond = "COALESCE((SELECT " + pref + " FROM user_settings WHERE user_id = $1), true)"
	}
	var d *string
	if dedupe != "" {
		d = &dedupe
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO notifications (user_id, kind, actor_id, text, href, dedupe_key)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE `+cond+`
		  AND NOT EXISTS (SELECT 1 FROM blocks WHERE (blocker_id = $1 AND blocked_id = $3) OR (blocker_id = $3 AND blocked_id = $1))
		  AND EXISTS (SELECT 1 FROM users WHERE id = $1 AND account_status = 'active')
		ON CONFLICT (user_id, dedupe_key) DO NOTHING`, user, kind, actor, truncate(text, 300), href, d)
	return err
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func displayName(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id uuid.UUID) string {
	var n string
	_ = q.QueryRow(ctx, `SELECT display_name FROM profiles WHERE user_id = $1`, id).Scan(&n)
	if n == "" {
		return "Someone"
	}
	return n
}

var mentionRe = regexp.MustCompile(`(?:^|[^a-z0-9_])@([a-z0-9_]{3,20})`)

// notifyMentions notifies @mentioned users who can see the post.
func notifyMentions(ctx context.Context, tx pgx.Tx, actor uuid.UUID, body string, postID uuid.UUID, kindText string) error {
	seen := map[string]bool{}
	for _, m := range mentionRe.FindAllStringSubmatch(strings.ToLower(body), 10) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		var uid uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT user_id FROM profiles WHERE lower(username) = $1`, m[1]).Scan(&uid); err != nil {
			continue
		}
		var visible bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posts p JOIN profiles ap ON ap.user_id = p.author_id WHERE p.id = $2 AND `+postVisible+`)`, uid, postID).Scan(&visible); err != nil || !visible {
			continue
		}
		if err := notify(ctx, tx, uid, actor, "mention", displayName(ctx, tx, actor)+" mentioned you in a "+kindText, "/posts/"+postID.String(), "mention:"+postID.String()+":"+uid.String()); err != nil {
			return err
		}
	}
	return nil
}

// ---------- relationships ----------

func (a *App) target(ctx context.Context, viewer uuid.UUID, userID string) (uuid.UUID, error) {
	id, err := parseID(userID)
	if err != nil {
		return id, err
	}
	if id == viewer {
		return id, invalid("userId", "You can't do that to yourself.")
	}
	var ok bool
	err = a.DB.QueryRow(ctx, `SELECT `+activeUser("$2")+` AND NOT EXISTS (SELECT 1 FROM blocks WHERE blocker_id = $2 AND blocked_id = $1)`, viewer, id).Scan(&ok)
	if err != nil {
		return id, err
	}
	if !ok {
		return id, errNotFound
	}
	return id, nil
}

func (a *App) relationship(ctx context.Context, viewer, other uuid.UUID) (*model.Relationship, error) {
	p, err := a.profileByID(ctx, viewer, other)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errNotFound
	}
	return p.Relationship, nil
}

func (a *App) blockedEither(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, x, y uuid.UUID) (bool, error) {
	var b bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM blocks WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))`, x, y).Scan(&b)
	return b, err
}

// followEachOther makes two newly connected people follow each other. It adds
// no notification of its own: the connection notification already tells them.
// Either of them can unfollow later and stay connected.
func followEachOther(ctx context.Context, tx pgx.Tx, x, y uuid.UUID) error {
	_, err := tx.Exec(ctx, `INSERT INTO follows (follower_id, followee_id) VALUES ($1,$2), ($2,$1) ON CONFLICT DO NOTHING`, x, y)
	return err
}

func (a *App) Follow(ctx context.Context, userID string) (*model.Relationship, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := a.target(ctx, v, userID)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "follow:"+v.String(), 200, 3600e9); err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		if b, err := a.blockedEither(ctx, tx, v, t); err != nil || b {
			if b {
				return errForbidden
			}
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO follows (follower_id, followee_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, v, t)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return notify(ctx, tx, t, v, "connection", displayName(ctx, tx, v)+" started following you", "/profile/"+usernameOf(ctx, tx, v), "follow:"+v.String())
	})
	if err != nil {
		return nil, err
	}
	return a.relationship(ctx, v, t)
}

func usernameOf(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id uuid.UUID) string {
	var u string
	_ = q.QueryRow(ctx, `SELECT username FROM profiles WHERE user_id = $1`, id).Scan(&u)
	return u
}

func (a *App) Unfollow(ctx context.Context, userID string) (*model.Relationship, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := a.target(ctx, v, userID)
	if err != nil {
		return nil, err
	}
	if _, err := a.DB.Exec(ctx, `DELETE FROM follows WHERE follower_id = $1 AND followee_id = $2`, v, t); err != nil {
		return nil, err
	}
	return a.relationship(ctx, v, t)
}

func (a *App) RequestConnection(ctx context.Context, userID string) (*model.Relationship, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := a.target(ctx, v, userID)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "connect:"+v.String(), 100, 24*3600e9); err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		if b, err := a.blockedEither(ctx, tx, v, t); err != nil || b {
			if b {
				return errForbidden
			}
			return err
		}
		// Lock both directions in a stable order to avoid races between mutual requests.
		var incoming, outgoing string
		_ = tx.QueryRow(ctx, `SELECT status FROM connection_requests WHERE sender_id = $1 AND recipient_id = $2 FOR UPDATE`, t, v).Scan(&incoming)
		_ = tx.QueryRow(ctx, `SELECT status FROM connection_requests WHERE sender_id = $1 AND recipient_id = $2 FOR UPDATE`, v, t).Scan(&outgoing)
		switch {
		case incoming == "accepted" || outgoing == "accepted":
			return nil
		case incoming == "pending": // they already asked: connecting accepts
			if _, err := tx.Exec(ctx, `UPDATE connection_requests SET status = 'accepted', updated_at = now() WHERE sender_id = $1 AND recipient_id = $2`, t, v); err != nil {
				return err
			}
			if err := followEachOther(ctx, tx, v, t); err != nil {
				return err
			}
			return notify(ctx, tx, t, v, "connection", displayName(ctx, tx, v)+" accepted your connection request", "/profile/"+usernameOf(ctx, tx, v), "")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO connection_requests (sender_id, recipient_id) VALUES ($1,$2)
			ON CONFLICT (sender_id, recipient_id) DO UPDATE SET status = 'pending', updated_at = now()`, v, t); err != nil {
			return err
		}
		return notify(ctx, tx, t, v, "connection", displayName(ctx, tx, v)+" wants to connect", "/network", "connreq:"+v.String())
	})
	if err != nil {
		return nil, err
	}
	return a.relationship(ctx, v, t)
}

func (a *App) RespondToConnection(ctx context.Context, userID string, accept bool) (*model.Relationship, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	status := "declined"
	if accept {
		status = "accepted"
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE connection_requests SET status = $3, updated_at = now() WHERE sender_id = $1 AND recipient_id = $2 AND status = 'pending'`, t, v, status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		if accept {
			if err := followEachOther(ctx, tx, v, t); err != nil {
				return err
			}
			return notify(ctx, tx, t, v, "connection", displayName(ctx, tx, v)+" accepted your connection request", "/profile/"+usernameOf(ctx, tx, v), "")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.relationship(ctx, v, t)
}

func (a *App) RemoveConnection(ctx context.Context, userID string) (*model.Relationship, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var wasConnected bool
		if err := tx.QueryRow(ctx, `WITH gone AS (
			DELETE FROM connection_requests WHERE ((sender_id = $1 AND recipient_id = $2) OR (sender_id = $2 AND recipient_id = $1))
			  AND (status = 'accepted' OR (status = 'pending' AND sender_id = $1)) RETURNING status)
			SELECT EXISTS (SELECT 1 FROM gone WHERE status = 'accepted')`, v, t).Scan(&wasConnected); err != nil {
			return err
		}
		if !wasConnected {
			return nil // a withdrawn request never created follows
		}
		// Ending a connection ends the follows in both directions too.
		_, err := tx.Exec(ctx, `DELETE FROM follows WHERE (follower_id = $1 AND followee_id = $2) OR (follower_id = $2 AND followee_id = $1)`, v, t)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.relationship(ctx, v, t)
}

func (a *App) Block(ctx context.Context, userID string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	t, err := parseID(userID)
	if err != nil {
		return false, err
	}
	if t == v {
		return false, invalid("userId", "You can't block yourself.")
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO blocks (blocker_id, blocked_id) SELECT $1, $2 WHERE EXISTS (SELECT 1 FROM users WHERE id = $2) ON CONFLICT DO NOTHING`, v, t); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM follows WHERE (follower_id = $1 AND followee_id = $2) OR (follower_id = $2 AND followee_id = $1)`,
			`DELETE FROM connection_requests WHERE (sender_id = $1 AND recipient_id = $2) OR (sender_id = $2 AND recipient_id = $1)`,
		} {
			if _, err := tx.Exec(ctx, q, v, t); err != nil {
				return err
			}
		}
		return nil
	})
	a.audit(ctx, v, "user.block", "user", t.String(), "completed")
	return err == nil, err
}

func (a *App) Unblock(ctx context.Context, userID string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	t, err := parseID(userID)
	if err != nil {
		return false, err
	}
	_, err = a.DB.Exec(ctx, `DELETE FROM blocks WHERE blocker_id = $1 AND blocked_id = $2`, v, t)
	return err == nil, err
}

func (a *App) Network(ctx context.Context) (*model.Network, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	list := func(where string) ([]*model.Profile, error) {
		rows, err := a.DB.Query(ctx, profileSelect+visibleUser+" AND "+where+" ORDER BY pr.display_name LIMIT 200", v)
		if err != nil {
			return nil, err
		}
		ps, err := a.scanProfiles(ctx, v, rows)
		if ps == nil {
			ps = []*model.Profile{}
		}
		return ps, err
	}
	n := &model.Network{}
	if n.Connections, err = list(`pr.user_id IN (SELECT CASE WHEN sender_id = $1 THEN recipient_id ELSE sender_id END FROM connection_requests WHERE status = 'accepted' AND (sender_id = $1 OR recipient_id = $1))`); err != nil {
		return nil, err
	}
	if n.Incoming, err = list(`pr.user_id IN (SELECT sender_id FROM connection_requests WHERE recipient_id = $1 AND status = 'pending')`); err != nil {
		return nil, err
	}
	if n.Outgoing, err = list(`pr.user_id IN (SELECT recipient_id FROM connection_requests WHERE sender_id = $1 AND status = 'pending')`); err != nil {
		return nil, err
	}
	sp, err := a.SuggestedPeople(ctx, &model.PageInput{First: ptr32(10)})
	if err != nil {
		return nil, err
	}
	n.Suggestions = sp.Items
	return n, nil
}

func ptr32(v int32) *int32 { return &v }
