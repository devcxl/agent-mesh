package db_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

// TestRLSHelperRecursion is the regression test for the 00008 RLS recursion defect.
//
// app_can_read_workspace(uuid) reads device_workspaces, whose SELECT policy calls
// app_can_read_workspace(workspace_id) back. When a device is scoped to a workspace it
// is not assigned to (but other devices are), the inner EXISTS cannot evaluate its
// device filter before the RLS policy, so helper -> policy -> helper recurses until
// PostgreSQL raises SQLSTATE 54001 "stack depth limit exceeded".
//
// The test FAILS on a database migrated only through 00008 and PASSES once 00009 makes
// the membership helpers SECURITY DEFINER (their internal reads bypass RLS).
func TestRLSHelperRecursion(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()
	f := seedRLSRecursionFixtures(t, sysPool)

	// Force planner statistics on the tables in the recursion chain, matching the
	// conditions under which the defect was observed on reused databases.
	for _, table := range []string{"device_workspaces", "tasks", "workspaces"} {
		if _, err := sysPool.Exec(ctx, "ANALYZE "+table); err != nil {
			t.Fatalf("ANALYZE %s: %v", table, err)
		}
	}

	countTasks := func(scope db.Scope, where string, args ...any) (int, error) {
		var count int
		err := db.WithScopeTx(ctx, appPool, scope, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT count(*) FROM tasks "+where, args...).Scan(&count)
		})
		return count, err
	}

	t.Run("assigned device reads only its workspace", func(t *testing.T) {
		scope := db.Scope{DeviceID: &f.devAID, WorkspaceID: &f.wsAID}
		count, err := countTasks(scope, "")
		assertNoRLSRecursion(t, "SELECT count(*) FROM tasks", err)
		if count != 1 {
			t.Fatalf("assigned device saw %d tasks in wsA, want 1", count)
		}

		// Cross-workspace isolation still returns 0 rows.
		cross, err := countTasks(scope, "WHERE workspace_id = $1", f.wsBID)
		assertNoRLSRecursion(t, "SELECT count(*) FROM tasks WHERE workspace_id = wsB", err)
		if cross != 0 {
			t.Fatalf("assigned device saw %d tasks in wsB, want 0", cross)
		}
	})

	// This subtest is the actual trigger: devB is assigned only to wsB, but the
	// transaction is scoped to wsA, where another device (devA) has a row. On 00008
	// evaluating the tasks policy recurses through device_workspaces until 54001.
	t.Run("unassigned device in workspace does not recurse", func(t *testing.T) {
		scope := db.Scope{DeviceID: &f.devBID, WorkspaceID: &f.wsAID}
		count, err := countTasks(scope, "")
		assertNoRLSRecursion(t, "SELECT count(*) FROM tasks (unassigned device)", err)
		if count != 0 {
			t.Fatalf("unassigned device saw %d tasks in wsA, want 0", count)
		}

		// The write helper (app_can_write_workspace) must also fail closed with 42501
		// instead of recursing.
		err = db.WithScopeTx(ctx, appPool, scope, func(ctx context.Context, tx pgx.Tx) error {
			_, execErr := tx.Exec(ctx,
				`INSERT INTO tasks (board_id, column_id, workspace_id, title, position)
				 VALUES ($1, $2, $3, 'unassigned-insert', 2000)`,
				f.boardAID, f.colAID, f.wsAID,
			)
			return execErr
		})
		assertPGSQLState(t, err, "42501")
	})
}

func assertNoRLSRecursion(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "54001" {
		t.Fatalf("%s: hit SQLSTATE 54001 (RLS helper recursion): %v", what, err)
	}
	t.Fatalf("%s: unexpected error: %v", what, err)
}

type rlsRecursionFixtures struct {
	userAID, userBID   uuid.UUID
	wsAID, wsBID       uuid.UUID
	devAID, devBID     uuid.UUID
	boardAID, boardBID uuid.UUID
	colAID, colBID     uuid.UUID
	taskAID, taskBID   uuid.UUID
}

func seedRLSRecursionFixtures(t *testing.T, sysPool *pgxpool.Pool) rlsRecursionFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := rlsRecursionFixtures{
		userAID:  uuid.New(),
		userBID:  uuid.New(),
		wsAID:    uuid.New(),
		wsBID:    uuid.New(),
		devAID:   uuid.New(),
		devBID:   uuid.New(),
		boardAID: uuid.New(),
		boardBID: uuid.New(),
		colAID:   uuid.New(),
		colBID:   uuid.New(),
		taskAID:  uuid.New(),
		taskBID:  uuid.New(),
	}

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'Recursion A', 'owner'),
				($2, $4, 'Recursion B', 'member')`,
			f.userAID, f.userBID,
			"rls-rec-a-"+f.userAID.String()+"@example.invalid",
			"rls-rec-b-"+f.userBID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'rls-rec-ws-a', $3, 'team'),
				($2, 'rls-rec-ws-b', $4, 'team')`,
			f.wsAID, f.wsBID, f.userAID, f.userBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $4, 'owner')`,
			f.wsAID, f.wsBID, f.userAID, f.userBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'rls-rec-dev-a', 'server_node', $5),
				($2, $4, 'rls-rec-dev-b', 'server_node', $6)`,
			f.devAID, f.devBID,
			"fp-rls-rec-a-"+f.devAID.String(),
			"fp-rls-rec-b-"+f.devBID.String(),
			f.userAID, f.userBID,
		); err != nil {
			return err
		}
		// devA -> wsA only; devB -> wsB only. Scoping devB to wsA hits the
		// device_workspaces RLS recursion on 00008.
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $4, 'execute')`,
			f.devAID, f.devBID, f.wsAID, f.wsBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_boards (id, workspace_id, name) VALUES
				($1, $3, 'rls-rec-board-a'),
				($2, $4, 'rls-rec-board-b')`,
			f.boardAID, f.boardBID, f.wsAID, f.wsBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
				($1, $3, 'Ready A', 'ready', 1000, true),
				($2, $4, 'Ready B', 'ready', 1000, true)`,
			f.colAID, f.colBID, f.boardAID, f.boardBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
				($1, $3, $5, 'rls-rec-task-a', 1000),
				($2, $4, $6, 'rls-rec-task-b', 1000)`,
			f.taskAID, f.taskBID, f.boardAID, f.boardBID, f.colAID, f.colBID,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed RLS recursion fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.devAID, f.devBID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.userAID, f.userBID})
			return nil
		})
	})

	return f
}
