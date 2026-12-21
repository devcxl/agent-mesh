package taskboard

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type taskGraphFixture struct {
	userID     uuid.UUID
	wsID       uuid.UUID
	otherWSID  uuid.UUID
	onlineDev  uuid.UUID
	offlineDev uuid.UUID
	roDev      uuid.UUID
	otherDev   uuid.UUID
	providerID uuid.UUID
	modelID    uuid.UUID
	agentID    uuid.UUID
	boardID    uuid.UUID
	otherBoard uuid.UUID
	cols       map[string]uuid.UUID
}

func seedTaskGraphFixture(t *testing.T, sysPool *pgxpool.Pool) taskGraphFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := taskGraphFixture{
		userID: uuid.New(), wsID: uuid.New(), otherWSID: uuid.New(),
		onlineDev: uuid.New(), offlineDev: uuid.New(), roDev: uuid.New(), otherDev: uuid.New(),
		providerID: uuid.New(), modelID: uuid.New(), agentID: uuid.New(),
		cols: map[string]uuid.UUID{},
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role) VALUES ($1, $2, 'Deps Owner', 'owner')`,
			f.userID, "deps-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, max_concurrent_sessions)
			VALUES ($1, 'deps-ws', $3, 'personal', 10), ($2, 'other-ws', $3, 'personal', 10)`, f.wsID, f.otherWSID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, f.wsID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, status, owner_user_id, max_concurrent_sessions)
			VALUES ($1,$5,'online-node','server_node','online',$8,4),
			       ($2,$6,'offline-node','server_node','offline',$8,4),
			       ($3,$7,'ro-node','desktop','online',$8,4),
			       ($4,$9,'other-node','server_node','online',$8,4)`,
			f.onlineDev, f.offlineDev, f.roDev, f.otherDev,
			"fp-online-"+f.onlineDev.String(), "fp-offline-"+f.offlineDev.String(),
			"fp-ro-"+f.roDev.String(), f.userID, "fp-other-"+f.otherDev.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
			($1,$5,'execute'), ($2,$5,'execute'), ($3,$5,'read_only'), ($4,$6,'execute')`,
			f.onlineDev, f.offlineDev, f.roDev, f.otherDev, f.wsID, f.otherWSID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url) VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.providerID, "deps-prov-"+f.providerID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, 'deps-model', 'Deps Model', 8192, 2048)`, f.modelID, f.providerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id, is_default, default_budget_usd)
			VALUES ($1, $2, 'deps-agent', $3, true, 3.000000)`, f.agentID, f.wsID, f.modelID); err != nil {
			return err
		}
		board, err := EnsureDefaultBoardTx(ctx, tx, f.wsID)
		if err != nil {
			return err
		}
		f.boardID = board
		otherBoard, err := EnsureDefaultBoardTx(ctx, tx, f.otherWSID)
		if err != nil {
			return err
		}
		f.otherBoard = otherBoard
		rows, err := tx.Query(ctx, `SELECT category, id FROM task_columns WHERE board_id = $1`, f.boardID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var cat string
			var id uuid.UUID
			if err := rows.Scan(&cat, &id); err != nil {
				return err
			}
			f.cols[cat] = id
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("seed deps fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.wsID, f.otherWSID})
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, f.agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.onlineDev, f.offlineDev, f.roDev, f.otherDev})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})
	return f
}

func (f taskGraphFixture) ctx() context.Context {
	user, ws := f.userID, f.wsID
	return auth.WithScope(context.Background(), db.Scope{UserID: &user, WorkspaceID: &ws})
}

func (f taskGraphFixture) actor() BoardActor {
	user := f.userID
	return BoardActor{ActorType: taskv1.ActorType_ACTOR_TYPE_USER, UserID: &user}
}

func taskGraphAddTask(t *testing.T, sysPool *pgxpool.Pool, f taskGraphFixture, title, category string, parent, preferred *uuid.UUID) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id := connectx.NewUUIDv7()
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position, parent_task_id, preferred_device_id)
			SELECT $1, $2, $3, $4, $5, 'P2', COALESCE(max(position), 0) + 1000, $6, $7
			FROM tasks WHERE column_id = $4 AND archived_at IS NULL`,
			id, f.boardID, f.wsID, f.cols[category], title, parent, preferred)
		return err
	})
	if err != nil {
		t.Fatalf("insert task %q: %v", title, err)
	}
	return id
}

func taskGraphMoveTask(t *testing.T, sysPool *pgxpool.Pool, f taskGraphFixture, taskID uuid.UUID, category string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tasks SET column_id = $2 WHERE id = $1`, taskID, f.cols[category])
		return err
	}); err != nil {
		t.Fatalf("move task: %v", err)
	}
}

func taskGraphSetDeviceStatus(t *testing.T, sysPool *pgxpool.Pool, deviceID uuid.UUID, status string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE devices SET status = $2 WHERE id = $1`, deviceID, status)
		return err
	}); err != nil {
		t.Fatalf("set device status: %v", err)
	}
}

func taskGraphScalar[T any](t *testing.T, sysPool *pgxpool.Pool, query string, args ...any) T {
	t.Helper()
	var out T
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&out)
	}); err != nil {
		t.Fatalf("scalar query: %v", err)
	}
	return out
}

func taskGraphNullableUUID(t *testing.T, sysPool *pgxpool.Pool, query string, args ...any) *uuid.UUID {
	t.Helper()
	var pgID pgtype.UUID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&pgID)
	}); err != nil {
		t.Fatalf("nullable uuid query: %v", err)
	}
	if !pgID.Valid {
		return nil
	}
	id := uuid.UUID(pgID.Bytes)
	return &id
}

func taskGraphNullableString(t *testing.T, sysPool *pgxpool.Pool, query string, args ...any) *string {
	t.Helper()
	var out *string
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&out)
	}); err != nil {
		t.Fatalf("nullable string query: %v", err)
	}
	return out
}

func taskGraphLatestEvent(t *testing.T, sysPool *pgxpool.Pool, taskID uuid.UUID) (string, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var eventType string
	var payload []byte
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT event_type, payload FROM task_events WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, taskID).Scan(&eventType, &payload)
	}); err != nil {
		t.Fatalf("latest event: %v", err)
	}
	return eventType, payload
}

type taskGraphRecordingPublisher struct {
	mu     sync.Mutex
	events []protocol.SSEEvent
}

func (p *taskGraphRecordingPublisher) Publish(_ context.Context, ev protocol.SSEEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
	return nil
}

func (p *taskGraphRecordingPublisher) Subscribe(_ context.Context, _ string) (<-chan protocol.SSEEvent, func(), error) {
	ch := make(chan protocol.SSEEvent)
	return ch, func() {}, nil
}

func (p *taskGraphRecordingPublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}
