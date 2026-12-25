package app

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func isMember(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, conv, user uuid.UUID) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_members WHERE conversation_id = $1 AND user_id = $2)`, conv, user).Scan(&ok)
	return ok, err
}

func (a *App) loadConversations(ctx context.Context, v uuid.UUID, where string, pg page, args ...any) ([]*model.Conversation, []time.Time, []uuid.UUID, error) {
	cond, kargs := pg.keyset("COALESCE(c.last_message_at, c.created_at)", "c.id", len(args)+2)
	rows, err := a.DB.Query(ctx, `
		SELECT c.id, c.kind, c.title, COALESCE(c.last_message_at, c.created_at),
		       (SELECT count(*) FROM messages m WHERE m.conversation_id = c.id AND m.sender_id <> $1 AND m.created_at > cm.last_read_at)
		FROM conversations c JOIN conversation_members cm ON cm.conversation_id = c.id AND cm.user_id = $1
		WHERE `+where+` AND `+cond+`
		ORDER BY COALESCE(c.last_message_at, c.created_at) DESC, c.id DESC LIMIT `+itoa(pg.limit+1), append(append([]any{v}, args...), kargs...)...)
	if err != nil {
		return nil, nil, nil, err
	}
	var out []*model.Conversation
	var times []time.Time
	var ids []uuid.UUID
	for rows.Next() {
		var c model.Conversation
		var id uuid.UUID
		var t time.Time
		if err := rows.Scan(&id, &c.Kind, &c.Title, &t, &c.UnreadCount); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		c.ID, c.UpdatedAt, c.Members = id.String(), ts(t), []*model.ProfileSummary{}
		out = append(out, &c)
		times = append(times, t)
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) == 0 {
		return []*model.Conversation{}, nil, nil, nil
	}
	byID := map[uuid.UUID]*model.Conversation{}
	for i, c := range out {
		byID[ids[i]] = c
	}
	mrows, err := a.DB.Query(ctx, `SELECT cm.conversation_id, `+summaryCols+` FROM conversation_members cm JOIN profiles ap ON ap.user_id = cm.user_id
		WHERE cm.conversation_id = ANY($1) ORDER BY ap.display_name`, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	for mrows.Next() {
		var cid, uid uuid.UUID
		var uname, name, headline string
		var avatar *uuid.UUID
		var verified bool
		if err := mrows.Scan(&cid, &uid, &uname, &name, &headline, &avatar, &verified); err != nil {
			mrows.Close()
			return nil, nil, nil, err
		}
		c := byID[cid]
		c.Members = append(c.Members, a.scanSummary(uid, uname, name, headline, avatar, verified))
		if c.Kind == "direct" && uid != v {
			c.Title = name
		}
	}
	mrows.Close()
	lrows, err := a.DB.Query(ctx, `SELECT DISTINCT ON (m.conversation_id) m.conversation_id, m.id, m.sender_id, m.body, m.client_id, m.media_id, m.created_at
		FROM messages m WHERE m.conversation_id = ANY($1) ORDER BY m.conversation_id, m.created_at DESC, m.id DESC`, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	var last []*model.Message
	mediaFor := map[int]uuid.UUID{}
	for lrows.Next() {
		var cid, mid, sender uuid.UUID
		var msg model.Message
		var media *uuid.UUID
		var created time.Time
		if err := lrows.Scan(&cid, &mid, &sender, &msg.Body, &msg.ClientID, &media, &created); err != nil {
			lrows.Close()
			return nil, nil, nil, err
		}
		msg.ID, msg.ConversationID, msg.FromMe, msg.CreatedAt = mid.String(), cid.String(), sender == v, ts(created)
		for _, m := range byID[cid].Members {
			if m.ID == sender.String() {
				msg.Sender = m
			}
		}
		if msg.Sender == nil {
			msg.Sender = &model.ProfileSummary{ID: sender.String(), Name: "Former member"}
		}
		if media != nil {
			mediaFor[len(last)] = *media
		}
		last = append(last, &msg)
		byID[cid].LastMessage = &msg
	}
	lrows.Close()
	if err := a.attachMessageMedia(ctx, v, last, mediaFor); err != nil {
		return nil, nil, nil, err
	}
	return out, times, ids, nil
}

func (a *App) Conversations(ctx context.Context, p *model.PageInput) (*model.ConversationPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	cs, times, ids, err := a.loadConversations(ctx, v, "TRUE", pg)
	if err != nil {
		return nil, err
	}
	out := &model.ConversationPage{Items: cs}
	if len(cs) > pg.limit {
		out.Items, out.NextCursor = cs[:pg.limit], cursor(times[pg.limit-1], ids[pg.limit-1])
	}
	return out, nil
}

func (a *App) Conversation(ctx context.Context, id string) (*model.Conversation, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	cs, _, _, err := a.loadConversations(ctx, v, "c.id = $2", page{limit: 1}, cid)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	return cs[0], nil
}

func (a *App) Messages(ctx context.Context, conversationID string, p *model.PageInput) (*model.MessagePage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID(conversationID)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	if ok, err := isMember(ctx, a.DB, cid, v); err != nil || !ok {
		if err == nil {
			err = errNotFound
		}
		return nil, err
	}
	cond, kargs := pg.keyset("m.created_at", "m.id", 3)
	rows, err := a.DB.Query(ctx, `SELECT m.id, m.sender_id, COALESCE(ap.username, ''), COALESCE(ap.display_name, 'Former member'), COALESCE(ap.headline, ''),
		ap.avatar_media_id, COALESCE(ap.verified, false), m.body, m.client_id, m.media_id, m.created_at
		FROM messages m LEFT JOIN profiles ap ON ap.user_id = m.sender_id
		WHERE $1::uuid IS NOT NULL AND m.conversation_id = $2 AND `+cond+` ORDER BY m.created_at DESC, m.id DESC LIMIT `+itoa(pg.limit+1), append([]any{v, cid}, kargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &model.MessagePage{Items: []*model.Message{}}
	var lastT time.Time
	var lastID uuid.UUID
	mediaFor := map[int]uuid.UUID{}
	for rows.Next() {
		var m model.Message
		var id, sender uuid.UUID
		var uname, name, headline string
		var avatar, media *uuid.UUID
		var verified bool
		var created time.Time
		if err := rows.Scan(&id, &sender, &uname, &name, &headline, &avatar, &verified, &m.Body, &m.ClientID, &media, &created); err != nil {
			return nil, err
		}
		if len(out.Items) == pg.limit {
			out.NextCursor = cursor(lastT, lastID)
			break
		}
		m.ID, m.ConversationID, m.FromMe, m.CreatedAt = id.String(), cid.String(), sender == v, ts(created)
		m.Sender = a.scanSummary(sender, uname, name, headline, avatar, verified)
		if media != nil {
			mediaFor[len(out.Items)] = *media
		}
		out.Items = append(out.Items, &m)
		lastT, lastID = created, id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := a.attachMessageMedia(ctx, v, out.Items, mediaFor); err != nil {
		return nil, err
	}
	return out, nil
}

func (a *App) attachMessageMedia(ctx context.Context, viewer uuid.UUID, msgs []*model.Message, mediaFor map[int]uuid.UUID) error {
	if len(mediaFor) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(mediaFor))
	for _, id := range mediaFor {
		ids = append(ids, id)
	}
	items, err := a.mediaByIDs(ctx, viewer, ids, false)
	if err != nil {
		return err
	}
	for i, id := range mediaFor {
		msgs[i].Media = items[id]
	}
	return nil
}

// canMessage applies blocks and the recipient's "messages from" setting.
func canMessage(ctx context.Context, tx pgx.Tx, from, to uuid.UUID) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT `+activeUser("$2")+`
		AND NOT EXISTS (SELECT 1 FROM blocks WHERE (blocker_id = $1 AND blocked_id = $2) OR (blocker_id = $2 AND blocked_id = $1))
		AND (COALESCE((SELECT messages_from FROM user_settings WHERE user_id = $2), 'everyone') = 'everyone' OR `+connected("$2")+`)`, from, to).Scan(&ok)
	return ok, err
}

func directKey(x, y uuid.UUID) string {
	k := []string{x.String(), y.String()}
	sort.Strings(k)
	return k[0] + ":" + k[1]
}

func (a *App) StartConversation(ctx context.Context, userID string) (*model.Conversation, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	t, err := parseID(userID)
	if err != nil {
		return nil, err
	}
	if t == v {
		return nil, invalid("userId", "You can't message yourself.")
	}
	var cid uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		key := directKey(v, t)
		if err := tx.QueryRow(ctx, `SELECT id FROM conversations WHERE direct_key = $1`, key).Scan(&cid); err == nil {
			return nil
		}
		ok, err := canMessage(ctx, tx, v, t)
		if err != nil {
			return err
		}
		if !ok {
			return &Error{Kind: "forbidden", Message: "This person only accepts messages from their connections."}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO conversations (kind, direct_key) VALUES ('direct', $1) ON CONFLICT (direct_key) DO UPDATE SET direct_key = EXCLUDED.direct_key RETURNING id`, key).Scan(&cid); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_members (conversation_id, user_id) VALUES ($1,$2),($1,$3) ON CONFLICT DO NOTHING`, cid, v, t)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.Conversation(ctx, cid.String())
}

func (a *App) SendMessage(ctx context.Context, conversationID, body string, clientID, mediaID *string) (*model.Message, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := parseID(conversationID)
	if err != nil {
		return nil, err
	}
	var media *uuid.UUID
	if mediaID != nil && strings.TrimSpace(*mediaID) != "" {
		m, err := parseID(*mediaID)
		if err != nil {
			return nil, invalid("mediaId", "That photo isn't available.")
		}
		media = &m
	}
	text := strings.TrimSpace(body)
	if text == "" && media == nil {
		return nil, invalid("text", "Write a message or attach a photo.")
	}
	if text != "" {
		text, err = cleanText("text", body, 1, 4000)
		if err != nil {
			return nil, err
		}
	}
	if clientID != nil && (len(*clientID) < 8 || len(*clientID) > 64) {
		return nil, invalid("clientId", "Invalid client id.")
	}
	if err := a.rate(ctx, "msg:"+v.String(), 300, time.Hour); err != nil {
		return nil, err
	}
	var mid uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if clientID != nil { // idempotent retry after a lost response
			if err := tx.QueryRow(ctx, `SELECT id FROM messages WHERE sender_id = $1 AND client_id = $2 AND conversation_id = $3`, v, *clientID, cid).Scan(&mid); err == nil {
				return nil
			}
		}
		var kind string
		if err := tx.QueryRow(ctx, `SELECT c.kind FROM conversations c JOIN conversation_members cm ON cm.conversation_id = c.id AND cm.user_id = $2 WHERE c.id = $1 FOR UPDATE OF c`, cid, v).Scan(&kind); err != nil {
			return errNotFound
		}
		rows, err := tx.Query(ctx, `SELECT user_id FROM conversation_members WHERE conversation_id = $1 AND user_id <> $2`, cid, v)
		if err != nil {
			return err
		}
		var others []uuid.UUID
		for rows.Next() {
			var u uuid.UUID
			if err := rows.Scan(&u); err != nil {
				rows.Close()
				return err
			}
			others = append(others, u)
		}
		rows.Close()
		if kind == "direct" && len(others) == 1 {
			// Policy applies until the recipient has replied in this conversation.
			var replied bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE conversation_id = $1 AND sender_id = $2)`, cid, others[0]).Scan(&replied); err != nil {
				return err
			}
			if b, err := a.blockedEither(ctx, tx, v, others[0]); err != nil || b {
				if b {
					return &Error{Kind: "forbidden", Message: "You can't message this person."}
				}
				return err
			}
			if !replied {
				ok, err := canMessage(ctx, tx, v, others[0])
				if err != nil {
					return err
				}
				if !ok {
					return &Error{Kind: "forbidden", Message: "This person only accepts messages from their connections."}
				}
			}
		}
		if media != nil {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published' AND kind = 'image')`, *media, v).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return invalid("mediaId", "That photo isn't available.")
			}
		}
		err = tx.QueryRow(ctx, `INSERT INTO messages (conversation_id, sender_id, body, client_id, media_id) VALUES ($1,$2,$3,$4,$5) RETURNING id`, cid, v, text, clientID, media).Scan(&mid)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE conversations SET last_message_at = now() WHERE id = $1`, cid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_members SET last_read_at = now() WHERE conversation_id = $1 AND user_id = $2`, cid, v); err != nil {
			return err
		}
		name := displayName(ctx, tx, v)
		note := name + " sent you a message"
		if text == "" {
			note = name + " sent you a photo"
		}
		hour := time.Now().UTC().Format("2006010215")
		for _, o := range others {
			if err := notify(ctx, tx, o, v, "message", note, "/messages/"+cid.String(), "msg:"+cid.String()+":"+hour); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	page, err := a.Messages(ctx, conversationID, &model.PageInput{First: ptr32(50)})
	if err != nil {
		return nil, err
	}
	for _, m := range page.Items {
		if m.ID == mid.String() {
			return m, nil
		}
	}
	return nil, errNotFound
}

func (a *App) MarkConversationRead(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	cid, err := parseID(id)
	if err != nil {
		return false, err
	}
	tag, err := a.DB.Exec(ctx, `UPDATE conversation_members SET last_read_at = now() WHERE conversation_id = $1 AND user_id = $2`, cid, v)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, errNotFound
	}
	_, _ = a.DB.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE user_id = $1 AND kind = 'message' AND href = $2 AND read_at IS NULL`, v, "/messages/"+cid.String())
	return true, nil
}

// ---------- notifications ----------

func (a *App) Notifications(ctx context.Context, p *model.PageInput) (*model.NotificationPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	cond, kargs := pg.keyset("n.created_at", "n.id", 2)
	rows, err := a.DB.Query(ctx, `SELECT n.id, n.kind, n.text, n.href, n.read_at IS NOT NULL, n.created_at,
		ap.user_id, ap.username, ap.display_name, ap.headline, ap.avatar_media_id, ap.verified
		FROM notifications n LEFT JOIN profiles ap ON ap.user_id = n.actor_id
		WHERE n.user_id = $1 AND (n.actor_id IS NULL OR `+notBlocked("n.actor_id")+`) AND `+cond+`
		ORDER BY n.created_at DESC, n.id DESC LIMIT `+itoa(pg.limit+1), append([]any{v}, kargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &model.NotificationPage{Items: []*model.Notification{}}
	var lastT time.Time
	var lastID uuid.UUID
	for rows.Next() {
		var n model.Notification
		var id uuid.UUID
		var created time.Time
		var aid, avatar *uuid.UUID
		var uname, name, headline *string
		var verified *bool
		if err := rows.Scan(&id, &n.Kind, &n.Text, &n.Href, &n.Read, &created, &aid, &uname, &name, &headline, &avatar, &verified); err != nil {
			return nil, err
		}
		if len(out.Items) == pg.limit {
			out.NextCursor = cursor(lastT, lastID)
			break
		}
		n.ID, n.CreatedAt = id.String(), ts(created)
		if aid != nil && uname != nil {
			n.Actor = a.scanSummary(*aid, *uname, *name, *headline, avatar, *verified)
		}
		out.Items = append(out.Items, &n)
		lastT, lastID = created, id
	}
	return out, rows.Err()
}

func (a *App) UnreadNotificationCount(ctx context.Context) (int32, error) {
	v, err := me(ctx)
	if err != nil {
		return 0, err
	}
	var n int32
	err = a.DB.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL`, v).Scan(&n)
	return n, err
}

func (a *App) UnreadMessageCount(ctx context.Context, v uuid.UUID) (int32, error) {
	var n int32
	err := a.DB.QueryRow(ctx, `SELECT count(*) FROM conversation_members cm WHERE cm.user_id = $1
		AND EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = cm.conversation_id AND m.sender_id <> $1 AND m.created_at > cm.last_read_at)`, v).Scan(&n)
	return n, err
}

func (a *App) MarkNotificationRead(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	nid, err := parseID(id)
	if err != nil {
		return false, err
	}
	tag, err := a.DB.Exec(ctx, `UPDATE notifications SET read_at = COALESCE(read_at, now()) WHERE id = $1 AND user_id = $2`, nid, v)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, errNotFound
	}
	return true, nil
}

func (a *App) MarkAllNotificationsRead(ctx context.Context) (int32, error) {
	v, err := me(ctx)
	if err != nil {
		return 0, err
	}
	tag, err := a.DB.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE user_id = $1 AND read_at IS NULL`, v)
	return int32(tag.RowsAffected()), err
}

var _ = strings.TrimSpace
