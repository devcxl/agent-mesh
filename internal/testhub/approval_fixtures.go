package testhub

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
)

// ApprovalFixtures is a workspace/device/session/approval seed shared by
// approval and notification integration tests. Rows are removed on cleanup.
type ApprovalFixtures struct {
	AliceID   uuid.UUID
	BobID     uuid.UUID
	CarolID   uuid.UUID
	DaveID    uuid.UUID
	WsAID     uuid.UUID
	WsBID     uuid.UUID
	ExecDevID uuid.UUID
	RoDevID   uuid.UUID
	ProvID    uuid.UUID
	ModelID   uuid.UUID
	AgentAID  uuid.UUID
	AgentBID  uuid.UUID
	ToolAID   uuid.UUID
	TaskAID   uuid.UUID
	SessAID   uuid.UUID
	SessBID   uuid.UUID
	CpAID     uuid.UUID
	BlkA1     uuid.UUID
	BlkA2     uuid.UUID
	BlkB1     uuid.UUID
	AppBID    uuid.UUID
}

func SeedApprovalFixtures(t *testing.T, sysPool *pgxpool.Pool) ApprovalFixtures {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	f := ApprovalFixtures{
		AliceID:   uuid.New(),
		BobID:     uuid.New(),
		CarolID:   uuid.New(),
		DaveID:    uuid.New(),
		WsAID:     uuid.New(),
		WsBID:     uuid.New(),
		ExecDevID: uuid.New(),
		RoDevID:   uuid.New(),
		ProvID:    uuid.New(),
		ModelID:   uuid.New(),
		AgentAID:  uuid.New(),
		AgentBID:  uuid.New(),
		ToolAID:   uuid.New(),
		TaskAID:   uuid.New(),
		SessAID:   uuid.New(),
		SessBID:   uuid.New(),
		CpAID:     uuid.New(),
		BlkA1:     uuid.New(),
		BlkA2:     uuid.New(),
		BlkB1:     uuid.New(),
		AppBID:    uuid.New(),
	}
	boardAID := uuid.New()
	colAID := uuid.New()
	msgAID := uuid.New()
	msgBID := uuid.New()

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $5, 'Alice', 'owner'),
				($2, $6, 'Bob', 'member'),
				($3, $7, 'Carol', 'member'),
				($4, $8, 'Dave', 'member')`,
			f.AliceID, f.BobID, f.CarolID, f.DaveID,
			"alice-"+f.AliceID.String()+"@example.invalid",
			"bob-"+f.BobID.String()+"@example.invalid",
			"carol-"+f.CarolID.String()+"@example.invalid",
			"dave-"+f.DaveID.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
				($1, 'approval-ws-a', $3, 'team'),
				($2, 'approval-ws-b', $3, 'team')`,
			f.WsAID, f.WsBID, f.AliceID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $3, 'owner'),
				($2, $3, 'owner'),
				($1, $4, 'member'),
				($1, $5, 'viewer'),
				($2, $6, 'member')`,
			f.WsAID, f.WsBID, f.AliceID, f.BobID, f.CarolID, f.DaveID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, owner_user_id) VALUES
				($1, $3, 'exec-node', 'server_node', $5),
				($2, $4, 'ro-node', 'desktop', $6)`,
			f.ExecDevID, f.RoDevID,
			"fp-exec-"+f.ExecDevID.String(),
			"fp-ro-"+f.RoDevID.String(),
			f.AliceID, f.BobID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'),
				($2, $3, 'read_only')`,
			f.ExecDevID, f.RoDevID, f.WsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO model_providers (id, name, provider_type, base_url) VALUES
				($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.ProvID, "prov-"+f.ProvID.String(),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES
				($1, $2, 'm1', 'M1', 8192, 2048)`,
			f.ModelID, f.ProvID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES
				($1, $3, 'agent-a', $5, true),
				($2, $4, 'agent-b', $5, true)`,
			f.AgentAID, f.AgentBID, f.WsAID, f.WsBID, f.ModelID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tools (id, workspace_id, name, description, tool_type, risk_level, input_schema) VALUES
				($1, $2, 'bash', 'Run shell command', 'builtin', 'high', '{"type":"object","required":["command"],"additionalProperties":false,"properties":{"command":{"type":"string","minLength":1}}}')`,
			f.ToolAID, f.WsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_boards (id, workspace_id, name) VALUES
				($1, $2, 'Board A')`,
			boardAID, f.WsAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
				($1, $2, 'Ready', 'ready', 1000, true)`,
			colAID, boardAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, board_id, column_id, title, position) VALUES
				($1, $2, $3, 'Task A1', 1000)`,
			f.TaskAID, boardAID, colAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO sessions (id, workspace_id, agent_id, task_id, max_budget_usd, status, execution_fencing_token) VALUES
				($1, $3, $5, $7, 5.000000, 'active', 7),
				($2, $4, $6, NULL, 5.000000, 'active', 1)`,
			f.SessAID, f.SessBID, f.WsAID, f.WsBID, f.AgentAID, f.AgentBID, f.TaskAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO messages (id, session_id, role) VALUES
				($1, $3, 'assistant'),
				($2, $4, 'assistant')`,
			msgAID, msgBID, f.SessAID, f.SessBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_call_id, payload) VALUES
				($1, $4, 0, 'tool_use', 'call-a1', '{"tool_name":"bash","arguments":{"command":"echo sk-ant-api03-secretvalue1234567890"}}'),
				($2, $4, 1, 'tool_use', 'call-a2', '{"tool_name":"bash","arguments":{"command":"git status"}}'),
				($3, $5, 0, 'tool_use', 'call-b1', '{"tool_name":"bash","arguments":{"command":"echo b"}}')`,
			f.BlkA1, f.BlkA2, f.BlkB1, msgAID, msgBID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO checkpoints (id, session_id, message_id, git_tree_sha) VALUES
				($1, $2, $3, 'abc123tree')`,
			f.CpAID, f.SessAID, msgAID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals (id, session_id, message_block_id, tool_name, arguments_snapshot, expires_at) VALUES
				($1, $2, $3, 'bash', '{"command":"echo b"}', now() + interval '15 minutes')`,
			f.AppBID, f.SessBID, f.BlkB1,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed PG fixtures: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanCancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM notification_channels WHERE user_id = ANY($1)`, []uuid.UUID{f.AliceID, f.BobID, f.CarolID, f.DaveID})
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.WsAID, f.WsBID})
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.ModelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.ProvID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{f.ExecDevID, f.RoDevID})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{f.AliceID, f.BobID, f.CarolID, f.DaveID})
			return nil
		})
	})
	return f
}
