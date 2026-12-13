package gateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

// workDiscoveryFixture seeds one workspace with an executing device, an offline
// device, a read-only device, a second execute device, and a foreign-workspace
// device. Every test gets its own fixture so capacity/status mutations do not
// leak between cases.
type workDiscoveryFixture struct {
	userID    uuid.UUID
	workspace uuid.UUID
	otherUser uuid.UUID
	otherWS   uuid.UUID

	devExec    uuid.UUID // online, execute grant in workspace
	devSecond  uuid.UUID // online, execute grant in workspace
	devOffline uuid.UUID // offline, execute grant in workspace
	devRO      uuid.UUID // online, read_only grant in workspace
	devOther   uuid.UUID // online, execute grant only in otherWS

	providerID uuid.UUID
	modelID    uuid.UUID
	agentID    uuid.UUID
	boardID    uuid.UUID
	cols       map[string]uuid.UUID

	// wtExec is hosted by devExec; wtSecond by devSecond.
	wtExec   uuid.UUID
	wtSecond uuid.UUID
}

func seedWorkDiscoveryFixture(t *testing.T, sysPool *pgxpool.Pool) *workDiscoveryFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := &workDiscoveryFixture{
		userID:     uuid.New(),
		workspace:  uuid.New(),
		otherUser:  uuid.New(),
		otherWS:    uuid.New(),
		devExec:    uuid.New(),
		devSecond:  uuid.New(),
		devOffline: uuid.New(),
		devRO:      uuid.New(),
		devOther:   uuid.New(),
		providerID: uuid.New(),
		modelID:    uuid.New(),
		agentID:    uuid.New(),
		wtExec:     uuid.New(),
		wtSecond:   uuid.New(),
		cols:       map[string]uuid.UUID{},
	}

	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'Work Discovery Owner', 'owner'),
				($2, $4, 'Work Discovery Other', 'owner')`,
			f.userID, f.otherUser,
			"work-discovery-"+f.userID.String()+"@example.invalid",
			"work-discovery-"+f.otherUser.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, max_concurrent_sessions) VALUES
				($1, 'work-discovery-ws', $3, 'team', 10),
				($2, 'work-discovery-other', $4, 'team', 10)`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $4, 'owner')`,
			f.workspace, f.otherWS, f.userID, f.otherUser,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, status, owner_user_id, max_concurrent_sessions) VALUES
				($1, $6,  'work-discovery-exec', 'server_node', 'online',  $5, 4),
				($2, $7,  'work-discovery-second', 'server_node', 'online', $5, 4),
				($3, $8,  'work-discovery-offline', 'server_node', 'offline', $5, 4),
				($4, $9,  'work-discovery-ro', 'desktop', 'online', $5, 4),
				($10, $11, 'work-discovery-other', 'server_node', 'online', $5, 4)`,
			f.devExec, f.devSecond, f.devOffline, f.devRO, f.userID,
			"fp-exec-"+f.devExec.String(), "fp-second-"+f.devSecond.String(),
			"fp-offline-"+f.devOffline.String(), "fp-ro-"+f.devRO.String(),
			f.devOther, "fp-other-"+f.devOther.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $6, 'execute'),
				($2, $6, 'execute'),
				($3, $6, 'execute'),
				($4, $6, 'read_only'),
				($5, $7, 'execute')`,
			f.devExec, f.devSecond, f.devOffline, f.devRO, f.devOther,
			f.workspace, f.otherWS,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.providerID, "work-discovery-provider-"+f.providerID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'work-discovery-model', 'Work Discovery Model', 8192, 2048)`,
			f.modelID, f.providerID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, system_prompt, is_default) VALUES
				($1, $2, 'work-discovery-agent', $3, 'You are the work-discovery agent.', true)`,
			f.agentID, f.workspace, f.modelID,
		); err != nil {
			return err
		}
		boardID, err := orchestrator.EnsureDefaultBoardTx(ctx, tx, f.workspace)
		if err != nil {
			return err
		}
		f.boardID = boardID
		rows, err := tx.Query(ctx, `SELECT category, id FROM task_columns WHERE board_id = $1`, boardID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var category string
			var id uuid.UUID
			if err := rows.Scan(&category, &id); err != nil {
				rows.Close()
				return err
			}
			f.cols[category] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha, is_main) VALUES
				($1, $3, $4, 'wd-exec-wt', '/srv/work-discovery/exec', 'main', 'main', 'deadbeef', true),
				($2, $3, $5, 'wd-second-wt', '/srv/work-discovery/second', 'main', 'main', 'deadbeef', true)`,
			f.wtExec, f.wtSecond, f.workspace, f.devExec, f.devSecond,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed work discovery fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.workspace, f.otherWS})
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.devExec, f.devSecond, f.devOffline, f.devRO, f.devOther})
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, f.agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.userID, f.otherUser})
			return nil
		})
	})
	return f
}

// wdTask inserts a task in one of the workspace's default columns.
func wdTask(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture, title, category string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position)
			SELECT $1, $2, $3, $4, $5, 'P2', COALESCE(max(position), 0) + 1000
			FROM tasks WHERE column_id = $4 AND archived_at IS NULL`,
			id, f.boardID, f.workspace, f.cols[category], title)
		return err
	}); err != nil {
		t.Fatalf("insert task %q: %v", title, err)
	}
	return id
}

type wdSessionOpts struct {
	status     string
	deviceID   *uuid.UUID
	worktreeID *uuid.UUID
	taskID     *uuid.UUID
	pending    bool
	head       bool
	createdAt  time.Time
}

// wdSession inserts one session and returns its id and head message id.
func wdSession(t *testing.T, sysPool *pgxpool.Pool, f *workDiscoveryFixture, opts wdSessionOpts) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sessionID, headID := uuid.New(), uuid.New()
	createdAt := opts.createdAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, device_id, worktree_id, task_id, title, status,
				pending_turn_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)`,
			sessionID, f.workspace, f.agentID,
			nullablePGUUID(opts.deviceID), nullablePGUUID(opts.worktreeID), nullablePGUUID(opts.taskID),
			"Work discovery "+sessionID.String()[:8], opts.status,
			pendingAt(opts.pending), createdAt,
		); err != nil {
			return err
		}
		if opts.head {
			if _, err := tx.Exec(ctx, `
				INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1, $2, $3, 'user', 'completed')`,
				headID, sessionID, f.workspace,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id = $2 WHERE id = $1`, sessionID, headID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	return sessionID, headID
}

func pendingAt(set bool) pgtype.Timestamptz {
	if !set {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}
}

func nullablePGUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func wdScope(f *workDiscoveryFixture, deviceID uuid.UUID) db.Scope {
	ws := f.workspace
	return db.Scope{DeviceID: &deviceID, WorkspaceID: &ws}
}

// wdWait calls WaitForWork and fails on RPC error.
func wdWait(t *testing.T, client interface {
	WaitForWork(context.Context, *connect.Request[hubv1.WaitForWorkRequest]) (*connect.Response[hubv1.WaitForWorkResponse], error)
}, timeout, limit int32) []*hubv1.SessionWork {
	t.Helper()
	resp, err := client.WaitForWork(context.Background(), connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds: timeout,
		Limit:          limit,
	}))
	if err != nil {
		t.Fatalf("WaitForWork(timeout=%d, limit=%d): %v", timeout, limit, err)
	}
	return resp.Msg.GetWork()
}

// wdExpectNone asserts the long-poll times out with no work. timeout 1 keeps
// the negative cases fast while still exercising the wait loop.
func wdExpectNone(t *testing.T, client interface {
	WaitForWork(context.Context, *connect.Request[hubv1.WaitForWorkRequest]) (*connect.Response[hubv1.WaitForWorkResponse], error)
}) {
	t.Helper()
	started := time.Now()
	work := wdWait(t, client, 1, 1)
	elapsed := time.Since(started)
	if len(work) != 0 {
		t.Fatalf("expected no work, got %+v", work)
	}
	if elapsed < 900*time.Millisecond {
		t.Fatalf("WaitForWork returned before the 1s timeout: %s", elapsed)
	}
}
