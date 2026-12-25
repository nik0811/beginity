package app

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/beginity/backend/graph/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const postSelect = `
SELECT p.id, ` + summaryCols + `, p.body, p.topic, p.media_id, p.audience, p.group_id, p.like_count, p.comment_count,
       EXISTS (SELECT 1 FROM post_reactions r WHERE r.post_id = p.id AND r.user_id = $1),
       EXISTS (SELECT 1 FROM saved_items s WHERE s.user_id = $1 AND s.target_type = 'post' AND s.target_id = p.id),
       p.created_at, p.edited_at, p.status
FROM posts p JOIN profiles ap ON ap.user_id = p.author_id
WHERE ` + postVisible

func (a *App) queryPosts(ctx context.Context, viewer uuid.UUID, extra string, pg page, args ...any) (*model.PostPage, error) {
	cond, kargs := pg.keyset("p.created_at", "p.id", len(args)+2)
	q := postSelect + " AND " + extra + " AND " + cond + " ORDER BY p.created_at DESC, p.id DESC LIMIT " + itoa(pg.limit+1)
	return a.pagePosts(ctx, viewer, q, pg, append(append([]any{viewer}, args...), kargs...)...)
}

// pagePosts runs a post query that returns one row more than the page holds, newest first,
// and turns it into a page with its cursor.
func (a *App) pagePosts(ctx context.Context, viewer uuid.UUID, q string, pg page, args ...any) (*model.PostPage, error) {
	rows, err := a.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	posts, times, ids, err := a.scanPosts(ctx, viewer, rows)
	if err != nil {
		return nil, err
	}
	out := &model.PostPage{Items: posts}
	if len(posts) > pg.limit {
		out.Items = posts[:pg.limit]
		out.NextCursor = cursor(times[pg.limit-1], ids[pg.limit-1])
	}
	return out, nil
}

func (a *App) scanPosts(ctx context.Context, viewer uuid.UUID, rows pgx.Rows) ([]*model.Post, []time.Time, []uuid.UUID, error) {
	defer rows.Close()
	posts := []*model.Post{}
	var times []time.Time
	var ids []uuid.UUID
	var mediaIDs []uuid.UUID
	mediaFor := map[int]uuid.UUID{}
	for rows.Next() {
		var p model.Post
		var id, author uuid.UUID
		var uname, name, headline, audience, status string
		var avatar, media, group *uuid.UUID
		var verified bool
		var created time.Time
		var edited *time.Time
		if err := rows.Scan(&id, &author, &uname, &name, &headline, &avatar, &verified, &p.Body, &p.Topic, &media, &audience, &group,
			&p.LikeCount, &p.CommentCount, &p.Liked, &p.Saved, &created, &edited, &status); err != nil {
			return nil, nil, nil, err
		}
		p.Pending = status == "pending"
		p.ID, p.Author = id.String(), a.scanSummary(author, uname, name, headline, avatar, verified)
		p.Audience = model.PostAudience(strings.ToUpper(audience))
		if group != nil {
			g := group.String()
			p.GroupID = &g
		}
		p.CanEdit = author == viewer
		p.CreatedAt, p.EditedAt = ts(created), tsp(edited)
		if media != nil {
			mediaFor[len(posts)] = *media
			mediaIDs = append(mediaIDs, *media)
		}
		posts = append(posts, &p)
		times = append(times, created)
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	var held []string
	for _, p := range posts {
		if p.Pending {
			held = append(held, p.ID)
		}
	}
	if reasons, err := a.pendingReasons(ctx, held); err != nil {
		return nil, nil, nil, err
	} else {
		for _, p := range posts {
			if p.Pending {
				reason := reasons[p.ID]
				if reason == "" {
					reason = holdMessage
				}
				p.PendingReason = &reason
			}
		}
	}
	if len(mediaIDs) > 0 {
		// Attachments inherit the post's (already checked) visibility.
		items, err := a.mediaByIDs(ctx, viewer, mediaIDs, false)
		if err != nil {
			return nil, nil, nil, err
		}
		for i, mid := range mediaFor {
			posts[i].Media = items[mid]
		}
	}
	return posts, times, ids, nil
}

func (a *App) Feed(ctx context.Context, tab model.FeedTab, p *model.PageInput) (*model.PostPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	if tab == model.FeedTabFollowing {
		return a.followingPosts(ctx, v, pg)
	}
	// For you: everything the viewer may see, excluding group-only chatter.
	return a.queryPosts(ctx, v, `p.audience <> 'group'`, pg)
}

// fanOutLimit is the most followed people the Following tab is built from one author at a
// time. Past it, walking all posts newest first finds a page sooner than asking each author.
const fanOutLimit = 400

// followingPosts is the Following tab: the viewer's own posts and those of the people they
// follow. Connecting makes people follow each other, so follows alone decide this tab;
// unfollowing a connection takes their posts out of it.
//
// Someone who follows a handful of the whole membership would make a newest-first walk of
// every post skip thousands of rows for each one it keeps. So for them the query goes the
// other way: for each followed author, read that author's newest visible posts off
// posts_live_author_idx (one page's worth is enough, since no author can fill more than
// the whole page), then sort only those. The visibility rule runs inside, per author, so a
// run of posts the viewer may not see never hides an older one they may.
func (a *App) followingPosts(ctx context.Context, viewer uuid.UUID, pg page) (*model.PostPage, error) {
	var following int
	if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM follows WHERE follower_id = $1 LIMIT `+itoa(fanOutLimit+1)+`) f`, viewer).Scan(&following); err != nil {
		return nil, err
	}
	if following > fanOutLimit {
		return a.queryPosts(ctx, viewer, `(p.author_id = $1 OR p.author_id IN (SELECT followee_id FROM follows WHERE follower_id = $1))`, pg)
	}
	cond, kargs := pg.keyset("p.created_at", "p.id", 2)
	n := itoa(pg.limit + 1)
	q := `SELECT x.* FROM (SELECT $1::uuid AS uid UNION SELECT followee_id FROM follows WHERE follower_id = $1) f
		CROSS JOIN LATERAL (` + postSelect + ` AND p.author_id = f.uid AND ` + cond + ` ORDER BY p.created_at DESC, p.id DESC LIMIT ` + n + `) x
		ORDER BY x.created_at DESC, x.id DESC LIMIT ` + n
	return a.pagePosts(ctx, viewer, q, pg, append([]any{viewer}, kargs...)...)
}

func (a *App) Post(ctx context.Context, id string) (*model.Post, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	pg, _ := a.queryPosts(ctx, v, "p.id = $2", page{limit: 1}, pid)
	if pg == nil || len(pg.Items) == 0 {
		return nil, nil
	}
	return pg.Items[0], nil
}

func (a *App) UserPosts(ctx context.Context, username string, p *model.PageInput) (*model.PostPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	return a.queryPosts(ctx, v, `lower(ap.username) = lower($2)`, pg, strings.TrimPrefix(username, "@"))
}

// A post's topic field holds up to maxTopicTags short tags. People type them
// as "#ai #saas" or "AI, SaaS"; they are stored as "AI, SaaS" so every client
// can show each tag on its own and each tag can trend and be browsed on its own.
const maxTopicTags = 5

// topicSplit matches the separators between tags, in Go and in SQL alike.
const topicSplit = `\s*[#,]+\s*`

var topicSplitRe = regexp.MustCompile(topicSplit)

func cleanTopic(raw string) (string, error) {
	raw = strings.ReplaceAll(raw, "\x00", "")
	seen := map[string]bool{}
	var tags []string
	for _, part := range topicSplitRe.Split(raw, -1) {
		tag := strings.Join(strings.Fields(part), " ")
		if tag == "" || seen[strings.ToLower(tag)] {
			continue
		}
		if utf8.RuneCountInString(tag) < 2 {
			return "", invalid("topic", "Use at least 2 characters for each topic.")
		}
		seen[strings.ToLower(tag)] = true
		tags = append(tags, tag)
	}
	if len(tags) > maxTopicTags {
		return "", invalid("topic", fmt.Sprintf("Use at most %d topics.", maxTopicTags))
	}
	return cleanText("topic", strings.Join(tags, ", "), 2, 40)
}

// topicTags is a post's topic as its list of lowercased tags. It is spelled exactly as the
// posts_topic_tags_gin index spells it (migration 000016): change one and change the other.
const topicTags = `regexp_split_to_array(lower(btrim(p.topic)), '` + topicSplit + `')`

// topicWindow is how many of the newest posts are looked through to see whether a tag is
// common there.
const topicWindow = 3000

// TopicPosts lists the posts carrying one tag, newest first.
//
// No single plan is fast for every tag. A common tag is found within the first few hundred
// of the newest posts; a tag ten posts carry would mean reading every post ever written
// to find them (12 seconds at 3 million posts), and PostgreSQL's estimate for a tag it has
// no statistics on is too coarse to tell the two apart. So this looks first:
//
//  1. Among the topicWindow posts this page starts from, does the tag fill a page twice
//     over? Then walking posts newest first is the quick way, and stops inside that window.
//  2. Otherwise the tag index lists the tag's posts, the newest few hundred of them from
//     where this page starts are taken, and only those are read. If too many of them turn
//     out to be hidden from this viewer to fill the page, a wider slice is taken.
func (a *App) TopicPosts(ctx context.Context, topic string, p *model.PageInput) (*model.PostPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	tag := strings.Join(strings.Fields(strings.Trim(strings.TrimSpace(topic), "#")), " ")
	// Matches a post when the topic is one of its tags.
	const tagged = `p.topic IS NOT NULL AND ` + topicTags + ` @> ARRAY[lower($1)]`

	cond, kargs := pg.keyset("p.created_at", "p.id", 2)
	var near int
	if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM (
			SELECT p.topic FROM posts p WHERE p.status IN ('published', 'pending') AND `+cond+`
			ORDER BY p.created_at DESC, p.id DESC LIMIT `+itoa(topicWindow)+`) p
		WHERE `+tagged, append([]any{tag}, kargs...)...).Scan(&near); err != nil {
		return nil, err
	}
	if near >= 2*(pg.limit+1) {
		return a.queryPosts(ctx, v, `p.topic IS NOT NULL AND `+topicTags+` @> ARRAY[lower($2)] AND p.audience <> 'group'`, pg, tag)
	}
	// OFFSET 0 keeps the tag lookup a query of its own, so it is answered from the tag index
	// whatever the planner guesses about how common the tag is.
	cond, kargs = pg.keyset("t.created_at", "t.id", 2)
	for slice := 400; ; slice *= 10 {
		var ids []uuid.UUID
		if err := a.DB.QueryRow(ctx, `SELECT COALESCE(array_agg(s.id), '{}') FROM (
				SELECT t.id FROM (
					SELECT p.id, p.created_at FROM posts p
					WHERE `+tagged+` AND p.status IN ('published', 'pending') AND p.audience <> 'group' OFFSET 0) t
				WHERE `+cond+` ORDER BY t.created_at DESC, t.id DESC LIMIT `+itoa(slice)+`) s`,
			append([]any{tag}, kargs...)...).Scan(&ids); err != nil {
			return nil, err
		}
		page, err := a.queryPosts(ctx, v, `p.id = ANY($2) AND p.audience <> 'group'`, pg, ids)
		if err != nil {
			return nil, err
		}
		// Done when the page is full, or when the slice held every post the tag has left.
		if page.NextCursor != nil || len(ids) < slice || slice >= 40_000 {
			return page, nil
		}
	}
}

func (a *App) GroupPosts(ctx context.Context, groupID string, p *model.PageInput) (*model.PostPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	gid, err := parseID(groupID)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	var member bool
	if err := a.DB.QueryRow(ctx, `SELECT `+groupMember("$2"), v, gid).Scan(&member); err != nil {
		return nil, err
	}
	if !member {
		return nil, errNotFound
	}
	return a.queryPosts(ctx, v, `p.group_id = $2`, pg, gid)
}

func (a *App) Topics(ctx context.Context) ([]*model.Topic, error) {
	if _, err := me(ctx); err != nil {
		return nil, err
	}
	if a.TopicsTTL > 0 {
		// One count serves everyone until it is TopicsTTL old. The lock is held while
		// counting, so a burst of requests on an expired list waits for one query
		// instead of each starting their own.
		a.topics.Lock()
		defer a.topics.Unlock()
		if a.topics.list != nil && a.now().Sub(a.topics.at) < a.TopicsTTL {
			return a.topics.list, nil
		}
	}
	rows, err := a.DB.Query(ctx, `
		SELECT mode() WITHIN GROUP (ORDER BY tag), count(*)
		FROM posts, LATERAL regexp_split_to_table(btrim(topic), '`+topicSplit+`') AS tag
		WHERE status = 'published' AND audience = 'public' AND topic IS NOT NULL AND created_at > now() - interval '30 days' AND tag <> ''
		GROUP BY lower(tag) ORDER BY count(*) DESC, lower(tag) LIMIT 20`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*model.Topic{}
	for rows.Next() {
		var t model.Topic
		if err := rows.Scan(&t.Label, &t.PostCount); err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if a.TopicsTTL > 0 {
		a.topics.list, a.topics.at = out, a.now()
	}
	return out, nil
}

func (a *App) CreatePost(ctx context.Context, in model.PostInput) (*model.Post, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked first; see moderation_ai.go. Text the check set aside is still
	// saved, as a pending post only its author can see, so nobody is made to wait or to
	// post twice. It turns public when the case it is held under is passed.
	heldUnder, err := pendingCase(a.screenSubmission(ctx, v, "post", held("createPost", "", in), in.Body, in.Topic))
	if err != nil {
		return nil, err
	}
	if heldUnder != nil {
		if id, ok := a.pendingOf(ctx, *heldUnder, "posts"); ok {
			return a.Post(ctx, id.String()) // the same text again: the post it already has
		}
	}
	body, err := cleanText("text", in.Body, 1, 3000)
	if err != nil {
		return nil, err
	}
	var topic *string
	if in.Topic != nil && strings.TrimSpace(*in.Topic) != "" {
		t, err := cleanTopic(*in.Topic)
		if err != nil {
			return nil, err
		}
		topic = &t
	}
	if err := a.rate(ctx, "post:"+v.String(), 30, time.Hour); err != nil {
		return nil, err
	}
	audience := strings.ToLower(string(in.Audience))
	var group, media *uuid.UUID
	id := uuid.New()
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		if in.Audience == model.PostAudienceGroup {
			if in.GroupID == nil {
				return invalid("audience", "Choose a group.")
			}
			g, err := parseID(*in.GroupID)
			if err != nil {
				return invalid("audience", "Choose a group you belong to.")
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT `+groupMember("$2")+` AND EXISTS (SELECT 1 FROM groups WHERE id = $2 AND status = 'active')`, v, g).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return invalid("audience", "Choose a group you belong to.")
			}
			group = &g
		} else if in.GroupID != nil {
			return invalid("audience", "Only group posts can target a group.")
		}
		if in.MediaID != nil {
			m, err := parseID(*in.MediaID)
			if err != nil {
				return invalid("attachmentId", "That attachment isn't available.")
			}
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items WHERE id = $1 AND owner_id = $2 AND status = 'published' AND kind IN ('image','short','video','podcast'))`, m, v).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return invalid("attachmentId", "That attachment isn't available.")
			}
			media = &m
		}
		status := "published"
		if heldUnder != nil {
			status = "pending"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO posts (id, author_id, body, topic, media_id, audience, group_id, status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			id, v, body, topic, media, audience, group, status); err != nil {
			return err
		}
		if heldUnder != nil {
			return keepPending(ctx, tx, *heldUnder, id) // people it mentions are told when it goes public
		}
		return notifyMentions(ctx, tx, v, body, id, "post")
	})
	if err != nil {
		return nil, err
	}
	if heldUnder != nil {
		a.tellHeld(ctx, v, *heldUnder, "post", "/posts/"+id.String())
	}
	return a.Post(ctx, id.String())
}

func (a *App) EditPost(ctx context.Context, id string, body string, topic *string) (*model.Post, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	screened := a.screenSubmission(ctx, v, "post", submission{Op: "editPost", ID: id, Body: body, Topic: topic}, body, topic)
	heldUnder, err := pendingCase(screened)
	if err != nil {
		return nil, err
	}
	pid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	b, err := cleanText("text", body, 1, 3000)
	if err != nil {
		return nil, err
	}
	// topic omitted: keep it; empty string: clear it.
	var t *string
	keep := topic == nil
	if topic != nil && strings.TrimSpace(*topic) != "" {
		tt, err := cleanTopic(*topic)
		if err != nil {
			return nil, err
		}
		t = &tt
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM posts WHERE id = $1 AND author_id = $2 AND status IN ('published', 'pending') FOR UPDATE`, pid, v).Scan(&status); err != nil {
			if noRows(err) {
				return errNotFound
			}
			return err
		}
		switch {
		case heldUnder != nil && status == "published":
			// A public post keeps its text until the new text is passed (the case carries the edit).
			return screened
		case heldUnder != nil:
			// A pending post takes the new text and now waits on the new case instead.
			if _, err := tx.Exec(ctx, `UPDATE posts SET body = $2, topic = CASE WHEN $4 THEN topic ELSE $3 END WHERE id = $1`, pid, b, t, keep); err != nil {
				return err
			}
			if err := dropPendingCase(ctx, tx, v, pid, heldUnder); err != nil {
				return err
			}
			return keepPending(ctx, tx, *heldUnder, pid)
		case status == "pending":
			// The new text passed the check, so there is nothing left to wait for.
			if _, err := tx.Exec(ctx, `UPDATE posts SET body = $2, topic = CASE WHEN $4 THEN topic ELSE $3 END, status = 'published', created_at = now() WHERE id = $1`, pid, b, t, keep); err != nil {
				return err
			}
			if err := dropPendingCase(ctx, tx, v, pid, nil); err != nil {
				return err
			}
			return notifyMentions(ctx, tx, v, b, pid, "post")
		}
		_, err := tx.Exec(ctx, `UPDATE posts SET body = $2, topic = CASE WHEN $4 THEN topic ELSE $3 END, edited_at = now() WHERE id = $1`, pid, b, t, keep)
		return err
	})
	if err != nil {
		return nil, err
	}
	if heldUnder != nil {
		a.tellHeld(ctx, v, *heldUnder, "post", "/posts/"+id)
	}
	return a.Post(ctx, id)
}

func (a *App) DeletePost(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	pid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE posts SET status = 'removed' WHERE id = $1 AND author_id = $2 AND status IN ('published', 'pending')`, pid, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound
		}
		// If it was still waiting for its check, there is nothing left to check.
		return dropPendingCase(ctx, tx, v, pid, nil)
	})
	return err == nil, err
}

// visiblePost locks nothing; it confirms the viewer may see the post.
func (a *App) visiblePost(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, viewer, id uuid.UUID) (author uuid.UUID, err error) {
	err = q.QueryRow(ctx, `SELECT p.author_id FROM posts p JOIN profiles ap ON ap.user_id = p.author_id WHERE p.id = $2 AND `+postVisible, viewer, id).Scan(&author)
	if noRows(err) {
		err = errNotFound
	}
	return
}

func (a *App) SetLiked(ctx context.Context, postID string, liked bool) (*model.Post, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pid, err := parseID(postID)
	if err != nil {
		return nil, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		author, err := a.visiblePost(ctx, tx, v, pid)
		if err != nil {
			return err
		}
		if liked {
			tag, err := tx.Exec(ctx, `INSERT INTO post_reactions (post_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, pid, v)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE posts SET like_count = like_count + 1 WHERE id = $1`, pid); err != nil {
				return err
			}
			return notify(ctx, tx, author, v, "engagement", displayName(ctx, tx, v)+" liked your post", "/posts/"+pid.String(), "like:"+pid.String()+":"+v.String())
		}
		tag, err := tx.Exec(ctx, `DELETE FROM post_reactions WHERE post_id = $1 AND user_id = $2`, pid, v)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE posts SET like_count = like_count - 1 WHERE id = $1 AND like_count > 0`, pid)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.Post(ctx, postID)
}

func (a *App) Comments(ctx context.Context, postID string, p *model.PageInput) (*model.CommentPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pid, err := parseID(postID)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	postAuthor, err := a.visiblePost(ctx, a.DB, v, pid)
	if err != nil {
		return nil, err
	}
	cond, kargs := "TRUE", []any{}
	if pg.has { // ascending keyset (oldest first)
		cond, kargs = "(c.created_at, c.id) > ($3, $4)", []any{pg.t, pg.id}
	}
	rows, err := a.DB.Query(ctx, `
		SELECT c.id, c.parent_id, `+summaryCols+`, c.body, c.created_at, c.status
		FROM comments c JOIN profiles ap ON ap.user_id = c.author_id JOIN users u ON u.id = c.author_id
		WHERE c.post_id = $2 AND (c.status = 'published' OR (c.status = 'pending' AND c.author_id = $1)) AND u.account_status = 'active' AND `+notBlocked("c.author_id")+` AND `+cond+`
		ORDER BY c.created_at, c.id LIMIT `+itoa(pg.limit+1), append([]any{v, pid}, kargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &model.CommentPage{Items: []*model.Comment{}}
	var last time.Time
	var lastID uuid.UUID
	for rows.Next() {
		var c model.Comment
		var id, author uuid.UUID
		var parent, avatar *uuid.UUID
		var uname, name, headline, status string
		var verified bool
		var created time.Time
		if err := rows.Scan(&id, &parent, &author, &uname, &name, &headline, &avatar, &verified, &c.Body, &created, &status); err != nil {
			return nil, err
		}
		c.Pending = status == "pending"
		if len(out.Items) == pg.limit {
			out.NextCursor = cursor(last, lastID)
			break
		}
		c.ID, c.PostID, c.CreatedAt = id.String(), pid.String(), ts(created)
		if parent != nil {
			s := parent.String()
			c.ParentID = &s
		}
		c.Author = a.scanSummary(author, uname, name, headline, avatar, verified)
		c.CanDelete = author == v || postAuthor == v
		out.Items = append(out.Items, &c)
		last, lastID = created, id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var held []string
	for _, c := range out.Items {
		if c.Pending {
			held = append(held, c.ID)
		}
	}
	reasons, err := a.pendingReasons(ctx, held)
	if err != nil {
		return nil, err
	}
	for _, c := range out.Items {
		if c.Pending {
			reason := reasons[c.ID]
			if reason == "" {
				reason = holdMessage
			}
			c.PendingReason = &reason
		}
	}
	return out, nil
}

func (a *App) AddComment(ctx context.Context, postID string, body string, parentID *string) (*model.Comment, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked first; see moderation_ai.go. A comment the check set aside is
	// saved as pending, where only its author sees it, exactly as a post is (CreatePost).
	heldUnder, err := pendingCase(a.screenSubmission(ctx, v, "comment", submission{Op: "addComment", ID: postID, Body: body, ParentID: parentID}, body))
	if err != nil {
		return nil, err
	}
	pid, err := parseID(postID)
	if err != nil {
		return nil, invalid("postId", "That post isn't available.")
	}
	text, err := cleanText("text", body, 1, 1000)
	if err != nil {
		return nil, err
	}
	if err := a.rate(ctx, "comment:"+v.String(), 120, time.Hour); err != nil {
		return nil, err
	}
	id := uuid.New()
	if heldUnder != nil {
		if kept, ok := a.pendingOf(ctx, *heldUnder, "comments"); ok {
			return a.findComment(ctx, postID, kept) // the same text again: the comment it already has
		}
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		author, err := a.visiblePost(ctx, tx, v, pid)
		if err != nil {
			return err
		}
		var parent *uuid.UUID
		var parentAuthor uuid.UUID
		if parentID != nil {
			pp, err := parseID(*parentID)
			if err != nil {
				return errNotFound
			}
			if err := tx.QueryRow(ctx, `SELECT author_id FROM comments WHERE id = $1 AND post_id = $2 AND status = 'published'`, pp, pid).Scan(&parentAuthor); err != nil {
				return errNotFound
			}
			parent = &pp
		}
		if heldUnder != nil {
			// Nobody else can see it yet, so nobody is counted or told yet (releasePending).
			if _, err := tx.Exec(ctx, `INSERT INTO comments (id, post_id, author_id, parent_id, body, status) VALUES ($1,$2,$3,$4,$5,'pending')`, id, pid, v, parent, text); err != nil {
				return err
			}
			return keepPending(ctx, tx, *heldUnder, id)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO comments (id, post_id, author_id, parent_id, body) VALUES ($1,$2,$3,$4,$5)`, id, pid, v, parent, text); err != nil {
			return err
		}
		return commentPublished(ctx, tx, v, pid, id, author, parent, parentAuthor, text)
	})
	if err != nil {
		return nil, err
	}
	if heldUnder != nil {
		a.tellHeld(ctx, v, *heldUnder, "comment", "/posts/"+pid.String())
	}
	return a.findComment(ctx, postID, id)
}

// commentPublished does what follows from a comment becoming public: the post's count
// goes up, and the post's author, the author of the comment replied to and anyone
// mentioned are told.
func commentPublished(ctx context.Context, tx pgx.Tx, v, pid, id, postAuthor uuid.UUID, parent *uuid.UUID, parentAuthor uuid.UUID, text string) error {
	if _, err := tx.Exec(ctx, `UPDATE posts SET comment_count = comment_count + 1 WHERE id = $1`, pid); err != nil {
		return err
	}
	name := displayName(ctx, tx, v)
	if err := notify(ctx, tx, postAuthor, v, "engagement", name+" commented on your post", "/posts/"+pid.String(), "comment:"+id.String()); err != nil {
		return err
	}
	if parent != nil && parentAuthor != postAuthor {
		if err := notify(ctx, tx, parentAuthor, v, "engagement", name+" replied to your comment", "/posts/"+pid.String(), "reply:"+id.String()); err != nil {
			return err
		}
	}
	return notifyMentions(ctx, tx, v, text, pid, "comment")
}

// findComment returns one comment as its author sees it in the post's thread.
func (a *App) findComment(ctx context.Context, postID string, id uuid.UUID) (*model.Comment, error) {
	page, err := a.Comments(ctx, postID, &model.PageInput{First: ptr32(50)})
	if err != nil {
		return nil, err
	}
	for {
		for _, c := range page.Items {
			if c.ID == id.String() {
				return c, nil
			}
		}
		if page.NextCursor == nil {
			return nil, errNotFound
		}
		if page, err = a.Comments(ctx, postID, &model.PageInput{First: ptr32(50), After: page.NextCursor}); err != nil {
			return nil, err
		}
	}
}

func (a *App) DeleteComment(ctx context.Context, id string) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	cid, err := parseID(id)
	if err != nil {
		return false, err
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		// The author's own comment that is still waiting for its check: nothing was counted.
		if tag, err := tx.Exec(ctx, `UPDATE comments SET status = 'removed' WHERE id = $1 AND author_id = $2 AND status = 'pending'`, cid, v); err != nil {
			return err
		} else if tag.RowsAffected() > 0 {
			return dropPendingCase(ctx, tx, v, cid, nil)
		}
		var pid uuid.UUID
		err := tx.QueryRow(ctx, `UPDATE comments c SET status = 'removed' FROM posts p
			WHERE c.id = $1 AND p.id = c.post_id AND c.status = 'published' AND (c.author_id = $2 OR p.author_id = $2) RETURNING c.post_id`, cid, v).Scan(&pid)
		if noRows(err) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE posts SET comment_count = comment_count - 1 WHERE id = $1 AND comment_count > 0`, pid)
		return err
	})
	return err == nil, err
}

// ---------- saved items ----------

func (a *App) SetSaved(ctx context.Context, t model.SavedType, targetID string, saved bool) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	id, err := parseID(targetID)
	if err != nil {
		return false, err
	}
	typ := strings.ToLower(string(t))
	if saved {
		var visible bool
		switch t {
		case model.SavedTypePost:
			_, err = a.visiblePost(ctx, a.DB, v, id)
			visible = err == nil
		case model.SavedTypeStory:
			err = a.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM stories st WHERE st.id = $2 AND `+storyVisible+`)`, v, id).Scan(&visible)
		case model.SavedTypeMedia:
			err = a.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items m JOIN profiles ap ON ap.user_id = m.owner_id WHERE m.id = $2 AND `+mediaVisible+`)`, v, id).Scan(&visible)
		case model.SavedTypeOpportunity:
			err = a.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM opportunities o JOIN startups s ON s.id = o.startup_id WHERE o.id = $2 AND `+opportunityVisible+`)`, v, id).Scan(&visible)
		}
		if err != nil && err != errNotFound {
			return false, err
		}
		if !visible {
			return false, errNotFound
		}
		_, err = a.DB.Exec(ctx, `INSERT INTO saved_items (user_id, target_type, target_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, v, typ, id)
		return err == nil, err
	}
	_, err = a.DB.Exec(ctx, `DELETE FROM saved_items WHERE user_id = $1 AND target_type = $2 AND target_id = $3`, v, typ, id)
	return false, err
}

func (a *App) Saved(ctx context.Context, p *model.PageInput) (*model.SavedPage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	cond, kargs := pg.keyset("created_at", "target_id", 2)
	rows, err := a.DB.Query(ctx, `SELECT target_type, target_id, created_at FROM saved_items WHERE user_id = $1 AND `+cond+`
		ORDER BY created_at DESC, target_id DESC LIMIT `+itoa(pg.limit+1), append([]any{v}, kargs...)...)
	if err != nil {
		return nil, err
	}
	type ref struct {
		typ string
		id  uuid.UUID
		at  time.Time
	}
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.typ, &r.id, &r.at); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	out := &model.SavedPage{Items: []*model.SavedItem{}}
	if len(refs) > pg.limit {
		refs = refs[:pg.limit]
		out.NextCursor = cursor(refs[len(refs)-1].at, refs[len(refs)-1].id)
	}
	for _, r := range refs {
		it := &model.SavedItem{Type: model.SavedType(strings.ToUpper(r.typ)), SavedAt: ts(r.at)}
		switch r.typ {
		case "post":
			it.Post, _ = a.Post(ctx, r.id.String())
			if it.Post == nil {
				continue
			}
		case "story":
			it.Story, _ = a.Story(ctx, r.id.String())
			if it.Story == nil {
				continue
			}
		case "media":
			it.Media, _ = a.MediaItem(ctx, r.id.String())
			if it.Media == nil {
				continue
			}
		case "opportunity":
			it.Opportunity, _ = a.Opportunity(ctx, r.id.String())
			if it.Opportunity == nil {
				continue
			}
		}
		out.Items = append(out.Items, it) // items no longer visible are silently skipped
	}
	return out, nil
}
