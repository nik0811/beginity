package graph

import (
	"context"
	"errors"

	"github.com/beginity/backend/internal/app"
	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/identity"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// Resolver wires domain services into GraphQL. Resolvers stay thin: every
// authorization decision lives in the services they call.
type Resolver struct {
	App          *app.App
	Identity     *identity.Service
	MediaGrants  *grant.Signer
	MediaBaseURL string
}

type clientIPKey struct{}

func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPKey{}, ip)
}

func clientIP(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey{}).(string)
	return ip
}

func requirePrincipal(ctx context.Context) (identity.Principal, error) {
	p, ok := identity.PrincipalFrom(ctx)
	if !ok {
		return p, gqlErr(identity.ErrUnauthorized)
	}
	return p, nil
}

// gqlErr maps domain errors to the client contract
// (extensions.kind / extensions.fieldErrors); anything else is generic.
func gqlErr(err error) error {
	if err == nil {
		return nil
	}
	var e *identity.Error
	if errors.As(err, &e) {
		ext := map[string]any{"kind": e.Kind}
		if len(e.FieldErrors) > 0 {
			ext["fieldErrors"] = e.FieldErrors
		}
		return &gqlerror.Error{Message: e.Message, Extensions: ext}
	}
	return &gqlerror.Error{Message: "Something went wrong. Try again.", Extensions: map[string]any{"kind": "server"}}
}

// wrap maps domain errors for clients and logs unexpected ones (never their
// details to the client).
func (r *Resolver) wrap(err error) error {
	if err == nil {
		return nil
	}
	var e *identity.Error
	if !errors.As(err, &e) && r.App != nil && r.App.Log != nil {
		r.App.Log.Error("resolver error", "error", err)
	}
	return gqlErr(err)
}
