package graph

import (
	"context"
	"time"

	"github.com/beginity/backend/graph/model"
	"github.com/beginity/backend/internal/identity"
	"github.com/google/uuid"
)

func (r *Resolver) authSession(ctx context.Context, t identity.Tokens) (*model.AuthSession, error) {
	// The new session isn't in ctx yet: build the viewer for its user explicitly.
	v, err := r.viewer(identity.WithPrincipal(ctx, identity.Principal{UserID: t.UserID, SessionID: t.SessionID}), t.UserID.String())
	if err != nil {
		return nil, err
	}
	return &model.AuthSession{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken,
		AccessExpiresAt: t.AccessExpiresAt.UTC().Format(time.RFC3339), RefreshExpiresAt: t.RefreshExpiresAt.UTC().Format(time.RFC3339),
		IsNewUser: t.IsNewUser, Viewer: v}, nil
}

func (r *Resolver) viewer(ctx context.Context, userID string) (*model.Viewer, error) {
	var v model.Viewer
	var verified *time.Time
	if err := r.Identity.DB.QueryRow(ctx, `SELECT id::text, email, email_verified_at, role FROM users WHERE id = $1`, userID).Scan(&v.ID, &v.Email, &verified, &v.Role); err != nil {
		return nil, gqlErr(err)
	}
	v.EmailVerified = verified != nil
	if r.App != nil {
		p, err := r.App.MyProfile(ctx)
		if err != nil {
			return nil, r.wrap(err)
		}
		v.Profile = p
		if v.UnreadNotifications, err = r.App.UnreadNotificationCount(ctx); err != nil {
			return nil, r.wrap(err)
		}
		if v.UnreadMessages, err = r.App.UnreadMessageCount(ctx, uuid.MustParse(userID)); err != nil {
			return nil, r.wrap(err)
		}
	}
	return &v, nil
}
