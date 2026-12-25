package seed

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Loader struct {
	DB      *pgxpool.Pool
	MediaDB *pgxpool.Pool
	Log     *slog.Logger
	Pool    *Pool
	RNGSeed uint64
}

func (l *Loader) VerifyMedia(ctx context.Context) error {
	if l.Pool == nil {
		return fmt.Errorf("image pool is required")
	}
	if l.MediaDB == nil {
		return fmt.Errorf("media database URL missing: set MEDIA_DATABASE_URL so seed can confirm pool assets are ready")
	}
	ids := l.Pool.AllIDs()
	if len(ids) == 0 {
		return fmt.Errorf("image pool is empty")
	}
	rows, err := l.MediaDB.Query(ctx, `SELECT id FROM media.assets WHERE id = ANY($1) AND status = 'ready'`, ids)
	if err != nil {
		return fmt.Errorf("check media.assets: %w", err)
	}
	defer rows.Close()
	ready := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ready[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	missing := 0
	for _, id := range ids {
		if !ready[id] {
			missing++
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d image pool assets are missing or not ready in media.assets; wait for the image worker", missing)
	}
	return nil
}

func (l *Loader) Load(ctx context.Context, accounts []Account, founderID uuid.UUID) error {
	if l.Log == nil {
		l.Log = slog.Default()
	}
	conn, err := l.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	registered := map[uuid.UUID]bool{}
	if err := l.copyUsers(ctx, conn.Conn(), accounts); err != nil {
		return err
	}
	l.Log.Info("copied users", "count", len(accounts))
	if err := l.copyProfiles(ctx, conn.Conn(), accounts); err != nil {
		return err
	}
	if err := l.copySettings(ctx, conn.Conn(), accounts); err != nil {
		return err
	}
	if err := l.copyProfileMedia(ctx, conn.Conn(), accounts, registered); err != nil {
		return err
	}
	l.Log.Info("copied profiles")

	follows := BuildFollows(accounts, l.RNGSeed)
	if err := l.copyFollows(ctx, conn.Conn(), accounts, follows); err != nil {
		return err
	}
	if founderID != uuid.Nil {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if err := founderFollowers(ctx, tx, founderID, accounts, FollowFounder(len(accounts), l.RNGSeed)); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	l.Log.Info("copied follows", "count", len(follows))

	if err := l.copyPostsAndEngagement(ctx, conn.Conn(), accounts, registered, nil); err != nil {
		return err
	}
	if err := l.copyStartups(ctx, conn.Conn(), accounts, registered); err != nil {
		return err
	}
	if err := l.copyGroups(ctx, conn.Conn(), accounts); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, `
		UPDATE posts p SET
		  like_count = (SELECT count(*) FROM post_reactions r WHERE r.post_id = p.id),
		  comment_count = (SELECT count(*) FROM comments c WHERE c.post_id = p.id AND c.status = 'published')
		WHERE p.author_id IN (SELECT id FROM users WHERE email LIKE 'seed.%@beginity.invalid')`)
	return err
}

// Resume continues a partial seed after users, profiles, and follows are already
// present. Existing posts are left in place and the remaining posts, startups,
// and groups are written with the same deterministic generator.
func (l *Loader) Resume(ctx context.Context, accounts []Account, founderID uuid.UUID) error {
	if l.Log == nil {
		l.Log = slog.Default()
	}
	conn, err := l.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	registered, err := l.existingMediaIDs(ctx)
	if err != nil {
		return err
	}
	l.Log.Info("loading existing seed post sequences")
	existingSeqs, err := l.existingSeedPostSeqs(ctx)
	if err != nil {
		return err
	}
	l.Log.Info("resume state", "media_items", len(registered), "post_sequences", len(existingSeqs))
	dupes, err := l.duplicateSeedSequenceCount(ctx)
	if err != nil {
		return err
	}
	if dupes > 0 {
		return fmt.Errorf("refusing resume: %d duplicate seed posts share a generator sequence; clean duplicates first", dupes)
	}

	var followN int
	if err := l.DB.QueryRow(ctx, `SELECT count(*) FROM follows`).Scan(&followN); err != nil {
		return err
	}
	if followN == 0 {
		follows := BuildFollows(accounts, l.RNGSeed)
		if err := l.copyFollows(ctx, conn.Conn(), accounts, follows); err != nil {
			return err
		}
		if founderID != uuid.Nil {
			tx, err := conn.Begin(ctx)
			if err != nil {
				return err
			}
			if err := founderFollowers(ctx, tx, founderID, accounts, FollowFounder(len(accounts), l.RNGSeed)); err != nil {
				_ = tx.Rollback(ctx)
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
		}
		l.Log.Info("copied follows", "count", len(follows))
	}

	if err := l.copyPostsAndEngagement(ctx, conn.Conn(), accounts, registered, existingSeqs); err != nil {
		return err
	}
	var startupN, groupN int
	if err := l.DB.QueryRow(ctx, `SELECT count(*) FROM startups`).Scan(&startupN); err != nil {
		return err
	}
	if startupN == 0 {
		if err := l.copyStartups(ctx, conn.Conn(), accounts, registered); err != nil {
			return err
		}
	}
	if err := l.DB.QueryRow(ctx, `SELECT count(*) FROM groups`).Scan(&groupN); err != nil {
		return err
	}
	if groupN == 0 {
		if err := l.copyGroups(ctx, conn.Conn(), accounts); err != nil {
			return err
		}
	}
	_, err = conn.Exec(ctx, `
		UPDATE posts p SET
		  like_count = (SELECT count(*) FROM post_reactions r WHERE r.post_id = p.id),
		  comment_count = (SELECT count(*) FROM comments c WHERE c.post_id = p.id AND c.status = 'published')
		WHERE p.author_id IN (SELECT id FROM users WHERE email LIKE 'seed.%@beginity.invalid')`)
	return err
}

func (l *Loader) existingMediaIDs(ctx context.Context) (map[uuid.UUID]bool, error) {
	rows, err := l.DB.Query(ctx, `SELECT id FROM media_items`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (l *Loader) duplicateSeedSequenceCount(ctx context.Context) (int, error) {
	var extra int
	err := l.DB.QueryRow(ctx, `
		WITH seed_posts AS (
		  SELECT (('x' || right(replace(p.id::text, '-', ''), 8))::bit(32)::bigint - 1000000) AS seq
		  FROM posts p
		  JOIN users u ON u.id = p.author_id
		  WHERE u.email LIKE 'seed.%@beginity.invalid'
		)
		SELECT COALESCE(count(*) - count(DISTINCT seq), 0) FROM seed_posts`).Scan(&extra)
	return extra, err
}

func (l *Loader) existingSeedPostSeqs(ctx context.Context) (map[int]bool, error) {
	if path := strings.TrimSpace(os.Getenv("SEED_POST_IDS_FILE")); path != "" {
		ids, err := loadPostIDsFile(path)
		if err != nil {
			return nil, err
		}
		out := make(map[int]bool, len(ids))
		for id := range ids {
			seq := PostSeqFromID(id)
			if seq > 0 {
				out[seq] = true
			}
		}
		return out, nil
	}
	out := map[int]bool{}
	var after uuid.UUID
	for {
		var page []uuid.UUID
		var err error
		for attempt := 1; attempt <= 5; attempt++ {
			page, err = l.seedPostIDPage(ctx, after, 20000)
			if err == nil {
				break
			}
			if l.Log != nil {
				l.Log.Info("retry seed post id page", "attempt", attempt, "error", err.Error())
			}
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return out, nil
		}
		for _, id := range page {
			seq := PostSeqFromID(id)
			if seq > 0 {
				out[seq] = true
			}
		}
		after = page[len(page)-1]
		if l.Log != nil {
			l.Log.Info("loaded existing seed post sequences", "count", len(out))
		}
		if len(page) < 20000 {
			return out, nil
		}
	}
}

func loadPostIDsFile(path string) (map[uuid.UUID]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[uuid.UUID]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		id, err := uuid.Parse(line)
		if err != nil {
			return nil, fmt.Errorf("seed post id file: %w", err)
		}
		out[id] = true
	}
	return out, sc.Err()
}

func (l *Loader) seedPostIDPage(ctx context.Context, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	rows, err := l.DB.Query(ctx, `
		SELECT p.id FROM posts p
		WHERE p.author_id IN (SELECT id FROM users WHERE email LIKE 'seed.%@beginity.invalid')
		  AND p.id > $1
		ORDER BY p.id
		LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]uuid.UUID, 0, limit)
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (l *Loader) copyUsers(ctx context.Context, conn *pgx.Conn, accounts []Account) error {
	rows := make([][]any, len(accounts))
	for i, a := range accounts {
		rows[i] = []any{a.ID, a.Email, a.CreatedAt, "active", a.CreatedAt, a.CreatedAt}
	}
	_, err := conn.CopyFrom(ctx, pgx.Identifier{"users"},
		[]string{"id", "email", "email_verified_at", "account_status", "created_at", "updated_at"},
		pgx.CopyFromRows(rows))
	return err
}

func (l *Loader) copyProfiles(ctx context.Context, conn *pgx.Conn, accounts []Account) error {
	const batch = 2000
	for start := 0; start < len(accounts); start += batch {
		end := start + batch
		if end > len(accounts) {
			end = len(accounts)
		}
		rows := make([][]any, 0, end-start)
		for _, a := range accounts[start:end] {
			var avatar, banner any
			if a.AvatarID != uuid.Nil {
				avatar = a.AvatarID
			}
			if a.BannerID != uuid.Nil {
				banner = a.BannerID
			}
			rows = append(rows, []any{
				a.ID, a.Username, a.DisplayName, a.Headline, a.Bio, a.Location, a.MemberType,
				a.Goals, a.Skills, a.Interests, a.Experience, avatar, banner,
				false, 20, a.CreatedAt, a.CreatedAt, a.CreatedAt,
			})
		}
		_, err := conn.CopyFrom(ctx, pgx.Identifier{"profiles"}, []string{
			"user_id", "username", "display_name", "headline", "biography", "location_label", "member_type",
			"goals", "skills", "interests", "experience", "avatar_media_id", "banner_media_id",
			"verified", "onboarding_step", "onboarding_completed_at", "created_at", "updated_at",
		}, pgx.CopyFromRows(rows))
		if err != nil {
			return fmt.Errorf("copy profiles: %w", err)
		}
	}
	return nil
}

func (l *Loader) copySettings(ctx context.Context, conn *pgx.Conn, accounts []Account) error {
	rows := make([][]any, len(accounts))
	for i, a := range accounts {
		investing := a.MemberType == "Investor"
		rows[i] = []any{a.ID, investing}
	}
	_, err := conn.CopyFrom(ctx, pgx.Identifier{"user_settings"}, []string{"user_id", "open_to_investing"}, pgx.CopyFromRows(rows))
	return err
}

func (l *Loader) copyProfileMedia(ctx context.Context, conn *pgx.Conn, accounts []Account, registered map[uuid.UUID]bool) error {
	var rows [][]any
	add := func(id uuid.UUID, owner uuid.UUID, kind string, at time.Time) {
		if id == uuid.Nil || registered[id] {
			return
		}
		registered[id] = true
		rows = append(rows, []any{id, owner, kind, "public", "published", at})
	}
	for _, a := range accounts {
		add(a.AvatarID, a.ID, "avatar", a.CreatedAt)
		add(a.BannerID, a.ID, "banner", a.CreatedAt)
	}
	if len(rows) == 0 {
		return nil
	}
	_, err := conn.CopyFrom(ctx, pgx.Identifier{"media_items"},
		[]string{"id", "owner_id", "kind", "visibility", "status", "created_at"},
		pgx.CopyFromRows(rows))
	return err
}

func (l *Loader) copyFollows(ctx context.Context, conn *pgx.Conn, accounts []Account, edges []FollowEdge) error {
	const batch = 20_000
	now := time.Now().UTC()
	for start := 0; start < len(edges); start += batch {
		end := start + batch
		if end > len(edges) {
			end = len(edges)
		}
		rows := make([][]any, 0, end-start)
		for _, e := range edges[start:end] {
			rows = append(rows, []any{accounts[e.Follower].ID, accounts[e.Followee].ID, now})
		}
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"follows"}, []string{"follower_id", "followee_id", "created_at"}, pgx.CopyFromRows(rows)); err != nil {
			return fmt.Errorf("copy follows: %w", err)
		}
	}
	return nil
}

type pendingPost struct {
	Seq       int
	ID        uuid.UUID
	Author    int
	Body      string
	Topic     string
	MediaID   *uuid.UUID
	CreatedAt time.Time
	LikeN     int
	CommentN  int
}

func (l *Loader) copyPostsAndEngagement(ctx context.Context, conn *pgx.Conn, accounts []Account, registered map[uuid.UUID]bool, existingSeqs map[int]bool) error {
	g := newRNG(l.RNGSeed + 21)
	idg := newRNG(l.RNGSeed + 22)
	var postPick *WindowPicker
	if l.Pool != nil && len(l.Pool.Posts) > 0 {
		postPick = NewWindowPicker(l.Pool.Posts, PostImageWindow)
	}

	const flushAt = 3000
	batch := make([]pendingPost, 0, flushAt)
	mediaRows := make([][]any, 0, 256)
	total := 0
	skipped := 0

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		skip := make([]bool, len(batch))
		newPosts := make([]pendingPost, 0, len(batch))
		for i, p := range batch {
			if existingSeqs[p.Seq] {
				skip[i] = true
				skipped++
				continue
			}
			newPosts = append(newPosts, p)
			if p.MediaID != nil && !registered[*p.MediaID] {
				registered[*p.MediaID] = true
				mediaRows = append(mediaRows, []any{*p.MediaID, accounts[p.Author].ID, "image", "public", "published", p.CreatedAt})
			}
		}
		if len(mediaRows) > 0 {
			if _, err := conn.CopyFrom(ctx, pgx.Identifier{"media_items"},
				[]string{"id", "owner_id", "kind", "visibility", "status", "created_at"},
				pgx.CopyFromRows(mediaRows)); err != nil {
				return fmt.Errorf("copy post media: %w", err)
			}
			mediaRows = mediaRows[:0]
		}
		if len(newPosts) > 0 {
			rows := make([][]any, len(newPosts))
			for i, p := range newPosts {
				var media any
				if p.MediaID != nil {
					media = *p.MediaID
				}
				rows[i] = []any{p.ID, accounts[p.Author].ID, p.Body, p.Topic, media, "public", "published", p.LikeN, p.CommentN, p.CreatedAt}
			}
			if _, err := conn.CopyFrom(ctx, pgx.Identifier{"posts"},
				[]string{"id", "author_id", "body", "topic", "media_id", "audience", "status", "like_count", "comment_count", "created_at"},
				pgx.CopyFromRows(rows)); err != nil {
				return fmt.Errorf("copy posts: %w", err)
			}
		}
		// Consume like/comment RNG for every generated post in this first-load
		// flush window so holes in the existing sequence set cannot desync later IDs.
		if err := l.copyOrDrainLikesComments(ctx, conn, accounts, batch, skip, g, idg); err != nil {
			return err
		}
		for _, p := range newPosts {
			if existingSeqs != nil {
				existingSeqs[p.Seq] = true
			}
		}
		total += len(newPosts)
		if skipped > 0 && skipped%20000 < flushAt {
			if _, err := conn.Exec(ctx, `SELECT 1`); err != nil {
				return fmt.Errorf("resume keepalive: %w", err)
			}
			l.Log.Info("skipped existing post sequences", "count", skipped)
		}
		if total > 0 && total%30000 < flushAt {
			l.Log.Info("copied posts", "count", total)
		}
		batch = batch[:0]
		return nil
	}

	seq := 0
	for i, a := range accounts {
		for p := 0; p < a.PostCount; p++ {
			seq++
			topic := pickTopic(g)
			long := g.chance(45)
			body := postBody(g, a, topic, long)
			created := a.CreatedAt.Add(time.Duration(p+1) * time.Duration(g.between(3, 36)) * time.Hour)
			pp := pendingPost{
				Seq:       seq,
				ID:        uuidFrom(idg, seq+1_000_000),
				Author:    i,
				Body:      body,
				Topic:     topic,
				CreatedAt: created,
			}
			wantMedia := postPick != nil && g.chance(4)
			var mediaID uuid.UUID
			if wantMedia {
				mediaID = postPick.Next()
				pp.MediaID = &mediaID
			}
			if g.chance(35) {
				pp.LikeN = g.between(1, 12)
			}
			if g.chance(18) {
				pp.CommentN = g.between(1, 4)
			}
			batch = append(batch, pp)
			if len(batch) >= flushAt {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	return flush()
}

func drainLikesCommentsRNG(accounts []Account, posts []pendingPost, g, idg *rng) {
	n := len(accounts)
	seq := 0
	for _, p := range posts {
		used := map[int]bool{p.Author: true}
		for k := 0; k < p.LikeN; k++ {
			u := g.intn(n)
			if used[u] {
				continue
			}
			used[u] = true
		}
		for k := 0; k < p.CommentN; k++ {
			u := g.intn(n)
			if u == p.Author {
				u = (u + 1) % n
			}
			seq++
			_ = uuidFrom(idg, seq+5_000_000)
			_ = commentBody(g, p.Topic)
		}
	}
}

func (l *Loader) copyLikesComments(ctx context.Context, conn *pgx.Conn, accounts []Account, posts []pendingPost, g, idg *rng) error {
	return l.copyOrDrainLikesComments(ctx, conn, accounts, posts, nil, g, idg)
}

func (l *Loader) copyOrDrainLikesComments(ctx context.Context, conn *pgx.Conn, accounts []Account, posts []pendingPost, skip []bool, g, idg *rng) error {
	n := len(accounts)
	var likes [][]any
	var comments [][]any
	seq := 0
	for i, p := range posts {
		drain := skip != nil && skip[i]
		used := map[int]bool{p.Author: true}
		for k := 0; k < p.LikeN; k++ {
			u := g.intn(n)
			if used[u] {
				continue
			}
			used[u] = true
			if !drain {
				likes = append(likes, []any{p.ID, accounts[u].ID, p.CreatedAt.Add(time.Duration(k+1) * time.Minute)})
			}
		}
		for k := 0; k < p.CommentN; k++ {
			u := g.intn(n)
			if u == p.Author {
				u = (u + 1) % n
			}
			seq++
			id := uuidFrom(idg, seq+5_000_000)
			body := commentBody(g, p.Topic)
			if !drain {
				comments = append(comments, []any{
					id, p.ID, accounts[u].ID, body, "published",
					p.CreatedAt.Add(time.Duration(k+2) * time.Minute),
				})
			}
		}
	}
	if len(likes) > 0 {
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"post_reactions"}, []string{"post_id", "user_id", "created_at"}, pgx.CopyFromRows(likes)); err != nil {
			return fmt.Errorf("copy likes: %w", err)
		}
	}
	if len(comments) > 0 {
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"comments"}, []string{"id", "post_id", "author_id", "body", "status", "created_at"}, pgx.CopyFromRows(comments)); err != nil {
			return fmt.Errorf("copy comments: %w", err)
		}
	}
	return nil
}

func (l *Loader) copyStartups(ctx context.Context, conn *pgx.Conn, accounts []Account, registered map[uuid.UUID]bool) error {
	g := newRNG(l.RNGSeed + 31)
	idg := newRNG(l.RNGSeed + 32)
	var logos, covers *WindowPicker
	if l.Pool != nil && len(l.Pool.Logos) > 0 {
		logos = NewWindowPicker(l.Pool.Logos, LogoWindow)
	}
	if l.Pool != nil && len(l.Pool.Covers) > 0 {
		covers = NewWindowPicker(l.Pool.Covers, LogoWindow)
	}
	var startups, members, follows, media [][]any
	usedSlug := map[string]bool{}
	seq := 0
	for i, a := range accounts {
		if a.MemberType != "Founder" && a.MemberType != "Aspiring Founder" {
			continue
		}
		if !g.chance(12) {
			continue
		}
		seq++
		id := uuidFrom(idg, seq+9_000_000)
		slug := slugify(a.Company)
		if usedSlug[slug] || len(slug) < 3 {
			slug = slugify(fmt.Sprintf("%s-%d", a.Username, seq))
		}
		usedSlug[slug] = true
		stage := stages[g.intn(len(stages))]
		inds := []string{industryFor(a.Domain)}
		if g.chance(40) {
			inds = appendUnique(inds, industryFor(domains[g.intn(len(domains))]))
		}
		var logo, cover any
		if logos != nil {
			lid := logos.Next()
			logo = lid
			if !registered[lid] {
				registered[lid] = true
				media = append(media, []any{lid, a.ID, "image", "public", "published", a.CreatedAt})
			}
		}
		if covers != nil {
			cid := covers.Next()
			cover = cid
			if !registered[cid] {
				registered[cid] = true
				media = append(media, []any{cid, a.ID, "banner", "public", "published", a.CreatedAt})
			}
		}
		team := g.between(2, 8)
		startups = append(startups, []any{
			id, slug, clip(a.Company, 60), clip(a.Domain+" for operators who need a shorter path to the first customer", 120),
			clip(a.Bio, 4000), stage, a.Location, team, inds, "", logo, cover, "published", a.ID, a.CreatedAt, a.CreatedAt,
		})
		members = append(members, []any{id, a.ID, "founder", "Founder", a.CreatedAt})
		added := 1
		for added < team && added < 6 {
			j := g.intn(len(accounts))
			if j == i {
				continue
			}
			members = append(members, []any{id, accounts[j].ID, "member", teamTitles[g.intn(len(teamTitles))], a.CreatedAt})
			added++
		}
		for f := 0; f < g.between(3, 20); f++ {
			follows = append(follows, []any{id, accounts[g.intn(len(accounts))].ID, a.CreatedAt})
		}
	}
	if len(media) > 0 {
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"media_items"},
			[]string{"id", "owner_id", "kind", "visibility", "status", "created_at"},
			pgx.CopyFromRows(media)); err != nil {
			return fmt.Errorf("copy startup media: %w", err)
		}
	}
	if len(startups) == 0 {
		return nil
	}
	if _, err := conn.CopyFrom(ctx, pgx.Identifier{"startups"}, []string{
		"id", "slug", "name", "tagline", "description", "stage", "location", "team_size", "industries", "website",
		"logo_media_id", "cover_media_id", "status", "created_by", "created_at", "updated_at",
	}, pgx.CopyFromRows(startups)); err != nil {
		return fmt.Errorf("copy startups: %w", err)
	}
	if _, err := conn.CopyFrom(ctx, pgx.Identifier{"startup_members"}, []string{"startup_id", "user_id", "role", "title", "added_at"}, pgx.CopyFromRows(dedupeMembers(members))); err != nil {
		return fmt.Errorf("copy startup members: %w", err)
	}
	if len(follows) > 0 {
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"startup_follows"}, []string{"startup_id", "user_id", "created_at"}, pgx.CopyFromRows(dedupeStartupFollows(follows))); err != nil {
			return fmt.Errorf("copy startup follows: %w", err)
		}
	}
	// Keep follower_count aligned with inserted follows.
	_, err := conn.Exec(ctx, `UPDATE startups s SET follower_count = (SELECT count(*) FROM startup_follows f WHERE f.startup_id = s.id) WHERE s.created_by IN (SELECT id FROM users WHERE email LIKE 'seed.%@beginity.invalid')`)
	return err
}

func industryFor(domain string) string {
	switch domain {
	case "Marketplaces":
		return "Marketplace"
	case "E-commerce":
		return "E-commerce"
	default:
		for _, ind := range industries {
			if ind == domain {
				return ind
			}
		}
		return "SaaS"
	}
}

func dedupeMembers(rows [][]any) [][]any {
	seen := map[string]bool{}
	var out [][]any
	for _, r := range rows {
		k := fmt.Sprintf("%v:%v", r[0], r[1])
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

func dedupeStartupFollows(rows [][]any) [][]any {
	return dedupeMembers(rows)
}

func (l *Loader) copyGroups(ctx context.Context, conn *pgx.Conn, accounts []Account) error {
	if len(accounts) == 0 {
		return nil
	}
	g := newRNG(l.RNGSeed + 41)
	idg := newRNG(l.RNGSeed + 42)
	names := []string{
		"AI founders", "SaaS operators", "Seed fundraising", "Hiring loops", "Climate builders",
		"Developer tools", "Fintech notes", "Launch week", "India founders", "Europe operators",
	}
	var groups, members [][]any
	for i, name := range names {
		id := uuidFrom(idg, i+11_000_000)
		owner := accounts[g.intn(len(accounts))]
		groups = append(groups, []any{id, name, "Operators sharing notes on " + name + ".", "open", owner.ID, "active", 0, owner.CreatedAt})
		members = append(members, []any{id, owner.ID, "owner", "active", owner.CreatedAt})
		want := 40
		if want > len(accounts)-1 {
			want = len(accounts) - 1
		}
		seen := map[uuid.UUID]bool{owner.ID: true}
		for len(seen) < want+1 {
			u := accounts[g.intn(len(accounts))]
			if seen[u.ID] {
				continue
			}
			seen[u.ID] = true
			members = append(members, []any{id, u.ID, "member", "active", u.CreatedAt})
		}
	}
	if _, err := conn.CopyFrom(ctx, pgx.Identifier{"groups"},
		[]string{"id", "name", "description", "access", "created_by", "status", "member_count", "created_at"},
		pgx.CopyFromRows(groups)); err != nil {
		return fmt.Errorf("copy groups: %w", err)
	}
	_, err := conn.CopyFrom(ctx, pgx.Identifier{"group_members"},
		[]string{"group_id", "user_id", "role", "status", "joined_at"},
		pgx.CopyFromRows(members))
	return err
}
