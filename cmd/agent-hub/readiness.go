package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

// errReadinessNoPool is returned instead of panicking when a Hub is started
// without a database pool (defensive; runServe always opens one).
var errReadinessNoPool = errors.New("database pool not configured")

// dbReadinessChecker is the gateway's /readyz dependency: a single cheap Ping.
// The gateway applies its own short timeout (gateway.DefaultReadinessTimeout),
// so this stays safe even when PostgreSQL is unreachable.
type dbReadinessChecker struct {
	pool *pgxpool.Pool
}

func (c dbReadinessChecker) Check(ctx context.Context) error {
	if c.pool == nil {
		return errReadinessNoPool
	}
	return c.pool.Ping(ctx)
}
