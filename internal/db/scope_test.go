package db_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/devcxl/agent-mesh/internal/db"
)

func TestScopeValidationFailClosed(t *testing.T) {
	ctx := context.Background()
	uid := uuid.New()
	did := uuid.New()
	wsid := uuid.New()
	nilID := uuid.Nil

	cases := []struct {
		name    string
		run     func() error
		wantErr error
	}{
		{
			name: "WithScopeTx empty scope",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute on empty scope")
					return nil
				})
			},
			wantErr: db.ErrMissingPrincipal,
		},
		{
			name: "WithScopeTx user without workspace",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{UserID: &uid}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute without workspace")
					return nil
				})
			},
			wantErr: db.ErrMissingWorkspaceID,
		},
		{
			name: "WithScopeTx device without workspace",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{DeviceID: &did}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute without workspace")
					return nil
				})
			},
			wantErr: db.ErrMissingWorkspaceID,
		},
		{
			name: "WithScopeTx uuid.Nil user",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{UserID: &nilID, WorkspaceID: &wsid}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil UserID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
		{
			name: "WithScopeTx uuid.Nil device",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{DeviceID: &nilID, WorkspaceID: &wsid}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil DeviceID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
		{
			name: "WithScopeTx uuid.Nil workspace",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{UserID: &uid, WorkspaceID: &nilID}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil WorkspaceID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
		{
			name: "WithScopeReadOnlyTx empty scope",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute on empty scope")
					return nil
				})
			},
			wantErr: db.ErrMissingPrincipal,
		},
		{
			name: "WithScopeReadOnlyTx device without workspace",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{DeviceID: &did}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute for device without workspace")
					return nil
				})
			},
			wantErr: db.ErrMissingWorkspaceID,
		},
		{
			name: "WithScopeReadOnlyTx user without workspace rejects nil pool after passing scope validation",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{UserID: &uid}, func(context.Context, pgx.Tx) error {
					return nil
				})
			},
			wantErr: db.ErrNilPool,
		},
		{
			name: "WithScopeTx nil pool",
			run: func() error {
				return db.WithScopeTx(ctx, nil, db.Scope{UserID: &uid, WorkspaceID: &wsid}, func(context.Context, pgx.Tx) error {
					return nil
				})
			},
			wantErr: db.ErrNilPool,
		},
		{
			name: "WithSystemTx nil pool",
			run: func() error {
				return db.WithSystemTx(ctx, nil, func(context.Context, pgx.Tx) error {
					return nil
				})
			},
			wantErr: db.ErrNilPool,
		},
		{
			name: "WithSystemTx nil fn",
			run: func() error {
				return db.WithSystemTx(ctx, &pgxpool.Pool{}, nil)
			},
			wantErr: db.ErrNilTxFunc,
		},
		{
			name: "WithScopeTx nil fn",
			run: func() error {
				return db.WithScopeTx(ctx, &pgxpool.Pool{}, db.Scope{UserID: &uid, WorkspaceID: &wsid}, nil)
			},
			wantErr: db.ErrNilTxFunc,
		},
		{
			name: "WithScopeReadOnlyTx nil fn",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, &pgxpool.Pool{}, db.Scope{UserID: &uid}, nil)
			},
			wantErr: db.ErrNilTxFunc,
		},
		{
			name: "WithScopeReadOnlyTx uuid.Nil user",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{UserID: &nilID}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil UserID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
		{
			name: "WithScopeReadOnlyTx user with uuid.Nil device",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{UserID: &uid, DeviceID: &nilID}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil DeviceID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
		{
			name: "WithScopeReadOnlyTx uuid.Nil workspace",
			run: func() error {
				return db.WithScopeReadOnlyTx(ctx, nil, db.Scope{UserID: &uid, WorkspaceID: &nilID}, func(context.Context, pgx.Tx) error {
					t.Fatal("callback must not execute with uuid.Nil WorkspaceID")
					return nil
				})
			},
			wantErr: db.ErrNilUUID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestNewPoolRejectsEmptyConnString(t *testing.T) {
	if _, err := db.NewPool(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty connection string")
	}
}

type rlsFixtures struct {
	aliceID   uuid.UUID
	bobID     uuid.UUID
	carolID   uuid.UUID
	wsAID     uuid.UUID
	wsBID     uuid.UUID
	execDevID uuid.UUID
	roDevID   uuid.UUID
	boardAID  uuid.UUID
	boardBID  uuid.UUID
	colAID    uuid.UUID
	colBID    uuid.UUID
	taskAID   uuid.UUID
	taskBID   uuid.UUID
	secGlobal uuid.UUID
	secAID    uuid.UUID
	secBID    uuid.UUID
	provID    uuid.UUID
	modelID   uuid.UUID
	agentAID  uuid.UUID
	agentBID  uuid.UUID
	sessAID   uuid.UUID
	sessBID   uuid.UUID
	appAID    uuid.UUID
	appBID    uuid.UUID
}

func seedRLSFixtures(t *testing.T, sysPool *pgxpool.Pool) rlsFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := rlsFixtures{
		aliceID:   uuid.New(),
		bobID:     uuid.New(),
		carolID:   uuid.New(),
		wsAID:     uuid.New(),
		wsBID:     uuid.New(),
		execDevID: uuid.New(),
		roDevID:   uuid.New(),
		boardAID:  uuid.New(),
		boardBID:  uuid.New(),
		colAID:    uuid.New(),
		colBID:    uuid.New(),
		taskAID:   uuid.New(),
		taskBID:   uuid.New(),
		secGlobal: uuid.New(),
		secAID:    uuid.New(),
		secBID:    uuid.New(),
		provID:    uuid.New(),
		modelID:   uuid.New(),
		agentAID:  uuid.New(),
		agentBID:  uuid.New(),
		sessAID:   uuid.New(),
		sessBID:   uuid.New(),
		appAID:    uuid.New(),
		appBID:    uuid.New(),
	}
	msgAID := uuid.New()
	msgBID := uuid.New()
	blkAID := uuid.New()
	blkBID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $4, 'Alice', 'owner'),
				($2, $5, 'Bob', 'member'),
				($3, $6, 'Carol', 'member')`,
			f.aliceID, f.bobID, f.carolID,
			fmt.Sprintf("alice-%s@example.invalid", f.aliceID),
			fmt.Sprintf("bob-%s@example.invalid", f.bobID),
			fmt.Sprintf("carol-%s@example.invalid", f.carolID),
		); err != nil {
			return fmt.Errorf("insert users: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'ws-a', $3, 'team'),
				($2, 'ws-b', $3, 'personal')`,
			f.wsAID, f.wsBID, f.aliceID,
		); err != nil {
			return fmt.Errorf("insert workspaces: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner'),
				($1, $4, 'member'),
				($1, $5, 'viewer')`,
			f.wsAID, f.wsBID, f.aliceID, f.bobID, f.carolID,
		); err != nil {
			return fmt.Errorf("insert workspace_members: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'exec-node', 'server_node', $5),
				($2, $4, 'ro-node', 'desktop', $6)`,
			f.execDevID, f.roDevID,
			"fp-exec-"+f.execDevID.String(),
			"fp-ro-"+f.roDevID.String(),
			f.aliceID, f.bobID,
		); err != nil {
			return fmt.Errorf("insert devices: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $3, 'read_only')`,
			f.execDevID, f.roDevID, f.wsAID,
		); err != nil {
			return fmt.Errorf("insert device_workspaces: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO secrets (id, workspace_id, name, secret_type, encrypted_value, iv_nonce) VALUES
				($1, NULL, $4, 'api_key', '\x01', '\x02'),
				($2, $5, 'ws-a-key', 'git_token', '\x03', '\x04'),
				($3, $6, 'ws-b-key', 'git_token', '\x05', '\x06')`,
			f.secGlobal, f.secAID, f.secBID,
			"global-"+f.secGlobal.String(),
			f.wsAID, f.wsBID,
		); err != nil {
			return fmt.Errorf("insert secrets: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.provID, "prov-"+f.provID.String(),
		); err != nil {
			return fmt.Errorf("insert model_providers: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'm1', 'M1', 8192, 2048)`,
			f.modelID, f.provID,
		); err != nil {
			return fmt.Errorf("insert models: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'agent-a', $5, true),
				($2, $4, 'agent-b', $5, true)`,
			f.agentAID, f.agentBID, f.wsAID, f.wsBID, f.modelID,
		); err != nil {
			return fmt.Errorf("insert agents: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO task_boards (id, workspace_id, name) VALUES
				($1, $3, 'Board A'),
				($2, $4, 'Board B')`,
			f.boardAID, f.boardBID, f.wsAID, f.wsBID,
		); err != nil {
			return fmt.Errorf("insert task_boards: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
				($1, $3, 'Ready A', 'ready', 1000, true),
				($2, $4, 'Ready B', 'ready', 1000, true)`,
			f.colAID, f.colBID, f.boardAID, f.boardBID,
		); err != nil {
			return fmt.Errorf("insert task_columns: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
				($1, $3, $5, 'Task A1', 1000),
				($2, $4, $6, 'Task B1', 1000)`,
			f.taskAID, f.taskBID, f.boardAID, f.boardBID, f.colAID, f.colBID,
		); err != nil {
			return fmt.Errorf("insert tasks: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, max_budget_usd, status) VALUES
				($1, $3, $5, 2.000000, 'active'),
				($2, $4, $6, 5.000000, 'active')`,
			f.sessAID, f.sessBID, f.wsAID, f.wsBID, f.agentAID, f.agentBID,
		); err != nil {
			return fmt.Errorf("insert sessions: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, role) VALUES
				($1, $3, 'assistant'),
				($2, $4, 'assistant')`,
			msgAID, msgBID, f.sessAID, f.sessBID,
		); err != nil {
			return fmt.Errorf("insert messages: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type) VALUES
				($1, $3, 0, 'tool_use'),
				($2, $4, 0, 'tool_use')`,
			blkAID, blkBID, msgAID, msgBID,
		); err != nil {
			return fmt.Errorf("insert message_blocks: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
				($1, $3, $5, 'bash', '{}', now() + interval '10 minutes'),
				($2, $4, $6, 'bash', '{}', now() + interval '10 minutes')`,
			f.appAID, f.appBID, f.sessAID, f.sessBID, blkAID, blkBID,
		); err != nil {
			return fmt.Errorf("insert tool_approvals: %w", err)
		}

		return nil
	}); err != nil {
		t.Fatalf("seed RLS fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsAID, f.wsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.provID)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1`, f.secGlobal)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.execDevID, f.roDevID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.aliceID, f.bobID, f.carolID})
			return nil
		})
	})

	return f
}

func assertPGSQLState(t *testing.T, err error, wantState string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL SQLSTATE %s, got nil", wantState)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (%s), got %T: %v", wantState, err, err)
	}
	if pgErr.Code != wantState {
		t.Fatalf("expected SQLSTATE %s, got %s (%s): %v", wantState, pgErr.Code, pgErr.Message, err)
	}
}

func TestRLSIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	// The fixtures below store real `secrets` rows; hold the global secrets lock for
	// their lifetime so a concurrent vault KEK rotation cannot trip over them.
	db.LockSecretsGlobal(t, sysPool)
	f := seedRLSFixtures(t, sysPool)
	ctx := context.Background()

	t.Run("pgvector and sqlc Ping work under NewPool", func(t *testing.T) {
		err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
			ok, err := db.New(tx).Ping(ctx)
			if err != nil {
				return fmt.Errorf("sqlc Ping: %w", err)
			}
			if ok != 1 {
				return fmt.Errorf("sqlc Ping = %d, want 1", ok)
			}

			var vec pgvector.Vector
			if err := tx.QueryRow(ctx, `SELECT $1::vector`, pgvector.NewVector([]float32{1, 2, 3})).Scan(&vec); err != nil {
				return fmt.Errorf("scan pgvector: %w", err)
			}
			if len(vec.Slice()) != 3 || vec.Slice()[0] != 1 {
				return fmt.Errorf("unexpected vector %v", vec.Slice())
			}
			return nil
		})
		if err != nil {
			t.Fatalf("pgvector / Ping check failed: %v", err)
		}
	})

	t.Run("raw tx without GUCs returns 0 rows and denies writes", func(t *testing.T) {
		tx, err := appPool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin raw tx: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()

		for _, tbl := range []string{"tasks", "workspaces", "secrets"} {
			var count int
			if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE id = ANY($1)", tbl),
				[]uuid.UUID{f.taskAID, f.taskBID, f.wsAID, f.wsBID, f.secGlobal, f.secAID, f.secBID},
			).Scan(&count); err != nil {
				t.Fatalf("select count from %s: %v", tbl, err)
			}
			if count != 0 {
				t.Fatalf("raw tx without GUCs saw %d rows in %s, want 0", count, tbl)
			}
		}

		_, err = tx.Exec(ctx,
			`INSERT INTO tasks (board_id, column_id, workspace_id, title, position) VALUES ($1, $2, $3, 'no-guc', 2000)`,
			f.boardAID, f.colAID, f.wsAID,
		)
		assertPGSQLState(t, err, "42501")
	})

	t.Run("viewer user and read_only device can SELECT workspace but are denied writes", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			scope db.Scope
		}{
			{
				name:  "viewer user",
				scope: db.Scope{UserID: &f.carolID, WorkspaceID: &f.wsAID},
			},
			{
				name:  "read_only device",
				scope: db.Scope{DeviceID: &f.roDevID, WorkspaceID: &f.wsAID},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := db.WithScopeTx(ctx, appPool, tc.scope, func(ctx context.Context, tx pgx.Tx) error {
					var count int
					if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE id = ANY($1)`,
						[]uuid.UUID{f.taskAID, f.taskBID},
					).Scan(&count); err != nil {
						return fmt.Errorf("select tasks: %w", err)
					}
					if count != 1 {
						return fmt.Errorf("expected 1 task in wsA, got %d", count)
					}

					// INSERT denied by RLS WITH CHECK (42501).
					_, err := tx.Exec(ctx, `SAVEPOINT sp_ins`)
					if err != nil {
						return err
					}
					_, err = tx.Exec(ctx,
						`INSERT INTO tasks (board_id, column_id, workspace_id, title, position) VALUES ($1, $2, $3, 'ro-insert', 2000)`,
						f.boardAID, f.colAID, f.wsAID,
					)
					assertPGSQLState(t, err, "42501")
					if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_ins`); err != nil {
						return err
					}

					// UPDATE / DELETE affect 0 rows under RLS USING (or raise 42501).
					if _, err := tx.Exec(ctx, `SAVEPOINT sp_upd`); err != nil {
						return err
					}
					tag, err := tx.Exec(ctx, `UPDATE tasks SET title = 'tampered' WHERE id = $1`, f.taskAID)
					if err != nil {
						assertPGSQLState(t, err, "42501")
						if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_upd`); err != nil {
							return err
						}
					} else {
						if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp_upd`); err != nil {
							return err
						}
						if tag.RowsAffected() != 0 {
							return fmt.Errorf("expected 0 updated rows, got %d", tag.RowsAffected())
						}
					}

					if _, err := tx.Exec(ctx, `SAVEPOINT sp_del`); err != nil {
						return err
					}
					tag, err = tx.Exec(ctx, `DELETE FROM tasks WHERE id = $1`, f.taskAID)
					if err != nil {
						assertPGSQLState(t, err, "42501")
						if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_del`); err != nil {
							return err
						}
					} else {
						if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp_del`); err != nil {
							return err
						}
						if tag.RowsAffected() != 0 {
							return fmt.Errorf("expected 0 deleted rows, got %d", tag.RowsAffected())
						}
					}
					return nil
				})
				if err != nil {
					t.Fatalf("%s test failed: %v", tc.name, err)
				}
			})
		}

		// Confirm Task A1 is still intact.
		var title string
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT title FROM tasks WHERE id = $1`, f.taskAID).Scan(&title)
		}); err != nil {
			t.Fatalf("verify task intact: %v", err)
		}
		if title != "Task A1" {
			t.Fatalf("task title mutated to %q", title)
		}
	})

	t.Run("member user and execute device can write assigned workspace but are isolated cross-workspace", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			scope db.Scope
		}{
			{
				name:  "member user Bob",
				scope: db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID},
			},
			{
				name:  "execute device",
				scope: db.Scope{DeviceID: &f.execDevID, WorkspaceID: &f.wsAID},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := db.WithScopeTx(ctx, appPool, tc.scope, func(ctx context.Context, tx pgx.Tx) error {
					// Cross-workspace SELECT returns 0 rows.
					var crossCount int
					if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE id = $1`, f.taskBID).Scan(&crossCount); err != nil {
						return err
					}
					if crossCount != 0 {
						return fmt.Errorf("cross-workspace SELECT returned %d rows, want 0", crossCount)
					}

					// Cross-workspace INSERT is denied (42501).
					if _, err := tx.Exec(ctx, `SAVEPOINT sp_cross`); err != nil {
						return err
					}
					_, err := tx.Exec(ctx,
						`INSERT INTO tasks (board_id, column_id, workspace_id, title, position) VALUES ($1, $2, $3, 'cross-ws', 2000)`,
						f.boardBID, f.colBID, f.wsBID,
					)
					assertPGSQLState(t, err, "42501")
					if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_cross`); err != nil {
						return err
					}

					// Same-workspace INSERT + DELETE succeeds.
					var insertedID uuid.UUID
					if err := tx.QueryRow(ctx,
						`INSERT INTO tasks (board_id, column_id, workspace_id, title, position) VALUES ($1, $2, $3, 'allowed', 2000) RETURNING id`,
						f.boardAID, f.colAID, f.wsAID,
					).Scan(&insertedID); err != nil {
						return fmt.Errorf("same-workspace insert: %w", err)
					}
					if _, err := tx.Exec(ctx, `DELETE FROM tasks WHERE id = $1`, insertedID); err != nil {
						return fmt.Errorf("same-workspace delete: %w", err)
					}
					return nil
				})
				if err != nil {
					t.Fatalf("%s failed: %v", tc.name, err)
				}
			})
		}

		// Bob (member) sees 0 secrets; Alice (owner of wsA) sees only wsA secret (not global, not wsB).
		if err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE id = ANY($1)`,
				[]uuid.UUID{f.secGlobal, f.secAID, f.secBID},
			).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return fmt.Errorf("member saw %d secrets, want 0", count)
			}
			return nil
		}); err != nil {
			t.Fatalf("member secrets check: %v", err)
		}

		if err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &f.aliceID, WorkspaceID: &f.wsAID}, func(ctx context.Context, tx pgx.Tx) error {
			var count int
			var seenID uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT count(*), min(id::text)::uuid FROM secrets WHERE id = ANY($1)`,
				[]uuid.UUID{f.secGlobal, f.secAID, f.secBID},
			).Scan(&count, &seenID); err != nil {
				return err
			}
			if count != 1 || seenID != f.secAID {
				return fmt.Errorf("owner expected exclusively secAID, got count=%d id=%s", count, seenID)
			}
			return nil
		}); err != nil {
			t.Fatalf("owner secrets check: %v", err)
		}
	})

	t.Run("WithScopeReadOnlyTx with UserID only aggregates member workspaces and blocks writes", func(t *testing.T) {
		// Alice is owner of both wsA and wsB.
		if err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &f.aliceID}, func(ctx context.Context, tx pgx.Tx) error {
			var wsCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = ANY($1)`,
				[]uuid.UUID{f.wsAID, f.wsBID},
			).Scan(&wsCount); err != nil {
				return err
			}
			if wsCount != 2 {
				return fmt.Errorf("Alice inbox workspaces = %d, want 2", wsCount)
			}

			var appCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tool_approvals WHERE id = ANY($1)`,
				[]uuid.UUID{f.appAID, f.appBID},
			).Scan(&appCount); err != nil {
				return err
			}
			if appCount != 2 {
				return fmt.Errorf("Alice inbox approvals = %d, want 2", appCount)
			}

			// Write inside ReadOnly tx is rejected (25006 read_only_sql_transaction).
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_ro_ins`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO task_tags (workspace_id, name) VALUES ($1, 'ro-inbox-write')`,
				f.wsAID,
			)
			assertPGSQLState(t, err, "25006")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_ro_ins`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("Alice cross-workspace read-only tx failed: %v", err)
		}

		// Bob is member of wsA only; omitting WorkspaceID still isolates him from wsB.
		if err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &f.bobID}, func(ctx context.Context, tx pgx.Tx) error {
			var wsCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = ANY($1)`,
				[]uuid.UUID{f.wsAID, f.wsBID},
			).Scan(&wsCount); err != nil {
				return err
			}
			if wsCount != 1 {
				return fmt.Errorf("Bob inbox workspaces = %d, want 1", wsCount)
			}

			var appCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tool_approvals WHERE id = ANY($1)`,
				[]uuid.UUID{f.appAID, f.appBID},
			).Scan(&appCount); err != nil {
				return err
			}
			if appCount != 1 {
				return fmt.Errorf("Bob inbox approvals = %d, want 1", appCount)
			}
			return nil
		}); err != nil {
			t.Fatalf("Bob cross-workspace read-only tx failed: %v", err)
		}
	})

	t.Run("WithSystemTx clears user/device/workspace GUCs and sets rls_mode=system", func(t *testing.T) {
		if err := db.WithSystemTx(ctx, appPool, func(ctx context.Context, tx pgx.Tx) error {
			var rlsMode, uid, did, wsid string
			if err := tx.QueryRow(ctx, `SELECT
				COALESCE(current_setting('app.rls_mode', true), ''),
				COALESCE(current_setting('app.current_user_id', true), ''),
				COALESCE(current_setting('app.current_device_id', true), ''),
				COALESCE(current_setting('app.current_workspace_id', true), '')`,
			).Scan(&rlsMode, &uid, &did, &wsid); err != nil {
				return err
			}
			if rlsMode != "system" || uid != "" || did != "" || wsid != "" {
				return fmt.Errorf("unexpected system GUCs: mode=%q uid=%q did=%q wsid=%q", rlsMode, uid, did, wsid)
			}

			var wsCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = ANY($1)`,
				[]uuid.UUID{f.wsAID, f.wsBID},
			).Scan(&wsCount); err != nil {
				return err
			}
			if wsCount != 2 {
				return fmt.Errorf("system tx saw %d workspaces, want 2", wsCount)
			}
			return nil
		}); err != nil {
			t.Fatalf("WithSystemTx check failed: %v", err)
		}
	})
}
