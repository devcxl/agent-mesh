package db

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const testAppRole = "agent_mesh_app"

// secretsGlobalLockKey guards the global `secrets` table across test packages.
// Go runs packages in parallel against one shared database, and vault key rotation
// (vault.Service.RotateKEK) re-encrypts *every* secret in the database. Fixtures from
// other packages are encrypted with unrelated throwaway keys, so rotation would abort
// with a GCM authentication failure while those rows are live. Every test that keeps
// `secrets` rows alive must hold this lock for as long as the rows exist.
const secretsGlobalLockKey = "agent_mesh_test:secrets:global"

// LockSecretsGlobal takes a session-level advisory lock for the remainder of the test.
// It must be called before the test inserts into `secrets`; the matching unlock runs in
// t.Cleanup, which fires after fixture cleanup (cleanups run last-in-first-out).
func LockSecretsGlobal(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection for %s lock: %v", secretsGlobalLockKey, err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, secretsGlobalLockKey); err != nil {
		conn.Release()
		t.Fatalf("acquire %s lock: %v", secretsGlobalLockKey, err)
	}

	t.Cleanup(func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, secretsGlobalLockKey); err != nil {
			t.Errorf("release %s lock: %v", secretsGlobalLockKey, err)
		}
		conn.Release()
	})
}

// OpenTestPools opens a superuser/owner pool (sysPool) from DATABASE_URL for fixture setup
// and cleanup, and a dedicated NOSUPERUSER NOBYPASSRLS pool (appPool) connected as agent_mesh_app
// to genuinely exercise PostgreSQL FORCE ROW LEVEL SECURITY.
// Tests calling OpenTestPools are skipped cleanly when DATABASE_URL is unset.
func OpenTestPools(t *testing.T) (sysPool *pgxpool.Pool, appPool *pgxpool.Pool) {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sysPool, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("open sysPool: %v", err)
	}

	if err := ensureAppRole(ctx, sysPool); err != nil {
		sysPool.Close()
		t.Fatalf("provision %s role: %v", testAppRole, err)
	}

	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		sysPool.Close()
		t.Fatalf("parse appPool config: %v", err)
	}
	appCfg.ConnConfig.User = testAppRole
	appCfg.ConnConfig.Password = testAppRole
	configurePool(appCfg)

	appPool, err = pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		sysPool.Close()
		t.Fatalf("open appPool: %v", err)
	}
	if err := appPool.Ping(ctx); err != nil {
		appPool.Close()
		sysPool.Close()
		t.Fatalf("ping appPool: %v", err)
	}

	var currentUser string
	var rolSuper, rolBypassRLS bool
	if err := appPool.QueryRow(ctx,
		`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`,
	).Scan(&currentUser, &rolSuper, &rolBypassRLS); err != nil {
		appPool.Close()
		sysPool.Close()
		t.Fatalf("verify appPool role attributes: %v", err)
	}
	if currentUser != testAppRole || rolSuper || rolBypassRLS {
		appPool.Close()
		sysPool.Close()
		t.Fatalf("expected non-superuser NOBYPASSRLS role %s, got user=%s rolsuper=%v rolbypassrls=%v",
			testAppRole, currentUser, rolSuper, rolBypassRLS)
	}

	t.Cleanup(func() {
		appPool.Close()
		sysPool.Close()
	})

	return sysPool, appPool
}

func ensureAppRole(ctx context.Context, sysPool *pgxpool.Pool) error {
	tx, err := sysPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('agent_mesh_app_role_init'))`); err != nil {
		return err
	}

	stmts := []string{
		fmt.Sprintf(`DO $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN
		BEGIN
			CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
		EXCEPTION WHEN duplicate_object THEN
			ALTER ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
		END;
	ELSE
		ALTER ROLE %s WITH LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
	END IF;
END $$`, testAppRole, testAppRole, testAppRole, testAppRole, testAppRole, testAppRole, testAppRole),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, testAppRole),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %s`, testAppRole),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %s`, testAppRole),
		fmt.Sprintf(`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO %s`, testAppRole),
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
