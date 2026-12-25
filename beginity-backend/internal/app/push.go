package app

import (
	"context"
	"strings"

	"github.com/beginity/backend/internal/push"
	"github.com/google/uuid"
)

// RegisterPushDevice stores the Firebase token for the signed-in phone.
// The same token moved to another account is reassigned.
func (a *App) RegisterPushDevice(ctx context.Context, token, platform string) error {
	v, err := me(ctx)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	platform = strings.ToLower(strings.TrimSpace(platform))
	if len(token) < 20 || len(token) > 4096 {
		return invalid("token", "That push token is not valid.")
	}
	if platform != "ios" && platform != "android" {
		return invalid("platform", "Push is available on iOS and Android.")
	}
	_, err = a.DB.Exec(ctx, `INSERT INTO push_devices (user_id, token, platform) VALUES ($1,$2,$3)
		ON CONFLICT (token) DO UPDATE SET user_id = EXCLUDED.user_id, platform = EXCLUDED.platform, updated_at = now()`,
		v, token, platform)
	return err
}

// UnregisterPushDevice drops a token, for example when the person signs out.
func (a *App) UnregisterPushDevice(ctx context.Context, token string) error {
	if _, err := me(ctx); err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	_, err := a.DB.Exec(ctx, `DELETE FROM push_devices WHERE token = $1`, token)
	return err
}

// DeliverPushes sends Firebase messages for notifications that have not been
// pushed yet. A missing sender leaves them queued.
func (a *App) DeliverPushes(ctx context.Context) (int, error) {
	if a.Push == nil {
		return 0, nil
	}
	// Claim, then send: the statement that picks the rows also marks them, and SKIP LOCKED
	// keeps two API replicas from picking the same ones, so nobody gets a push twice. If the
	// process dies between the claim and the send those pushes are lost; the notification
	// itself is still waiting in the app.
	rows, err := a.DB.Query(ctx, `UPDATE notifications SET pushed_at = now() WHERE id IN (
			SELECT id FROM notifications
			WHERE pushed_at IS NULL AND created_at > now() - interval '2 days'
			ORDER BY created_at LIMIT 40 FOR UPDATE SKIP LOCKED)
		RETURNING id, user_id, text, href`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type note struct {
		id   uuid.UUID
		user uuid.UUID
		text string
		href string
	}
	var batch []note
	for rows.Next() {
		var n note
		if err := rows.Scan(&n.id, &n.user, &n.text, &n.href); err != nil {
			return 0, err
		}
		batch = append(batch, n)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	sent := 0
	for _, n := range batch {
		tokens, err := a.deviceTokens(ctx, n.user)
		if err != nil {
			if a.Log != nil {
				a.Log.Warn("push delivery failed", "notification", n.id.String(), "error", err)
			}
			continue
		}
		for _, token := range tokens {
			err := a.Push.Send(ctx, token, "Beginity", n.text, n.href)
			if err == nil {
				sent++
				continue
			}
			if a.Push.Invalid(err) {
				_, _ = a.DB.Exec(ctx, `DELETE FROM push_devices WHERE token = $1`, token)
				continue
			}
			if a.Log != nil {
				a.Log.Warn("push delivery failed", "notification", n.id.String())
			}
		}
	}
	return sent, nil
}

func (a *App) deviceTokens(ctx context.Context, user uuid.UUID) ([]string, error) {
	rows, err := a.DB.Query(ctx, `SELECT token FROM push_devices WHERE user_id = $1`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return nil, err
		}
		out = append(out, token)
	}
	return out, rows.Err()
}

// Push delivers notification text. Nil means Firebase is not configured.
var _ push.Sender = (*push.FCM)(nil)
