package orchestrator

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
)

// TestWorkspaceSessionLimitExcludesWaitingInputIntegration pins the concurrency
// accounting: waiting_input sessions are idle between turns and must not consume
// max_concurrent_sessions, while active ones still do.
func TestWorkspaceSessionLimitExcludesWaitingInputIntegration(t *testing.T) {
	sysPool, _ := db.OpenTestPools(t)
	ctx := context.Background()

	var (
		userID    = uuid.Must(uuid.NewV7())
		workspace = uuid.Must(uuid.NewV7())
		agentID   = uuid.Must(uuid.NewV7())
		provider  = uuid.Must(uuid.NewV7())
		modelID   = uuid.Must(uuid.NewV7())
	)
	seed := func(statuses ...string) {
		t.Helper()
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			for _, stmt := range []struct {
				q    string
				args []any
			}{
				{`INSERT INTO users (id, email, display_name, system_role) VALUES ($1, $2, 'Limit Owner', 'owner')`,
					[]any{userID, "limit-" + userID.String() + "@example.invalid"}},
				{`INSERT INTO workspaces (id, name, owner_user_id, workspace_mode, max_concurrent_sessions) VALUES ($1, 'limit-ws', $2, 'team', 1)`,
					[]any{workspace, userID}},
				{`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
					[]any{workspace, userID}},
				{`INSERT INTO model_providers (id, name, provider_type, base_url) VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
					[]any{provider, "limit-" + provider.String()}},
				{`INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES ($1, $2, 'limit-model', 'Limit Model', 8192, 2048)`,
					[]any{modelID, provider}},
				{`INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES ($1, $2, 'limit-agent', $3, true)`,
					[]any{agentID, workspace, modelID}},
			} {
				if _, err := tx.Exec(ctx, stmt.q, stmt.args...); err != nil {
					return err
				}
			}
			for _, status := range statuses {
				if _, err := tx.Exec(ctx, `
					INSERT INTO sessions (id, workspace_id, agent_id, status, max_budget_usd)
					VALUES ($1, $2, $3, $4, 10)`,
					uuid.Must(uuid.NewV7()), workspace, agentID, status,
				); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed limit fixture: %v", err)
		}
	}

	check := func() error {
		t.Helper()
		var limitErr error
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, capErr, err := admitSessionStartTx(ctx, tx, workspace, uuid.Nil, nil)
			if err != nil {
				return err
			}
			if capErr != nil {
				limitErr = connect.NewError(connect.CodeFailedPrecondition, capErr)
			}
			return nil
		}); err != nil {
			t.Fatalf("limit tx: %v", err)
		}
		return limitErr
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, workspace)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, provider)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
			return nil
		})
	})

	seed("waiting_input", "waiting_input", "waiting_input", "queued", "completed")
	if err := check(); err != nil {
		t.Fatalf("idle/queued/terminal sessions consumed the limit: %v", err)
	}

	if _, err := sysPool.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, status, max_budget_usd)
		VALUES ($1, $2, $3, 'active', 10)`,
		uuid.Must(uuid.NewV7()), workspace, agentID,
	); err != nil {
		t.Fatalf("insert active session: %v", err)
	}
	if err := check(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("active session bypassed the limit: %v", err)
	}

}
