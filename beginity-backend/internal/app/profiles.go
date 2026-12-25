package app

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/beginity/backend/internal/grant"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	usernameRe  = regexp.MustCompile(`^[a-z0-9_]{3,20}$`)
	memberTypes = map[string]bool{"Founder": true, "Aspiring Founder": true, "Investor": true, "Builder": true, "Creator": true, "Executive": true, "Other": true}
	// reserved names speak for the platform (@beginity, a "support" startup page). They are
	// kept for the admins who run it; nobody else can take them.
	reserved = map[string]bool{"admin": true, "support": true, "beginity": true, "settings": true, "api": true, "help": true, "moderator": true, "system": true}
	// routeWords are addresses the apps use for their own pages (/startups/new, /profile/edit).
	// A profile or startup page with one of these names could never be opened, so nobody gets them.
	routeWords = map[string]bool{"new": true, "edit": true}
)

// nameUnavailable says why `name` cannot be used as a username or page address by `v`, or ""
// when it can. `current` is the name they already hold, which they always keep.
func (a *App) nameUnavailable(ctx context.Context, v uuid.UUID, name, current, what string) (string, error) {
	switch {
	case name == current && current != "":
		return "", nil
	case routeWords[name]:
		return "That " + what + " is used by Beginity itself. Choose another.", nil
	case !reserved[name]:
		return "", nil
	}
	if err := a.requireAdmin(ctx, v); errors.Is(err, errForbidden) || noRows(err) {
		return "That " + what + " is reserved. Choose another.", nil
	} else if err != nil {
		return "", err
	}
	return "", nil
}

// summaryCols selects a ProfileSummary for alias `ap` (profiles).
const summaryCols = `ap.user_id, ap.username, ap.display_name, ap.headline, ap.avatar_media_id, ap.verified`

func (a *App) scanSummary(id uuid.UUID, username, name, headline string, avatar *uuid.UUID, verified bool) *model.ProfileSummary {
	return &model.ProfileSummary{ID: id.String(), Username: username, Name: name, Headline: headline, Avatar: a.image(avatar, "s128"), Verified: verified}
}

// profileQuery returns full profiles with relationship and privacy applied.
// Viewer is $1. Hidden counts are returned as NULL.
const profileSelect = `
SELECT pr.user_id, pr.username, pr.display_name, pr.headline, pr.biography, pr.location_label, pr.member_type,
       pr.goals, pr.skills, pr.interests, pr.experience, pr.avatar_media_id, pr.banner_media_id, pr.verified,
       pr.onboarding_step, pr.onboarding_completed_at IS NOT NULL, pr.created_at,
       pr.profile_visibility, pr.followers_visible,
       CASE WHEN pr.user_id = $1 THEN pr.phone_e164_ciphertext END, CASE WHEN pr.user_id = $1 THEN pr.phone_country END,
       CASE WHEN pr.user_id = $1 THEN pr.phone_verified_at IS NOT NULL ELSE false END,
       (SELECT count(*) FROM follows f WHERE f.followee_id = pr.user_id),
       (SELECT count(*) FROM follows f WHERE f.follower_id = pr.user_id),
       (SELECT count(*) FROM connection_requests c WHERE c.status = 'accepted' AND (c.sender_id = pr.user_id OR c.recipient_id = pr.user_id)),
       EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = $1 AND f.followee_id = pr.user_id),
       EXISTS (SELECT 1 FROM follows f WHERE f.follower_id = pr.user_id AND f.followee_id = $1),
       COALESCE((SELECT CASE WHEN c.status = 'accepted' THEN 'CONNECTED' WHEN c.sender_id = $1 THEN 'REQUESTED' ELSE 'INCOMING' END
                 FROM connection_requests c WHERE c.status IN ('pending','accepted')
                   AND ((c.sender_id = $1 AND c.recipient_id = pr.user_id) OR (c.sender_id = pr.user_id AND c.recipient_id = $1)) LIMIT 1), 'NONE'),
       EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = $1 AND b.blocked_id = pr.user_id)
FROM profiles pr JOIN users u ON u.id = pr.user_id
WHERE u.account_status = 'active' AND u.deleted_at IS NULL`

func (a *App) scanProfiles(ctx context.Context, viewer uuid.UUID, rows pgx.Rows) ([]*model.Profile, error) {
	defer rows.Close()
	var out []*model.Profile
	var ids []uuid.UUID
	for rows.Next() {
		var p model.Profile
		var id uuid.UUID
		var avatar, banner *uuid.UUID
		var created time.Time
		var vis string
		var followersVisible bool
		var followers, following, conns int32
		var conn string
		var blocked, iFollow, followsMe bool
		var phoneCipher []byte
		var phoneCountry *string
		var phoneVerified bool
		if err := rows.Scan(&id, &p.Username, &p.Name, &p.Headline, &p.Bio, &p.Location, &p.MemberType, &p.Goals, &p.Skills, &p.Interests,
			&p.Experience, &avatar, &banner, &p.Verified, &p.OnboardingStep, &p.OnboardingCompleted, &created, &vis, &followersVisible,
			&phoneCipher, &phoneCountry, &phoneVerified,
			&followers, &following, &conns, &iFollow, &followsMe, &conn, &blocked); err != nil {
			return nil, err
		}
		// The query only selects the ciphertext for the viewer's own row.
		if id == viewer && len(phoneCipher) > 0 {
			phone, err := a.openPhone(id, phoneCipher)
			if err != nil {
				// Never fail a profile read over an unreadable number (e.g. a rotated
				// key); the owner sees no number and can enter it again.
				a.Log.Error("phone number could not be decrypted", "user_id", id.String())
			} else {
				p.Phone, p.PhoneCountry = &phone, phoneCountry
				p.PhoneVerified = phoneVerified
			}
		}
		p.ID, p.CreatedAt = id.String(), ts(created)
		p.Avatar, p.Banner = a.image(avatar, "s512"), a.image(banner, "w1600")
		p.ConnectionCount = conns
		self := id == viewer
		if self || followersVisible {
			p.FollowerCount, p.FollowingCount = &followers, &following
		}
		p.Relationship = &model.Relationship{IsSelf: self, Following: iFollow, FollowsYou: followsMe, Connection: model.ConnectionState(conn), Blocked: blocked}
		if self {
			p.Relationship.Connection = model.ConnectionStateSelf
		}
		out = append(out, &p)
		ids = append(ids, id)
		// Private profiles: non-connections see only the public summary.
		if !self && vis != "public" && conn != "CONNECTED" {
			p.Bio, p.Experience, p.Location = "", "", ""
			p.Goals, p.Skills, p.Interests = []string{}, []string{}, []string{}
			p.FollowerCount, p.FollowingCount = nil, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	// startups in one round trip
	srows, err := a.DB.Query(ctx, `SELECT sm.user_id, s.id, s.slug, s.name, s.tagline, s.logo_media_id, s.verified
		FROM startup_members sm JOIN startups s ON s.id = sm.startup_id
		WHERE sm.user_id = ANY($2) AND (s.status = 'published' OR sm.user_id = $1) ORDER BY s.created_at`, viewer, ids)
	if err != nil {
		return nil, err
	}
	starts := map[uuid.UUID][]*model.StartupSummary{}
	for srows.Next() {
		var uid, sid uuid.UUID
		var s model.StartupSummary
		var logo *uuid.UUID
		if err := srows.Scan(&uid, &sid, &s.Slug, &s.Name, &s.Tagline, &logo, &s.Verified); err != nil {
			srows.Close()
			return nil, err
		}
		s.ID, s.Logo = sid.String(), a.image(logo, "s128")
		starts[uid] = append(starts[uid], &s)
	}
	srows.Close()
	for i, p := range out {
		p.Startups = starts[ids[i]]
		if p.Startups == nil {
			p.Startups = []*model.StartupSummary{}
		}
	}
	return out, nil
}

// visibleUser: the viewer may interact with this user at all.
const visibleUser = ` AND NOT EXISTS (SELECT 1 FROM blocks b WHERE b.blocker_id = pr.user_id AND b.blocked_id = $1)`

func (a *App) profileWhere(ctx context.Context, viewer uuid.UUID, where string, args ...any) (*model.Profile, error) {
	rows, err := a.DB.Query(ctx, profileSelect+visibleUser+" AND "+where, append([]any{viewer}, args...)...)
	if err != nil {
		return nil, err
	}
	ps, err := a.scanProfiles(ctx, viewer, rows)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	return ps[0], nil
}

func (a *App) Profile(ctx context.Context, username string) (*model.Profile, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	return a.profileWhere(ctx, v, "lower(pr.username) = lower($2)", strings.TrimPrefix(username, "@"))
}

func (a *App) MyProfile(ctx context.Context) (*model.Profile, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	return a.profileWhere(ctx, v, "pr.user_id = $2", v)
}

func (a *App) profileByID(ctx context.Context, viewer, id uuid.UUID) (*model.Profile, error) {
	return a.profileWhere(ctx, viewer, "pr.user_id = $2", id)
}

func (a *App) UpsertProfile(ctx context.Context, in model.ProfileInput) (*model.Profile, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	// Public text is checked before anything is saved; see moderation_ai.go.
	if err := a.screenSubmission(ctx, v, "profile", held("upsertProfile", "", in), in.Name, in.Headline, in.Bio, in.Experience); err != nil {
		return nil, err
	}
	username := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(in.Username, "@")))
	if !usernameRe.MatchString(username) {
		return nil, invalid("username", "Use 3–20 lowercase letters, numbers or underscores.")
	}
	var holds string
	if err := a.DB.QueryRow(ctx, `SELECT username FROM profiles WHERE user_id = $1`, v).Scan(&holds); err != nil && !noRows(err) {
		return nil, err
	}
	if why, err := a.nameUnavailable(ctx, v, username, strings.ToLower(holds), "username"); err != nil {
		return nil, err
	} else if why != "" {
		return nil, invalid("username", why)
	}
	name, err := cleanText("name", in.Name, 2, 60)
	if err != nil {
		return nil, err
	}
	headline, err := optText("headline", in.Headline, 100)
	if err != nil {
		return nil, err
	}
	bio, err := optText("bio", in.Bio, 2000)
	if err != nil {
		return nil, err
	}
	loc, err := optText("location", in.Location, 120)
	if err != nil {
		return nil, err
	}
	exp, err := optText("experience", in.Experience, 2000)
	if err != nil {
		return nil, err
	}
	mt := "Founder"
	if in.MemberType != nil {
		if !memberTypes[*in.MemberType] {
			return nil, invalid("memberType", "Choose one of the listed roles.")
		}
		mt = *in.MemberType
	}
	goals, err := cleanList("goals", in.Goals, 10, 60)
	if err != nil {
		return nil, err
	}
	skills, err := cleanList("skills", in.Skills, 20, 40)
	if err != nil {
		return nil, err
	}
	interests, err := cleanList("interests", in.Interests, 20, 40)
	if err != nil {
		return nil, err
	}
	// Phone: nil keeps what is stored, "" removes it, anything else replaces it.
	var phoneCipher, phoneLookup []byte
	var phoneCountry *string
	setPhone, clearPhone := false, false
	if in.Phone != nil {
		e164, err := normalizePhone(*in.Phone)
		if err != nil {
			return nil, err
		}
		if e164 == "" {
			clearPhone = true
		} else {
			if phoneCountry, err = normalizePhoneCountry(in.PhoneCountry); err != nil {
				return nil, err
			}
			if phoneCipher, phoneLookup, err = a.sealPhone(v, e164); err != nil {
				return nil, err
			}
			setPhone = true
		}
	}
	err = a.tx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO profiles (user_id, username, display_name, headline, biography, location_label, member_type, goals, skills, interests, experience)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (user_id) DO UPDATE SET username = EXCLUDED.username, display_name = EXCLUDED.display_name,
			  headline = EXCLUDED.headline, biography = EXCLUDED.biography, location_label = EXCLUDED.location_label,
			  member_type = EXCLUDED.member_type, goals = EXCLUDED.goals, skills = EXCLUDED.skills,
			  interests = EXCLUDED.interests, experience = EXCLUDED.experience, updated_at = now()`,
			v, username, name, headline, bio, loc, mt, goals, skills, interests, exp)
		if isUnique(err, "profiles_username_lower_uq") {
			return invalid("username", "That username is taken.")
		}
		if err != nil {
			return err
		}
		switch {
		case clearPhone:
			_, err = tx.Exec(ctx, `UPDATE profiles SET phone_e164_ciphertext = NULL, phone_lookup_hash = NULL, phone_verified_at = NULL, phone_country = NULL WHERE user_id = $1`, v)
		case setPhone:
			// A changed number is no longer verified; re-saving the same number keeps its verification.
			_, err = tx.Exec(ctx, `UPDATE profiles SET phone_e164_ciphertext = $2,
				phone_verified_at = CASE WHEN phone_lookup_hash = $3 THEN phone_verified_at END,
				phone_lookup_hash = $3, phone_country = $4 WHERE user_id = $1`, v, phoneCipher, phoneLookup, phoneCountry)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO user_settings (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, v)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a.profileByID(ctx, v, v)
}

func (a *App) SaveOnboardingProgress(ctx context.Context, step int32) (bool, error) {
	v, err := me(ctx)
	if err != nil {
		return false, err
	}
	if step < 0 || step > 20 {
		return false, invalid("step", "Invalid step.")
	}
	tag, err := a.DB.Exec(ctx, `UPDATE profiles SET onboarding_step = GREATEST(onboarding_step, $2) WHERE user_id = $1`, v, step)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, &Error{Kind: "forbidden", Message: "Create your profile first."}
	}
	return true, nil
}

func (a *App) CompleteOnboarding(ctx context.Context) (*model.Profile, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	tag, err := a.DB.Exec(ctx, `UPDATE profiles SET onboarding_completed_at = COALESCE(onboarding_completed_at, now()) WHERE user_id = $1`, v)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, &Error{Kind: "forbidden", Message: "Create your profile first."}
	}
	return a.profileByID(ctx, v, v)
}

// verifyReceipt checks a media receipt and that it belongs to the caller.
func (a *App) verifyReceipt(ctx context.Context, viewer uuid.UUID, receipt string, kinds ...string) (grant.Claims, error) {
	c, err := a.Receipts.Verify(receipt)
	// A receipt lasts ten minutes; a staff decision can take days. When the server itself is
	// carrying out an approved case, the receipt kept with it is still proof of who uploaded
	// what, so only its age is forgiven. Nothing a client sends can set this.
	if errors.Is(err, grant.ErrExpired) && replaying(ctx) {
		c, err = a.Receipts.VerifyExpired(receipt)
	}
	if err != nil || c.Scope != grant.ScopeReceipt {
		return c, invalid("receipt", "That upload can't be used. Upload the file again.")
	}
	if c.Subject != viewer.String() {
		return c, errForbidden
	}
	for _, k := range kinds {
		if c.Kind == k {
			return c, nil
		}
	}
	return c, invalid("receipt", "That file type can't be used here.")
}

// registerMedia records an owned asset (idempotent).
func registerMedia(ctx context.Context, tx pgx.Tx, owner uuid.UUID, c grant.Claims, visibility, title string) (uuid.UUID, error) {
	id := uuid.MustParse(c.AssetID)
	var dur *int64
	if c.Duration > 0 {
		dur = &c.Duration
	}
	tag, err := tx.Exec(ctx, `INSERT INTO media_items (id, owner_id, kind, visibility, duration_ms, title) VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (id) DO NOTHING`, id, owner, c.Kind, visibility, dur, title)
	if err != nil {
		return id, err
	}
	if tag.RowsAffected() == 0 {
		var o uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM media_items WHERE id = $1`, id).Scan(&o); err != nil || o != owner {
			return id, errForbidden
		}
	}
	return id, nil
}

func (a *App) SetProfileImage(ctx context.Context, kind model.ProfileImageKind, receipt string) (*model.Profile, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	want := "avatar"
	col := "avatar_media_id"
	if kind == model.ProfileImageKindBanner {
		want, col = "banner", "banner_media_id"
	}
	c, err := a.verifyReceipt(ctx, v, receipt, want)
	if err != nil {
		return nil, err
	}
	// What the vision model made of the picture; see moderation_ai.go.
	if err := a.screenVisual(ctx, v, c, "profile_image", held("setProfileImage", string(kind), map[string]string{"receipt": receipt})); err != nil {
		return nil, err
	}
	var old *uuid.UUID
	err = a.tx(ctx, func(tx pgx.Tx) error {
		if err := a.requireProfile(ctx, tx, v); err != nil {
			return err
		}
		id, err := registerMedia(ctx, tx, v, c, "public", "")
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT `+col+` FROM profiles WHERE user_id = $1`, v).Scan(&old); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE profiles SET `+col+` = $2, updated_at = now() WHERE user_id = $1`, v, id); err != nil {
			return err
		}
		if old != nil && *old != id {
			return a.queueMediaDeletion(ctx, tx, *old, v)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.profileByID(ctx, v, v)
}

func (a *App) queueMediaDeletion(ctx context.Context, tx pgx.Tx, asset, owner uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE media_items SET status = 'removed' WHERE id = $1`, asset); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO media_outbox (asset_id, owner_id, action) VALUES ($1,$2,'delete')`, asset, owner)
	return err
}

func (a *App) listProfiles(ctx context.Context, viewer uuid.UUID, where string, order string, pg page, args ...any) (*model.ProfilePage, error) {
	return a.listProfilesWith(ctx, viewer, "", where, order, pg, args...)
}

// listProfilesWith is listProfiles with a WITH clause in front, for lists whose candidates
// are worked out first (see SuggestedPeople).
func (a *App) listProfilesWith(ctx context.Context, viewer uuid.UUID, with, where, order string, pg page, args ...any) (*model.ProfilePage, error) {
	q := with + profileSelect + visibleUser + " AND " + where + " ORDER BY " + order + " LIMIT " + itoa(pg.limit+1) + " OFFSET " + itoa(pg.off)
	rows, err := a.DB.Query(ctx, q, append([]any{viewer}, args...)...)
	if err != nil {
		return nil, err
	}
	ps, err := a.scanProfiles(ctx, viewer, rows)
	if err != nil {
		return nil, err
	}
	out := &model.ProfilePage{Items: ps}
	if len(ps) > pg.limit {
		out.Items = ps[:pg.limit]
		out.NextCursor = offCursor(pg.off + pg.limit)
	}
	if out.Items == nil {
		out.Items = []*model.Profile{}
	}
	return out, nil
}

func itoa(n int) string { return strconv.Itoa(n) }

func (a *App) followList(ctx context.Context, username string, p *model.PageInput, followers bool) (*model.ProfilePage, error) {
	v, err := me(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := parsePage(p)
	if err != nil {
		return nil, err
	}
	target, err := a.Profile(ctx, username)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, errNotFound
	}
	if !target.Relationship.IsSelf && target.FollowerCount == nil {
		return nil, &Error{Kind: "forbidden", Message: "This person keeps their followers private."}
	}
	col, other := "f.follower_id", "f.followee_id"
	if !followers {
		col, other = "f.followee_id", "f.follower_id"
	}
	return a.listProfiles(ctx, v, "pr.user_id IN (SELECT "+col+" FROM follows f WHERE "+other+" = $2)", "pr.display_name, pr.user_id", pg, uuid.MustParse(target.ID))
}

func (a *App) Followers(ctx context.Context, username string, p *model.PageInput) (*model.ProfilePage, error) {
	return a.followList(ctx, username, p, true)
}

func (a *App) Following(ctx context.Context, username string, p *model.PageInput) (*model.ProfilePage, error) {
	return a.followList(ctx, username, p, false)
}
