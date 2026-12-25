// Package app implements every Beginity product domain behind the GraphQL
// API. Rules that apply everywhere:
//
//   - Every operation requires an authenticated, active account.
//   - Visibility is decided here, once, by shared SQL predicates (blocks,
//     connections, group membership, profile privacy, content status), and the
//     same predicates guard reads, writes, notifications and search.
//   - Objects the caller may not see are reported as "not found", so ids
//     cannot be probed.
//   - Media bytes never pass through this service: it registers media using
//     receipts signed by the media service and hands out scoped grants.
package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/beginity/backend/graph/model"
	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/identity"
	"github.com/beginity/backend/internal/push"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Limiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error)
}

type App struct {
	DB           *pgxpool.Pool
	Grants       *grant.Signer   // core → media grants
	Receipts     *grant.Verifier // media → core receipts
	MediaBaseURL string
	// PIIKey (32+ random bytes) encrypts personal data at rest, e.g. phone numbers.
	PIIKey  []byte
	Limiter Limiter
	Log     *slog.Logger
	Now     func() time.Time
	// SMS sends phone-verification codes. Nil means Twilio is not configured.
	SMS identity.Texter
	// Push delivers notification text through Firebase. Nil leaves them queued.
	Push push.Sender
	// Screener checks public text before it goes live. Nil turns the check off.
	Screener Screener
	// SecondScreener is a slower model that reasons before answering. It takes one more
	// look at text the Screener was unsure about, before a person has to. Nil: no second look.
	SecondScreener Screener
	// ScreenAllowsOnFailure publishes when the check itself fails (model server down).
	// The default, false, sets such text aside for staff instead.
	ScreenAllowsOnFailure bool
	// AdminEmails are the accounts named in ADMIN_EMAILS: they hold the admin role for as long
	// as they are listed, whatever is set in the app.
	AdminEmails []string
	// TopicsTTL is how long the trending-topics list is reused before it is counted again.
	// The list is the same for every member and is shown on every page, and counting it
	// reads a month of posts. Zero counts on every request (tests rely on that).
	TopicsTTL time.Duration

	topics struct {
		sync.Mutex
		at   time.Time
		list []*model.Topic
	}
}

type Error = identity.Error

var (
	errUnauthorized = identity.ErrUnauthorized
	errNotFound     = &Error{Kind: "notFound", Message: "That item doesn't exist or isn't available to you."}
	errForbidden    = &Error{Kind: "forbidden", Message: "You don't have permission to do that."}
)

func invalid(field, msg string) *Error {
	return &Error{Kind: "validation", Message: msg, FieldErrors: map[string]string{field: msg}}
}

func conflict(msg string) *Error { return &Error{Kind: "conflict", Message: msg} }

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func me(ctx context.Context) (uuid.UUID, error) {
	p, ok := identity.PrincipalFrom(ctx)
	if !ok {
		return uuid.Nil, errUnauthorized
	}
	return p.UserID, nil
}

func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, errNotFound
	}
	return id, nil
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := ts(*t)
	return &s
}

func (a *App) rate(ctx context.Context, key string, n int, window time.Duration) error {
	if a.Limiter == nil {
		return nil
	}
	ok, _, err := a.Limiter.Allow(ctx, key, n, window)
	if err != nil {
		return err
	}
	if !ok {
		return &Error{Kind: "rateLimited", Message: "You're doing that too often. Try again shortly."}
	}
	return nil
}

// ---------- text validation ----------

func cleanText(field, s string, min, max int) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	n := utf8.RuneCountInString(s)
	if n < min {
		if min <= 1 {
			return "", invalid(field, "This field is required.")
		}
		return "", invalid(field, fmt.Sprintf("Use at least %d characters.", min))
	}
	if n > max {
		return "", invalid(field, fmt.Sprintf("Use at most %d characters.", max))
	}
	return s, nil
}

func optText(field string, s *string, max int) (string, error) {
	if s == nil {
		return "", nil
	}
	return cleanText(field, *s, 0, max)
}

func cleanList(field string, in []string, maxItems, maxLen int) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		if utf8.RuneCountInString(v) > maxLen {
			return nil, invalid(field, fmt.Sprintf("Each item must be at most %d characters.", maxLen))
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	if len(out) > maxItems {
		return nil, invalid(field, fmt.Sprintf("Choose at most %d.", maxItems))
	}
	return out, nil
}

// ---------- pagination ----------

type page struct {
	limit int
	t     time.Time
	id    uuid.UUID
	has   bool
	off   int // offset cursors for ranked results
}

func parsePage(p *model.PageInput) (page, error) {
	pg := page{limit: 20}
	if p == nil {
		return pg, nil
	}
	if p.First != nil {
		if *p.First < 1 || *p.First > 50 {
			return pg, invalid("first", "Page size must be between 1 and 50.")
		}
		pg.limit = int(*p.First)
	}
	if p.After != nil && *p.After != "" {
		raw, err := base64.RawURLEncoding.DecodeString(*p.After)
		if err != nil {
			return pg, invalid("after", "Invalid cursor.")
		}
		parts := strings.Split(string(raw), "|")
		switch {
		case len(parts) == 2 && parts[0] == "o":
			n, err := strconv.Atoi(parts[1])
			if err != nil || n < 0 || n > 10000 {
				return pg, invalid("after", "Invalid cursor.")
			}
			pg.off = n
		case len(parts) == 2:
			ns, err1 := strconv.ParseInt(parts[0], 10, 64)
			id, err2 := uuid.Parse(parts[1])
			if err1 != nil || err2 != nil {
				return pg, invalid("after", "Invalid cursor.")
			}
			pg.t, pg.id, pg.has = time.Unix(0, ns), id, true
		default:
			return pg, invalid("after", "Invalid cursor.")
		}
	}
	return pg, nil
}

func cursor(t time.Time, id uuid.UUID) *string {
	s := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UnixNano(), 10) + "|" + id.String()))
	return &s
}

func offCursor(n int) *string {
	s := base64.RawURLEncoding.EncodeToString([]byte("o|" + strconv.Itoa(n)))
	return &s
}

// keyset returns the SQL condition and args for (time, id) descending pagination.
func (p page) keyset(timeCol, idCol string, argN int) (string, []any) {
	if !p.has {
		return "TRUE", nil
	}
	return fmt.Sprintf("(%s, %s) < ($%d, $%d)", timeCol, idCol, argN, argN+1), []any{p.t, p.id}
}

// ---------- shared visibility predicates (viewer is always $1) ----------

// notBlocked: neither user has blocked the other.
func notBlocked(other string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = $1 AND b.blocked_id = %[1]s) OR (b.blocker_id = %[1]s AND b.blocked_id = $1))`, other)
}

func connected(other string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = %[1]s) OR (cr.sender_id = %[1]s AND cr.recipient_id = $1)))`, other)
}

func groupMember(group string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM group_members gm WHERE gm.group_id = %s AND gm.user_id = $1 AND gm.status = 'active')`, group)
}

// activeUser: the account exists, is active and has a profile.
func activeUser(user string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM users u JOIN profiles pr ON pr.user_id = u.id WHERE u.id = %s AND u.account_status = 'active' AND u.deleted_at IS NULL)`, user)
}

// profileOpen: viewer may see the person's full profile and public content.
func profileOpen(user, visibilityCol string) string {
	return fmt.Sprintf(`(%[1]s = $1 OR %[2]s = 'public' OR (%[2]s = 'connections' AND %[3]s))`, user, visibilityCol, connected(user))
}

// postVisible: one rule for every place a post can surface. A pending post (set aside by
// the automatic check, see moderation_ai.go) exists for its author alone.
const postVisible = `((p.status = 'published' OR (p.status = 'pending' AND p.author_id = $1)) AND ` + `EXISTS (SELECT 1 FROM users au WHERE au.id = p.author_id AND au.account_status = 'active')` + ` AND (p.author_id = $1 OR (` + `NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = $1 AND b.blocked_id = p.author_id) OR (b.blocker_id = p.author_id AND b.blocked_id = $1))` + ` AND (
    (p.audience = 'public' AND (ap.profile_visibility = 'public' OR EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = p.author_id) OR (cr.sender_id = p.author_id AND cr.recipient_id = $1)))))
 OR (p.audience = 'connections' AND EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = p.author_id) OR (cr.sender_id = p.author_id AND cr.recipient_id = $1))))
 OR (p.audience = 'group' AND EXISTS (SELECT 1 FROM group_members gm JOIN groups g ON g.id = gm.group_id WHERE gm.group_id = p.group_id AND gm.user_id = $1 AND gm.status = 'active' AND g.status = 'active'))
))))`

// mediaVisible applies the mobile app's media audience model server-side.
const mediaVisible = `(m.status = 'published' AND m.kind IN ('short','video','podcast') AND EXISTS (SELECT 1 FROM users mu WHERE mu.id = m.owner_id AND mu.account_status = 'active') AND (m.owner_id = $1 OR (` + `NOT EXISTS (SELECT 1 FROM blocks b WHERE (b.blocker_id = $1 AND b.blocked_id = m.owner_id) OR (b.blocker_id = m.owner_id AND b.blocked_id = $1))` + ` AND (
    (m.visibility = 'public' AND (ap.profile_visibility = 'public' OR EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = m.owner_id) OR (cr.sender_id = m.owner_id AND cr.recipient_id = $1)))))
 OR (m.visibility = 'connections' AND EXISTS (SELECT 1 FROM connection_requests cr WHERE cr.status = 'accepted' AND ((cr.sender_id = $1 AND cr.recipient_id = m.owner_id) OR (cr.sender_id = m.owner_id AND cr.recipient_id = $1))))
 OR (m.visibility = 'groups' AND EXISTS (SELECT 1 FROM media_audience_groups mag JOIN group_members gm ON gm.group_id = mag.group_id AND gm.user_id = $1 AND gm.status = 'active' WHERE mag.media_id = m.id))
 OR (m.visibility = 'people' AND EXISTS (SELECT 1 FROM media_audience_people map WHERE map.media_id = m.id AND map.user_id = $1))
))))`

// ---------- images & grants ----------

// image builds a cacheable, token-gated image URL served by the media service.
func (a *App) image(mediaID *uuid.UUID, variant string) *model.Image {
	if mediaID == nil || a.Grants == nil {
		return nil
	}
	g, _, err := a.Grants.IssueWindowed(grant.Claims{Subject: mediaID.String(), Scope: grant.ScopePlay, AssetID: mediaID.String()}, 5*time.Minute)
	if err != nil {
		return nil
	}
	return &model.Image{URL: fmt.Sprintf("%s/v1/img/%s/%s?g=%s", a.MediaBaseURL, mediaID, variant, g)}
}

func (a *App) playGrant(viewer, mediaID uuid.UUID) string {
	g, _, err := a.Grants.Issue(grant.Claims{Subject: viewer.String(), Scope: grant.ScopePlay, AssetID: mediaID.String()}, 10*time.Minute)
	if err != nil {
		return ""
	}
	return g
}

// ---------- transactions & errors ----------

func (a *App) tx(ctx context.Context, f func(pgx.Tx) error) error {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func isUnique(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && (constraint == "" || pg.ConstraintName == constraint)
}

func isCheck(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "23514" || pg.Code == "23502")
}

func noRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func (a *App) audit(ctx context.Context, actor uuid.UUID, action, targetType, target, outcome string) {
	if _, err := a.DB.Exec(ctx, `INSERT INTO audit_events (actor_user_id, request_id, action, target_type, target_id, outcome) VALUES ($1,'-',$2,$3,$4,$5)`,
		actor, action, targetType, target, outcome); err != nil {
		a.Log.Warn("audit write failed", "action", action)
	}
}

// requireProfile: most social actions need a completed profile.
func (a *App) requireProfile(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, user uuid.UUID) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM profiles WHERE user_id = $1)`, user).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return &Error{Kind: "forbidden", Message: "Finish setting up your profile first."}
	}
	return nil
}
