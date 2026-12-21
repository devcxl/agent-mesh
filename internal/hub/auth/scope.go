package auth

import (
	"context"

	"github.com/devcxl/agent-mesh/internal/db"
)

type scopeContextKey struct{}

// WithScope attaches a db.Scope to ctx for handlers/tests that bypass the auth
// interceptor.
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

// ScopeExtractor resolves the authenticated db.Scope from ctx.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

// PrincipalExtractor resolves the authenticated Principal from ctx.
type PrincipalExtractor func(ctx context.Context) (Principal, bool)

// ScopeFromContext returns the db.Scope attached via WithScope, or derives a
// fail-closed db.Scope from the Principal in ctx.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	if scope, ok := ctx.Value(scopeContextKey{}).(db.Scope); ok {
		return scope, true
	}
	return scopeFromPrincipal(ctx)
}
