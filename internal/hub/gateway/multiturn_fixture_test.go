package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

// multiturnFixture seeds an isolated workspace for the multi-turn session
// integration tests. Every test gets its own workspace so prior mutations cannot
// leak between cases.
type multiturnFixture struct {
	userID    uuid.UUID
	workspace uuid.UUID
	otherUser uuid.UUID
	otherWS   uuid.UUID
	deviceID  uuid.UUID
	device2ID uuid.UUID

	agentID    uuid.UUID
	worktreeID uuid.UUID // leased by activeSession
	freeWTID   uuid.UUID // free; used by pendingSession
	closeWTID  uuid.UUID // free; used by closeSession

	headMessage uuid.UUID

	// waitingSession is idle (waiting_input, no pending turn).
	waitingSession uuid.UUID
	// pendingSession is waiting_input with pending_turn_at set.
	pendingSession uuid.UUID
	// acquireSession is idle with no pending turn and a free worktree.
	acquireSession uuid.UUID
	// activeSession is executing with epoch 5 and a live lease.
	activeSession uuid.UUID
	// approvalSession waits for tool approval with epoch 6.
	approvalSession uuid.UUID
	// completedSession is terminal.
	completedSession uuid.UUID
	// queuedSession never started.
	queuedSession uuid.UUID
	// brokeSession is idle with an exhausted budget.
	brokeSession uuid.UUID
	// closeSession is idle, bound to taskID on the board.
	closeSession uuid.UUID

	taskID    uuid.UUID
	boardID   uuid.UUID
	activeCol uuid.UUID
	doneCol   uuid.UUID

	// attachments keyed by scenario.
	attachments map[string]uuid.UUID
}

const (
	attachVerifiedPNG = "verified_png"
	attachVerifiedPDF = "verified_pdf"
	attachPending     = "pending"
	attachDeleted     = "deleted"
	attachBadMIME     = "bad_mime"
	attachOversized   = "oversized"
	attachCrossWS     = "cross_workspace"
)

func seedMultiTurnFixture(t *testing.T, sysPool *pgxpool.Pool) *multiturnFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := &multiturnFixture{
		userID:           uuid.Must(uuid.NewV7()),
		workspace:        uuid.Must(uuid.NewV7()),
		otherUser:        uuid.Must(uuid.NewV7()),
		otherWS:          uuid.Must(uuid.NewV7()),
		deviceID:         uuid.Must(uuid.NewV7()),
		device2ID:        uuid.Must(uuid.NewV7()),
		agentID:          uuid.Must(uuid.NewV7()),
		worktreeID:       uuid.Must(uuid.NewV7()),
		freeWTID:         uuid.Must(uuid.NewV7()),
		closeWTID:        uuid.Must(uuid.NewV7()),
		headMessage:      uuid.Must(uuid.NewV7()),
		waitingSession:   uuid.Must(uuid.NewV7()),
		pendingSession:   uuid.Must(uuid.NewV7()),
		acquireSession:   uuid.Must(uuid.NewV7()),
		activeSession:    uuid.Must(uuid.NewV7()),
		approvalSession:  uuid.Must(uuid.NewV7()),
		completedSession: uuid.Must(uuid.NewV7()),
		queuedSession:    uuid.Must(uuid.NewV7()),
		brokeSession:     uuid.Must(uuid.NewV7()),
		closeSession:     uuid.Must(uuid.NewV7()),
		taskID:           uuid.Must(uuid.NewV7()),
		boardID:          uuid.Must(uuid.NewV7()),
		activeCol:        uuid.Must(uuid.NewV7()),
		doneCol:          uuid.Must(uuid.NewV7()),
		attachments:      make(map[string]uuid.UUID),
	}
	provID := uuid.Must(uuid.NewV7())
	modelID := uuid.Must(uuid.NewV7())
	readyCol := uuid.Must(uuid.NewV7())
	for _, key := range []string{attachVerifiedPNG, attachVerifiedPDF, attachPending, attachDeleted, attachBadMIME, attachOversized, attachCrossWS} {
		f.attachments[key] = uuid.Must(uuid.NewV7())
	}

	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $3, 'Multi-turn Alice', 'owner'),
				($2, $4, 'Multi-turn Other', 'owner')`,
				[]any{f.userID, f.otherUser,
					"multiturn-alice-" + f.userID.String() + "@example.invalid",
					"multiturn-other-" + f.otherUser.String() + "@example.invalid"}},
			{`INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'multiturn-ws', $3, 'team'),
				($2, 'multiturn-other-ws', $4, 'team')`,
				[]any{f.workspace, f.otherWS, f.userID, f.otherUser}},
			{`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'), ($2, $4, 'owner')`,
				[]any{f.workspace, f.otherWS, f.userID, f.otherUser}},
			{`INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $2, 'multiturn-node', 'server_node', $3),
				($4, $5, 'multiturn-node-2', 'server_node', $3)`,
				[]any{f.deviceID, "fp-" + f.deviceID.String(), f.userID, f.device2ID, "fp-" + f.device2ID.String()}},
			{`INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute'), ($3, $2, 'execute')`,
				[]any{f.deviceID, f.workspace, f.device2ID}},
			{`INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
				[]any{provID, "multiturn-" + provID.String()}},
			{`INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'multiturn-model', 'Multi-turn Model', 8192, 2048)`,
				[]any{modelID, provID}},
			{`INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $2, 'multiturn-agent', $3, true)`,
				[]any{f.agentID, f.workspace, modelID}},
			{`INSERT INTO worktrees (id, workspace_id, device_id, name, local_path, branch_name, base_branch, base_commit_sha) VALUES
				($1, $4, $5, 'mt-leased', '/tmp/mt-leased', 'agent/mt-leased', 'main', repeat('a', 40)),
				($2, $4, $5, 'mt-free', '/tmp/mt-free', 'agent/mt-free', 'main', repeat('b', 40)),
				($3, $4, $5, 'mt-close', '/tmp/mt-close', 'agent/mt-close', 'main', repeat('c', 40))`,
				[]any{f.worktreeID, f.freeWTID, f.closeWTID, f.workspace, f.deviceID}},
			{`INSERT INTO task_boards (id, workspace_id, name, automation) VALUES
				($1, $2, 'Multi-turn Board', '{"auto_move_on_session_complete":true,"completion_column":"Done"}'::jsonb)`,
				[]any{f.boardID, f.workspace}},
			{`INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default) VALUES
				($1, $2, $5, 'In Progress', 'active', 1000, true),
				($3, $2, $5, 'Done', 'done', 2000, false),
				($4, $2, $5, 'Ready', 'ready', 3000, false)`,
				[]any{f.activeCol, f.boardID, f.doneCol, readyCol, f.workspace}},
			// Task first with no active session (the FK cycle is resolved by the
			// update below, mirroring session_execution_claim's write order).
			{`INSERT INTO tasks (id, board_id, column_id, title, position, assignee_agent_id, worktree_id)
				VALUES ($1, $2, $3, 'Multi-turn close task', 1000, $4, $5)`,
				[]any{f.taskID, f.boardID, f.activeCol, f.agentID, f.closeWTID}},
		}
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt.q, stmt.args...); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (
				id, workspace_id, agent_id, device_id, worktree_id, status,
				head_message_id, max_budget_usd, spent_usd, execution_fencing_token,
				execution_started_at, execution_deadline_at, pending_turn_at, task_id
			) VALUES
				($1, $9, $10, $11, $12, 'waiting_input', NULL, 10, 0, NULL, NULL, NULL, NULL, NULL),
				($2, $9, $10, $11, $13, 'waiting_input', NULL, 10, 0, NULL, NULL, NULL, clock_timestamp(), NULL),
				($3, $9, $10, $11, $12, 'active', NULL, 10, 0, 5, clock_timestamp(), clock_timestamp() + interval '5 minutes', NULL, NULL),
				($4, $9, $10, $11, NULL, 'waiting_approval', NULL, 10, 0, 6, clock_timestamp(), clock_timestamp() + interval '5 minutes', NULL, NULL),
				($5, $9, $10, $11, NULL, 'completed', NULL, 10, 0, NULL, NULL, NULL, NULL, NULL),
				($6, $9, $10, $11, NULL, 'queued', NULL, 10, 0, NULL, NULL, NULL, NULL, NULL),
				($7, $9, $10, $11, NULL, 'waiting_input', NULL, 1, 1, NULL, NULL, NULL, NULL, NULL),
				($8, $9, $10, $11, $14, 'waiting_input', NULL, 10, 0, NULL, NULL, NULL, NULL, $15),
				($16, $9, $10, $11, $13, 'waiting_input', NULL, 10, 0, NULL, NULL, NULL, NULL, NULL)`,
			f.waitingSession, f.pendingSession, f.activeSession, f.approvalSession,
			f.completedSession, f.queuedSession, f.brokeSession, f.closeSession,
			f.workspace, f.agentID, f.deviceID, f.worktreeID,
			f.freeWTID, f.closeWTID, f.taskID, f.acquireSession,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1, $2, $3, 'user', 'completed')`,
			f.headMessage, f.waitingSession, f.workspace,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (message_id, session_id, workspace_id, seq_index, block_type, content)
			VALUES ($1, $2, $3, 0, 'text', 'initial prompt')`,
			f.headMessage, f.waitingSession, f.workspace,
		); err != nil {
			return err
		}
		// sessions.head_message_id has a composite (id, workspace) FK to
		// messages, so the row can only be linked after the message exists.
		if _, err := tx.Exec(ctx, `
			UPDATE sessions SET head_message_id = $2 WHERE id = $1`,
			f.waitingSession, f.headMessage,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tasks SET active_session_id = $2 WHERE id = $1`,
			f.taskID, f.closeSession,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE worktrees SET lease_session_id = $2, lease_device_id = $3,
				lease_expires_at = now() + interval '5 minutes', fencing_token = 5
			WHERE id = $1`,
			f.worktreeID, f.activeSession, f.deviceID,
		); err != nil {
			return err
		}

		// Attachments. Verified rows are the only ones AppendUserMessage accepts;
		// the rest prove each rejection path.
		insertAttachment := func(key string, ws uuid.UUID, status, mime string, size int64, deleted bool) error {
			var verifiedAt, deletedAt *time.Time
			now := time.Now().UTC()
			if status == "verified" {
				verifiedAt = &now
			}
			if deleted {
				deletedAt = &now
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO attachments (
					id, workspace_id, kind, filename, mime_type, size_bytes, sha256,
					storage_backend, storage_uri, upload_status, verified_at, deleted_at
				) VALUES ($1, $2, 'user_upload', $3, $4, $5, repeat('a', 64), 'local', $6, $7, $8, $9)`,
				f.attachments[key], ws, key+"-"+f.attachments[key].String()+".bin", mime, size,
				"/objects/"+f.attachments[key].String(), status, verifiedAt, deletedAt,
			)
			return err
		}
		if err := insertAttachment(attachVerifiedPNG, f.workspace, "verified", "image/png", 1024, false); err != nil {
			return err
		}
		if err := insertAttachment(attachVerifiedPDF, f.workspace, "verified", "application/pdf", 2048, false); err != nil {
			return err
		}
		if err := insertAttachment(attachPending, f.workspace, "pending", "image/png", 1024, false); err != nil {
			return err
		}
		if err := insertAttachment(attachDeleted, f.workspace, "verified", "image/png", 1024, true); err != nil {
			return err
		}
		if err := insertAttachment(attachBadMIME, f.workspace, "verified", "text/plain", 1024, false); err != nil {
			return err
		}
		if err := insertAttachment(attachOversized, f.workspace, "verified", "image/png", 20*1024*1024+1, false); err != nil {
			return err
		}
		return insertAttachment(attachCrossWS, f.otherWS, "verified", "image/png", 1024, false)
	})
	if err != nil {
		t.Fatalf("seed multi-turn fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.workspace, f.otherWS})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, provID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.deviceID, f.device2ID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.userID, f.otherUser})
			return nil
		})
	})
	return f
}

// startMultiTurnServer starts the gateway with one fixed actor scope and returns
// the control client plus the server (for broker/topic assertions).
func startMultiTurnServer(t *testing.T, pool *pgxpool.Pool, scope db.Scope, board *orchestrator.BoardService) (hubv1connect.HubControlServiceClient, *Server) {
	t.Helper()
	var boardFinalizer SessionFinalizer
	if board != nil {
		boardFinalizer = board
	}
	srv, err := NewServer(ServerConfig{
		Pool:           pool,
		Board:          boardFinalizer,
		ScopeExtractor: func(context.Context) (db.Scope, bool) { return scope, true },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(srv))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return hubv1connect.NewHubControlServiceClient(ts.Client(), ts.URL), srv
}

func mustNewBoard(t *testing.T, appPool *pgxpool.Pool) *orchestrator.BoardService {
	t.Helper()
	board, err := orchestrator.NewBoardService(appPool)
	if err != nil {
		t.Fatalf("NewBoardService: %v", err)
	}
	return board
}

// newWaitingSession inserts an extra idle session in the fixture workspace so a
// mutating subtest does not disturb the shared fixture rows.
func (f *multiturnFixture) newWaitingSession(t *testing.T, sysPool *pgxpool.Pool, status string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := uuid.Must(uuid.NewV7())
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, device_id, status, max_budget_usd)
			VALUES ($1, $2, $3, $4, $5, 10)`,
			id, f.workspace, f.agentID, f.deviceID, status,
		)
		return err
	}); err != nil {
		t.Fatalf("insert %s session: %v", status, err)
	}
	return id
}
