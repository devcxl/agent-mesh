package builtin

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

type builtinFixture struct {
	userID    uuid.UUID
	wsID      uuid.UUID
	provider  uuid.UUID
	modelID   uuid.UUID
	agentID   uuid.UUID
	sessionID uuid.UUID
	terminal  uuid.UUID
}

func seedBuiltinFixture(t *testing.T, sysPool *pgxpool.Pool) builtinFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := builtinFixture{
		userID: uuid.New(), wsID: uuid.New(), provider: uuid.New(),
		modelID: uuid.New(), agentID: uuid.New(), sessionID: uuid.New(), terminal: uuid.New(),
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Builtin Owner', 'owner')`, f.userID, "builtin-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name) VALUES ($1, 'builtin-ws')`, f.wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'owner')`, f.wsID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.provider, "builtin-prov-"+f.provider.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, 'builtin-model', 'Builtin Model', 8192, 2048)`, f.modelID, f.provider); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, 'builtin-agent', $3, true)`, f.agentID, f.wsID, f.modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sessions
			(id, workspace_id, agent_id, max_budget_usd, status, execution_fencing_token)
			VALUES ($1, $3, $4, 5.000000, 'active', 7), ($2, $3, $4, 5.000000, 'completed', 7)`,
			f.sessionID, f.terminal, f.wsID, f.agentID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed builtin fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, f.agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.provider)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})
	return f
}

func (f builtinFixture) scopeCtx() context.Context {
	user, ws := f.userID, f.wsID
	return WithScope(context.Background(), db.Scope{UserID: &user, WorkspaceID: &ws})
}

func newExecuteRequest(sessionID uuid.UUID, key, args string, fencing int64) *connect.Request[toolv1.ExecuteBuiltinRequest] {
	return connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId:      sessionID.String(),
		BuiltinKey:     "echo",
		ArgumentsJson:  args,
		IdempotencyKey: key,
		FencingToken:   fencing,
	})
}

func TestExecuteBuiltinFencingIdempotencyIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedBuiltinFixture(t, sysPool)

	e, err := NewExecutor(appPool, nil, WithSkipDefaultHandlers())
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	var calls atomic.Int64
	e.RegisterHandlerFunc("echo", func(_ context.Context, _ HandlerContext, args json.RawMessage) (HandlerResult, error) {
		calls.Add(1)
		return HandlerResult{ResultJSON: args}, nil
	})

	ctx := f.scopeCtx()
	req := newExecuteRequest(f.sessionID, "idem-echo-1", `{"b":2,"a":1}`, 7)
	resp, err := e.ExecuteBuiltin(ctx, req)
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if !resp.Msg.GetSuccess() || resp.Msg.GetDeduplicated() {
		t.Fatalf("unexpected first response: %+v", resp.Msg)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}

	// Same key and canonical-equivalent args is deduplicated without re-running the handler.
	replay, err := e.ExecuteBuiltin(ctx, newExecuteRequest(f.sessionID, "idem-echo-1", `{ "a": 1, "b": 2 }`, 7))
	if err != nil {
		t.Fatalf("replay execute: %v", err)
	}
	if !replay.Msg.GetDeduplicated() {
		t.Fatal("expected deduplicated replay")
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls after replay = %d, want 1", calls.Load())
	}

	// Reusing the key with different arguments is rejected.
	_, err = e.ExecuteBuiltin(ctx, newExecuteRequest(f.sessionID, "idem-echo-1", `{"a":9}`, 7))
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("conflicting key error = %v, want AlreadyExists", err)
	}

	// Stale fencing token is rejected before the handler runs.
	_, err = e.ExecuteBuiltin(ctx, newExecuteRequest(f.sessionID, "", `{"a":1}`, 6))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale fencing error = %v, want FailedPrecondition", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls after stale fencing = %d, want 1", calls.Load())
	}

	// Terminal sessions cannot execute builtins.
	_, err = e.ExecuteBuiltin(ctx, newExecuteRequest(f.terminal, "", `{}`, 7))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("terminal session error = %v, want FailedPrecondition", err)
	}

	// Unknown builtin keys are unimplemented before any DB work.
	_, err = e.ExecuteBuiltin(ctx, connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId: f.sessionID.String(), BuiltinKey: "no-such-tool", ArgumentsJson: `{}`,
	}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("unknown builtin error = %v, want Unimplemented", err)
	}

	// Missing workspace scope is rejected.
	user := f.userID
	noWS := WithScope(context.Background(), db.Scope{UserID: &user})
	_, err = e.ExecuteBuiltin(noWS, newExecuteRequest(f.sessionID, "", `{}`, 7))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing workspace error = %v, want InvalidArgument", err)
	}

	// In-progress idempotency rows surface Aborted.
	hash, err := ComputeBuiltinRequestHash(f.sessionID, "echo", []byte(`{"a":1}`))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO hub_idempotency_keys
			(workspace_id, idempotency_key, operation, request_hash, status, expires_at)
			VALUES ($1, 'idem-in-progress', 'builtin:echo', $2, 'in_progress', $3)`,
			f.wsID, hash, time.Now().Add(time.Hour))
		return err
	}); err != nil {
		t.Fatalf("insert in-progress key: %v", err)
	}
	_, err = e.ExecuteBuiltin(ctx, newExecuteRequest(f.sessionID, "idem-in-progress", `{"a":1}`, 7))
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("in-progress key error = %v, want Aborted", err)
	}
}
