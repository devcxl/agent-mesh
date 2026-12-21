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

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	hubapproval "github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type builtinFixture struct {
	userID    uuid.UUID
	wsID      uuid.UUID
	provider  uuid.UUID
	modelID   uuid.UUID
	agentID   uuid.UUID
	sessionID uuid.UUID
	terminal  uuid.UUID
	toolID    uuid.UUID
}

func seedBuiltinFixture(t *testing.T, sysPool *pgxpool.Pool) builtinFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := builtinFixture{
		userID: uuid.New(), wsID: uuid.New(), provider: uuid.New(),
		modelID: uuid.New(), agentID: uuid.New(), sessionID: uuid.New(), terminal: uuid.New(),
		toolID: uuid.New(),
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
		// Every builtin handler must have a catalog row now that authorization
		// is fail-closed.
		if _, err := tx.Exec(ctx, `
			INSERT INTO tools (id, workspace_id, name, description, tool_type, risk_level, execution_target, builtin_key)
			VALUES ($1, NULL, 'echo', 'test echo', 'builtin', 'safe', 'hub', 'echo')`, f.toolID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO agent_tools (agent_id, tool_id, approval_policy)
			VALUES ($1, $2, 'auto')`, f.agentID, f.toolID); err != nil {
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
			_, _ = tx.Exec(ctx, `DELETE FROM tools WHERE id = $1`, f.toolID)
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
	return auth.WithScope(context.Background(), db.Scope{UserID: &user, WorkspaceID: &ws})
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
	noWS := auth.WithScope(context.Background(), db.Scope{UserID: &user})
	_, err = e.ExecuteBuiltin(noWS, newExecuteRequest(f.sessionID, "", `{}`, 7))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing workspace error = %v, want InvalidArgument", err)
	}

	// In-progress idempotency rows surface Aborted.
	hash, err := ComputeBuiltinRequestHashForCaller(f.sessionID, "echo", []byte(`{"a":1}`), "user:"+f.userID.String(), "")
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

func TestExecuteBuiltinFailClosedAndApprovalReplay(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedBuiltinFixture(t, sysPool)

	e, err := NewExecutor(appPool, nil, WithSkipDefaultHandlers())
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	var calls atomic.Int64
	handler := func(_ context.Context, _ HandlerContext, args json.RawMessage) (HandlerResult, error) {
		calls.Add(1)
		return HandlerResult{ResultJSON: args}, nil
	}
	e.RegisterHandlerFunc("echo", handler)
	e.RegisterHandlerFunc("rogue", handler)

	ctx := f.scopeCtx()

	// Uncatalogued handlers fail closed even when registered in-process.
	_, err = e.ExecuteBuiltin(ctx, connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId: f.sessionID.String(), BuiltinKey: "rogue", ArgumentsJson: `{}`, FencingToken: 7,
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("uncatalogued builtin error = %v, want PermissionDenied", err)
	}

	// Device-bound approval execution fixture: checkpoint/tree/epoch bindings
	// plus a claimed Hub execution row owned by the executing device.
	devID := uuid.New()
	msgID, blockID, checkpointID := uuid.New(), uuid.New(), uuid.New()
	const treeSHA = "builtin-tree-1"
	approvalID := uuid.New()
	argsFP, fpErr := protocol.RedactedJSONFingerprint([]byte(`{"a":1,"b":2}`))
	if fpErr != nil {
		t.Fatal(fpErr)
	}
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, status)
			VALUES ($1, $2, 'builtin-approval-dev', 'server_node', 'online')`, devID, "builtin-approval-dev-"+devID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1,$2,'execute')`, devID, f.wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET device_id=$2 WHERE id=$1`, f.sessionID, devID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, role) VALUES ($1, $2, 'assistant')`, msgID, f.sessionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.sessionID, msgID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_id, tool_call_id)
			VALUES ($1, $2, 0, 'tool_use', $3, 'call-1')`, blockID, msgID, f.toolID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO checkpoints (id, session_id, message_id, git_tree_sha) VALUES ($1,$2,$3,$4)`,
			checkpointID, f.sessionID, msgID, treeSHA); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_tools SET approval_policy = 'require_approval' WHERE agent_id = $1 AND tool_id = $2`,
			f.agentID, f.toolID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals
				(id, workspace_id, session_id, message_block_id, tool_id, tool_name, arguments_snapshot, status,
				 checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at)
			VALUES ($1, $2, $3, $4, $5, 'echo', '{"a":1,"b":2}'::jsonb, 'approved', $6, $7, 5, now() + interval '10 minutes')`,
			approvalID, f.wsID, f.sessionID, blockID, f.toolID, checkpointID, treeSHA); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO approval_execution_claims (
				approval_id, workspace_id, session_id, device_id, message_block_id,
				tool_call_id, tool_name, arguments_fingerprint, status
			) VALUES ($1,$2,$3,$4,$5,'call-1','echo',$6,'claimed')`,
			approvalID, f.wsID, f.sessionID, devID, blockID, argsFP)
		return err
	}); err != nil {
		t.Fatalf("seed approval execution fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `UPDATE sessions SET device_id=NULL WHERE id=$1`, f.sessionID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id=$1`, devID)
			return nil
		})
	})
	user := f.userID
	ws := f.wsID
	approvalCtx := auth.WithScope(context.Background(), db.Scope{DeviceID: &devID, UserID: &user, WorkspaceID: &ws})

	approvalReq := func(args string) *connect.Request[toolv1.ExecuteBuiltinRequest] {
		return connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
			SessionId:      f.sessionID.String(),
			BuiltinKey:     "echo",
			ArgumentsJson:  args,
			MessageBlockId: blockID.String(),
			FencingToken:   7,
		})
	}

	// Arguments that differ from the approved snapshot are rejected.
	if _, err := e.ExecuteBuiltin(approvalCtx, approvalReq(`{"a":9}`)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("argument mismatch error = %v, want PermissionDenied", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran despite argument mismatch: %d", calls.Load())
	}

	// The approved arguments execute exactly once.
	if _, err := e.ExecuteBuiltin(approvalCtx, approvalReq(`{ "b": 2, "a": 1 }`)); err != nil {
		t.Fatalf("approved execute: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}
	// Replaying the same approval is rejected.
	if _, err := e.ExecuteBuiltin(approvalCtx, approvalReq(`{"a":1,"b":2}`)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("approval replay error = %v, want PermissionDenied", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler re-ran on approval replay: %d", calls.Load())
	}

	// Cross-tool replay: an approval issued for another tool must not authorize echo.
	crossBlock := uuid.New()
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_id, tool_call_id)
			VALUES ($1, $2, 1, 'tool_use', $3, 'call-2')`, crossBlock, msgID, f.toolID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals
				(id, workspace_id, session_id, message_block_id, tool_id, tool_name, arguments_snapshot, status,
				 checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, 'other_tool', '{"a":1,"b":2}'::jsonb, 'approved', $5, $6, 5, now() + interval '10 minutes')`,
			f.wsID, f.sessionID, crossBlock, f.toolID, checkpointID, treeSHA)
		return err
	}); err != nil {
		t.Fatalf("seed cross-tool approval: %v", err)
	}
	crossReq := approvalReq(`{"a":1,"b":2}`)
	crossReq.Msg.MessageBlockId = crossBlock.String()
	if _, err := e.ExecuteBuiltin(approvalCtx, crossReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-tool approval error = %v, want PermissionDenied", err)
	}

	// modified_approved executes only the human-modified arguments. Follow the
	// real claim-protocol flow: batch-style authorized claim bound to the
	// original args snapshot -> ResolveApproval(MODIFIED_APPROVED) rebinds it
	// -> ClaimApprovalExecution claims the modified identity.
	modifiedBlock, modifiedApprovalID := uuid.New(), uuid.New()
	originalFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"a":1,"b":2}`))
	modifiedFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"a":5}`))
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_id, tool_call_id, payload)
			VALUES ($1, $2, 2, 'tool_use', $3, 'call-3', '{"tool_name":"echo","arguments":{"a":1,"b":2}}'::jsonb)`,
			modifiedBlock, msgID, f.toolID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tool_approvals
				(id, workspace_id, session_id, message_block_id, tool_id, tool_name, arguments_snapshot,
				 status, checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at)
			VALUES ($1, $2, $3, $4, $5, 'echo', '{"a":1,"b":2}'::jsonb,
				'pending', $6, $7, 5, now() + interval '10 minutes')`,
			modifiedApprovalID, f.wsID, f.sessionID, modifiedBlock, f.toolID, checkpointID, treeSHA); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO approval_execution_claims (
				approval_id, workspace_id, session_id, device_id, message_block_id,
				tool_call_id, tool_name, arguments_fingerprint, status
			) VALUES ($1,$2,$3,$4,$5,'call-3','echo',$6,'authorized')`,
			modifiedApprovalID, f.wsID, f.sessionID, devID, modifiedBlock, originalFP)
		return err
	}); err != nil {
		t.Fatalf("seed modified approval: %v", err)
	}
	approvalSvc, err := hubapproval.NewService(hubapproval.ServiceConfig{Pool: appPool})
	if err != nil {
		t.Fatalf("new approval service: %v", err)
	}
	approvalScopeCtx := auth.WithScope(context.Background(), db.Scope{
		DeviceID: &devID, UserID: &user, WorkspaceID: &ws,
	})
	resolveScopeCtx := auth.WithScope(context.Background(), db.Scope{
		UserID: &user, WorkspaceID: &ws,
	})
	if _, err := approvalSvc.ResolveApproval(resolveScopeCtx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
		WorkspaceId: f.wsID.String(), ApprovalId: modifiedApprovalID.String(),
		Decision:              hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED,
		ModifiedArgumentsJson: `{"a":5}`,
		IdempotencyKey:        "builtin-modified-" + modifiedApprovalID.String(),
	})); err != nil {
		t.Fatalf("resolve modified approval: %v", err)
	}
	if _, err := approvalSvc.ClaimApprovalExecution(approvalScopeCtx, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId: f.wsID.String(), SessionId: f.sessionID.String(), ApprovalId: modifiedApprovalID.String(),
		MessageBlockId: modifiedBlock.String(), ToolCallId: "call-3", ToolName: "echo",
		ArgumentsFingerprint: modifiedFP, FencingToken: 7,
	})); err != nil {
		t.Fatalf("claim modified approval execution: %v", err)
	}
	modifiedReq := approvalReq(`{"a":5}`)
	modifiedReq.Msg.MessageBlockId = modifiedBlock.String()
	if _, err := e.ExecuteBuiltin(approvalCtx, modifiedReq); err != nil {
		t.Fatalf("modified-approved execute: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("handler calls after modified execute = %d, want 2", calls.Load())
	}
	originalReq := approvalReq(`{"a":1,"b":2}`)
	originalReq.Msg.MessageBlockId = modifiedBlock.String()
	if _, err := e.ExecuteBuiltin(approvalCtx, originalReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("original args against modified approval = %v, want PermissionDenied", err)
	}
}

func TestExecuteBuiltinApprovalRequiresBindingsAndClaim(t *testing.T) {
	cases := []struct {
		name         string
		unbound      bool
		expected     int64
		claim        string // "", authorized, claimed
		moveHead     bool
		mismatchCall bool
		wantCode     connect.Code
		wantCalled   int64
	}{
		{name: "unbound legacy approval", unbound: true, expected: 0, claim: "claimed", wantCode: connect.CodeFailedPrecondition},
		{name: "stale approval epoch", expected: 7, claim: "claimed", wantCode: connect.CodeFailedPrecondition},
		{name: "missing claim row", expected: 5, claim: "", wantCode: connect.CodeFailedPrecondition},
		{name: "authorized but unclaimed", expected: 5, claim: "authorized", wantCode: connect.CodeFailedPrecondition},
		{name: "superseded branch head", expected: 5, claim: "claimed", moveHead: true, wantCode: connect.CodeFailedPrecondition},
		{name: "mismatched claim tool call id", expected: 5, claim: "claimed", mismatchCall: true, wantCode: connect.CodeFailedPrecondition},
		{name: "valid claimed approval", expected: 5, claim: "claimed", wantCalled: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sysPool, appPool := db.OpenTestPools(t)
			f := seedBuiltinFixture(t, sysPool)
			e, err := NewExecutor(appPool, nil, WithSkipDefaultHandlers())
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int64
			e.RegisterHandlerFunc("echo", func(_ context.Context, _ HandlerContext, args json.RawMessage) (HandlerResult, error) {
				calls.Add(1)
				return HandlerResult{ResultJSON: args}, nil
			})
			devID := uuid.New()
			msgID, blockID, checkpointID, approvalID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			const treeSHA = "builtin-bind-tree"
			argsFP, _ := protocol.RedactedJSONFingerprint([]byte(`{"a":1,"b":2}`))
			if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `
					INSERT INTO devices (id, device_fingerprint, name, device_type, status)
					VALUES ($1, $2, 'builtin-bind-dev', 'server_node', 'online')`, devID, "builtin-bind-"+devID.String()); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1,$2,'execute')`, devID, f.wsID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE sessions SET device_id=$2 WHERE id=$1`, f.sessionID, devID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, role) VALUES ($1,$2,'assistant')`, msgID, f.sessionID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.sessionID, msgID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO message_blocks (id, message_id, seq_index, block_type, tool_id, tool_call_id)
					VALUES ($1,$2,0,'tool_use',$3,'call-bind')`, blockID, msgID, f.toolID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO checkpoints (id, session_id, message_id, git_tree_sha) VALUES ($1,$2,$3,$4)`,
					checkpointID, f.sessionID, msgID, treeSHA); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE agent_tools SET approval_policy='require_approval' WHERE agent_id=$1 AND tool_id=$2`, f.agentID, f.toolID); err != nil {
					return err
				}
				var cp, tree, fence any
				if !tc.unbound {
					cp, tree, fence = checkpointID, treeSHA, tc.expected
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO tool_approvals (
						id, workspace_id, session_id, message_block_id, tool_id, tool_name,
						arguments_snapshot, status, checkpoint_id, expected_git_tree_sha, expected_fencing_token, expires_at
					) VALUES ($1,$2,$3,$4,$5,'echo','{"a":1,"b":2}'::jsonb,'approved',$6,$7,$8, now()+interval '10 minutes')`,
					approvalID, f.wsID, f.sessionID, blockID, f.toolID, cp, tree, fence); err != nil {
					return err
				}
				if tc.claim != "" {
					if _, err := tx.Exec(ctx, `
						INSERT INTO approval_execution_claims (
							approval_id, workspace_id, session_id, device_id, message_block_id,
							tool_call_id, tool_name, arguments_fingerprint, status
						) VALUES ($1,$2,$3,$4,$5,'call-bind','echo',$6,$7)`,
						approvalID, f.wsID, f.sessionID, devID, blockID, argsFP, tc.claim); err != nil {
						return err
					}
					if tc.mismatchCall {
						if _, err := tx.Exec(ctx, `
							UPDATE approval_execution_claims SET tool_call_id='other-call'
							WHERE approval_id=$1`, approvalID); err != nil {
							return err
						}
					}
				}
				if tc.moveHead {
					nextMsg := uuid.New()
					if _, err := tx.Exec(ctx, `INSERT INTO messages (id, session_id, role) VALUES ($1,$2,'user')`, nextMsg, f.sessionID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE sessions SET head_message_id=$2 WHERE id=$1`, f.sessionID, nextMsg); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed case: %v", err)
			}
			t.Cleanup(func() {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
					_, _ = tx.Exec(ctx, `UPDATE sessions SET device_id=NULL WHERE id=$1`, f.sessionID)
					_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id=$1`, devID)
					return nil
				})
			})
			user, ws := f.userID, f.wsID
			scopeCtx := auth.WithScope(context.Background(), db.Scope{DeviceID: &devID, UserID: &user, WorkspaceID: &ws})
			_, err = e.ExecuteBuiltin(scopeCtx, connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
				SessionId: f.sessionID.String(), BuiltinKey: "echo", ArgumentsJson: `{"a":1,"b":2}`,
				MessageBlockId: blockID.String(), FencingToken: 7,
			}))
			if tc.wantCode != 0 {
				if connect.CodeOf(err) != tc.wantCode {
					t.Fatalf("ExecuteBuiltin error = %v, want %v", err, tc.wantCode)
				}
			} else if err != nil {
				t.Fatalf("ExecuteBuiltin: %v", err)
			}
			if calls.Load() != tc.wantCalled {
				t.Fatalf("handler calls = %d, want %d", calls.Load(), tc.wantCalled)
			}
		})
	}
}

func TestExecuteBuiltinCachedResponseEnforcesCurrentAuthorization(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedBuiltinFixture(t, sysPool)
	ctx := context.Background()

	dev1, dev2 := uuid.New(), uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, status) VALUES
				($1, 'builtin-dev-1', 'builtin-dev-1', 'server_node', 'online'),
				($2, 'builtin-dev-2', 'builtin-dev-2', 'server_node', 'online')`,
			dev1, dev2); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES
				($1, $3, 'execute'), ($2, $3, 'execute')`, dev1, dev2, f.wsID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET device_id = $2 WHERE id = $1`, f.sessionID, dev1)
		return err
	}); err != nil {
		t.Fatalf("seed builtin devices: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `UPDATE sessions SET device_id = NULL WHERE id = $1`, f.sessionID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, []uuid.UUID{dev1, dev2})
			return nil
		})
	})

	e, err := NewExecutor(appPool, nil, WithSkipDefaultHandlers())
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	e.RegisterHandlerFunc("echo", func(_ context.Context, _ HandlerContext, args json.RawMessage) (HandlerResult, error) {
		calls.Add(1)
		return HandlerResult{ResultJSON: args}, nil
	})
	scope := func(deviceID uuid.UUID) context.Context {
		ws := f.wsID
		return auth.WithScope(context.Background(), db.Scope{DeviceID: &deviceID, WorkspaceID: &ws})
	}

	key := "device-bound-replay"
	first, err := e.ExecuteBuiltin(scope(dev1), newExecuteRequest(f.sessionID, key, `{"a":1}`, 7))
	if err != nil || !first.Msg.GetSuccess() || first.Msg.GetDeduplicated() {
		t.Fatalf("first execute = %+v err=%v", first, err)
	}
	replay, err := e.ExecuteBuiltin(scope(dev1), newExecuteRequest(f.sessionID, key, `{"a":1}`, 7))
	if err != nil || !replay.Msg.GetDeduplicated() {
		t.Fatalf("same-device replay = %+v err=%v", replay, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want 1", calls.Load())
	}

	// Same workspace, different device, same idempotency key/args: denied.
	if _, err := e.ExecuteBuiltin(scope(dev2), newExecuteRequest(f.sessionID, key, `{"a":1}`, 7)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong-device cached replay error = %v, want PermissionDenied", err)
	}

	// Stale fencing token rejects even an otherwise-cached completed response.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token = 8 WHERE id = $1`, f.sessionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ExecuteBuiltin(scope(dev1), newExecuteRequest(f.sessionID, key, `{"a":1}`, 7)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("stale-fencing cached replay error = %v, want FailedPrecondition", err)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token = 7 WHERE id = $1`, f.sessionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Revoked/denied agent tool grant rejects cached replay.
	grantKey := "revoked-grant-replay"
	if _, err := e.ExecuteBuiltin(scope(dev1), newExecuteRequest(f.sessionID, grantKey, `{"b":2}`, 7)); err != nil {
		t.Fatalf("grant seed execute: %v", err)
	}
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE agent_tools SET approval_policy = 'deny' WHERE agent_id = $1 AND tool_id = $2`, f.agentID, f.toolID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ExecuteBuiltin(scope(dev1), newExecuteRequest(f.sessionID, grantKey, `{"b":2}`, 7)); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("revoked-grant cached replay error = %v, want PermissionDenied", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("handler calls after denied replays = %d, want 2", calls.Load())
	}
}
