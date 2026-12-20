package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/approval"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

type boundsFixture struct {
	userID      uuid.UUID
	workspaceID uuid.UUID
	deviceID    uuid.UUID
	providerID  uuid.UUID
	modelID     uuid.UUID
	agentID     uuid.UUID
	sessionID   uuid.UUID
	messageID   uuid.UUID
	checkpoint  uuid.UUID
	bigBlock    uuid.UUID
	mcpBlock    uuid.UUID
}

func seedBoundsFixture(t *testing.T, sysPool *pgxpool.Pool) boundsFixture {
	t.Helper()
	f := boundsFixture{
		userID: uuid.New(), workspaceID: uuid.New(), deviceID: uuid.New(),
		providerID: uuid.New(), modelID: uuid.New(), agentID: uuid.New(),
		sessionID: uuid.New(), messageID: uuid.New(), checkpoint: uuid.New(),
		bigBlock: uuid.New(), mcpBlock: uuid.New(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		stmts := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO users (id, email, display_name, system_role) VALUES ($1,$2,'Bounds Owner','owner')`,
				[]any{f.userID, "bounds-" + f.userID.String() + "@example.invalid"}},
			{`INSERT INTO workspaces (id, name, owner_user_id) VALUES ($1,'bounds-ws',$2)`,
				[]any{f.workspaceID, f.userID}},
			{`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1,$2,'owner')`,
				[]any{f.workspaceID, f.userID}},
			{`INSERT INTO devices (id, device_fingerprint, name, device_type, status) VALUES ($1,$2,'bounds-device','server_node','online')`,
				[]any{f.deviceID, "bounds-dev-" + f.deviceID.String()}},
			{`INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1,$2,'execute')`,
				[]any{f.deviceID, f.workspaceID}},
			{`INSERT INTO model_providers (id, name, provider_type, base_url) VALUES ($1,$2,'openai_compatible','https://example.invalid')`,
				[]any{f.providerID, "bounds-prov-" + f.providerID.String()}},
			{`INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens) VALUES ($1,$2,'bounds-model','Bounds Model',8192,2048)`,
				[]any{f.modelID, f.providerID}},
			{`INSERT INTO agents (id, workspace_id, name, model_id, is_default) VALUES ($1,$2,'bounds-agent',$3,true)`,
				[]any{f.agentID, f.workspaceID, f.modelID}},
			{`INSERT INTO sessions (id, workspace_id, agent_id, device_id, status, execution_fencing_token)
			  VALUES ($1,$2,$3,$4,'active',7)`,
				[]any{f.sessionID, f.workspaceID, f.agentID, f.deviceID}},
			{`INSERT INTO messages (id, session_id, workspace_id, role, status) VALUES ($1,$2,$3,'assistant','completed')`,
				[]any{f.messageID, f.sessionID, f.workspaceID}},
			{`UPDATE sessions SET head_message_id=$2, execution_deadline_at=clock_timestamp()+interval '15 minutes' WHERE id=$1`,
				[]any{f.sessionID, f.messageID}},
			{`INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			  VALUES ($1,$2,$3,$4,0,'tool_use','call-big','{"tool_name":"write_file","arguments":{"path":"big.txt","content":"x"}}'::jsonb)`,
				[]any{f.bigBlock, f.messageID, f.sessionID, f.workspaceID}},
			{`INSERT INTO message_blocks (id, message_id, session_id, workspace_id, seq_index, block_type, tool_call_id, payload)
			  VALUES ($1,$2,$3,$4,1,'tool_use','call-mcp','{"tool_name":"mcp__bounds__big","arguments":{}}'::jsonb)`,
				[]any{f.mcpBlock, f.messageID, f.sessionID, f.workspaceID}},
			{`INSERT INTO checkpoints (id, session_id, message_id, git_tree_sha) VALUES ($1,$2,$3,'bounds-tree')`,
				[]any{f.checkpoint, f.sessionID, f.messageID}},
		}
		for _, stmt := range stmts {
			if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				return fmt.Errorf("%s: %w", stmt.sql[:min(len(stmt.sql), 60)], err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed bounds fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id=$1`, f.workspaceID)
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id=$1`, f.deviceID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id=$1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id=$1`, f.providerID)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id=$1`, f.userID)
			return nil
		})
	})
	return f
}

// TestMCPBoundsHelperProcess is a minimal stdio MCP server used by the large
// multi-part content integration test. It is inert unless re-executed with the
// explicit env marker.
func TestMCPBoundsHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_BOUNDS_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 256*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(line, &req); err != nil || req.Method == "" || req.Method == "notifications/initialized" {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "bounds-helper", "version": "0.0.1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{
				"name":        "big",
				"description": "large multi-part output",
				"inputSchema": map[string]any{"type": "object"},
			}}}
		case "tools/call":
			partA := strings.Repeat("A", 30*1024)
			partB := strings.Repeat("B", 30*1024)
			partC := strings.Repeat("C", 30*1024)
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "PART-A:" + partA},
					{"type": "text", "text": "PART-B:" + partB},
					{"type": "text", "text": "PART-C:" + partC},
				},
				"isError": false,
			}
		default:
			b, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": json.RawMessage(req.ID),
				"error": map[string]any{"code": -32601, "message": "unknown method"},
			})
			fmt.Fprintln(os.Stdout, string(b))
			continue
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result})
		fmt.Fprintln(os.Stdout, string(b))
	}
	os.Exit(0)
}

func startBoundsMCPHost(t *testing.T) *mcp.Host {
	t.Helper()
	host := mcp.NewHost(mcp.HostConfig{DefaultTimeout: 10 * time.Second, AllowUnsandboxed: true})
	t.Cleanup(func() { _ = host.Close() })
	cfg := mcp.ServerConfig{
		Name:           "bounds",
		Transport:      mcp.TransportStdio,
		Command:        os.Args[0],
		Args:           []string{"-test.run=TestMCPBoundsHelperProcess"},
		Env:            map[string]string{"GO_WANT_MCP_BOUNDS_HELPER": "1"},
		WorktreeDir:    t.TempDir(),
		Timeout:        10 * time.Second,
		DisableSandbox: true,
	}
	if err := host.AddServer(cfg); err != nil {
		t.Fatalf("add mcp server: %v", err)
	}
	if err := host.Start(context.Background(), cfg.Name); err != nil {
		t.Fatalf("start mcp server: %v", err)
	}
	return host
}

// TestApprovalExecutionBoundsIntegration proves a real claim-protocol flow
// (CreateApprovalBatch v1 -> ResolveApproval -> Claim -> Complete) stores
// completions instead of leaving claims stuck when the tool produced >1 MiB
// local FullOutput or >64 KiB multi-part MCP joined content/metadata.
func TestApprovalExecutionBoundsIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedBoundsFixture(t, sysPool)
	ctx := context.Background()
	scope := db.Scope{
		UserID:      &f.userID,
		DeviceID:    &f.deviceID,
		WorkspaceID: &f.workspaceID,
	}
	svc, err := approval.NewService(approval.ServiceConfig{
		Pool: appPool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) {
			return scope, true
		},
	})
	if err != nil {
		t.Fatalf("new approval service: %v", err)
	}
	client := startApprovalClient(t, svc)
	userScope := db.Scope{
		UserID:      &f.userID,
		WorkspaceID: &f.workspaceID,
	}
	userSvc, err := approval.NewService(approval.ServiceConfig{
		Pool: appPool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) {
			return userScope, true
		},
	})
	if err != nil {
		t.Fatalf("new user approval service: %v", err)
	}
	userClient := startApprovalClient(t, userSvc)

	const bigArgs = `{"path":"big.txt","content":"x"}`
	const mcpArgs = `{}`
	bigFP, err := protocol.RedactedJSONFingerprint([]byte(bigArgs))
	if err != nil {
		t.Fatal(err)
	}
	mcpFP, err := protocol.RedactedJSONFingerprint([]byte(mcpArgs))
	if err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId: f.workspaceID.String(), SessionId: f.sessionID.String(),
		CheckpointId: f.checkpoint.String(), ExpectedGitTreeSha: "bounds-tree", ExpectedFencingToken: 7,
		ExecutionClaimProtocolVersion: approval.ExecutionClaimProtocolVersion,
		Items: []*hubv1.ApprovalItemInput{
			{MessageBlockId: f.bigBlock.String(), ToolName: "write_file", ArgumentsSnapshotJson: bigArgs},
			{MessageBlockId: f.mcpBlock.String(), ToolName: "mcp__bounds__big", ArgumentsSnapshotJson: mcpArgs},
		},
	}))
	if err != nil {
		t.Fatalf("CreateApprovalBatch: %v", err)
	}
	if len(created.Msg.GetApprovals()) != 2 {
		t.Fatalf("approvals = %d, want 2", len(created.Msg.GetApprovals()))
	}
	bigApprovalID := created.Msg.GetApprovals()[0].GetId()
	mcpApprovalID := created.Msg.GetApprovals()[1].GetId()
	for _, approvalID := range []string{bigApprovalID, mcpApprovalID} {
		resolved, err := userClient.ResolveApproval(ctx, connect.NewRequest(&hubv1.ResolveApprovalRequest{
			WorkspaceId: f.workspaceID.String(), ApprovalId: approvalID,
			Decision:       hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED,
			DecisionNote:   "approved for bounds integration",
			IdempotencyKey: "bounds-resolve-" + approvalID,
		}))
		if err != nil || !resolved.Msg.GetWonCas() {
			t.Fatalf("ResolveApproval(%s) = %+v err=%v", approvalID, resolved, err)
		}
	}

	// The node re-acquires the next execution epoch before claiming approved
	// executions (claim fencing must strictly advance past the approval epoch).
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sessions SET execution_fencing_token=8 WHERE id=$1`, f.sessionID)
		return err
	}); err != nil {
		t.Fatalf("advance session epoch: %v", err)
	}
	journal := newHubExecutionJournal(client, f.workspaceID.String(), f.sessionID.String(), func() int64 { return 8 })

	bigClaim, bigState, err := journal.ClaimExecution(ctx, runtime.ExecutionClaim{
		ApprovalID: bigApprovalID, ToolCallID: "call-big", BlockID: f.bigBlock.String(),
		ToolName: "write_file", ArgumentsFingerprint: bigFP,
	})
	if err != nil || bigState != runtime.ClaimCreated || bigClaim.Status != "claimed" {
		t.Fatalf("claim big execution = %+v state=%v err=%v", bigClaim, bigState, err)
	}
	mcpClaim, mcpState, err := journal.ClaimExecution(ctx, runtime.ExecutionClaim{
		ApprovalID: mcpApprovalID, ToolCallID: "call-mcp", BlockID: f.mcpBlock.String(),
		ToolName: "mcp__bounds__big", ArgumentsFingerprint: mcpFP,
	})
	if err != nil || mcpState != runtime.ClaimCreated || mcpClaim.Status != "claimed" {
		t.Fatalf("claim mcp execution = %+v state=%v err=%v", mcpClaim, mcpState, err)
	}

	// 1. >1 MiB local FullOutput is clamped node-side, stored as completed with
	// truncated=true, and the model-visible result stays bounded.
	oversized := runtime.ToolResult{
		Content:    "big-tool-ok",
		FullOutput: strings.Repeat("X", protocol.ApprovalExecutionFullOutputLimit+8192),
		IsError:    false,
		Metadata: map[string]any{
			"detail": strings.Repeat("M", protocol.ApprovalExecutionMetadataLimit+1024),
		},
	}
	persistedBig, err := journal.CompleteExecution(ctx, bigApprovalID, oversized)
	if err != nil {
		t.Fatalf("CompleteExecution big output: %v", err)
	}
	if !persistedBig.Truncated {
		t.Fatal("big completion not marked truncated")
	}
	if len(persistedBig.FullOutput) > protocol.ApprovalExecutionFullOutputLimit {
		t.Fatalf("persisted full output len = %d, want <= %d", len(persistedBig.FullOutput), protocol.ApprovalExecutionFullOutputLimit)
	}
	if len(persistedBig.Content) > protocol.ApprovalExecutionContentLimit {
		t.Fatalf("model-visible content len = %d, want <= %d", len(persistedBig.Content), protocol.ApprovalExecutionContentLimit)
	}
	if meta := persistedBig.Metadata["truncated"]; meta != true {
		t.Fatalf("persisted metadata marker = %+v", persistedBig.Metadata)
	}
	assertClaimCompletedResult(t, sysPool, bigApprovalID, protocol.ApprovalExecutionFullOutputLimit, protocol.ApprovalExecutionContentLimit)

	// 2. Real multi-part MCP output (>64 KiB joined) goes through the adapter
	// and completion path without leaving a claimed/ambiguous claim.
	host := startBoundsMCPHost(t)
	adapter := &toolExecutorAdapter{
		mcpHost:  host,
		mcpTools: map[string]mcpToolRef{"mcp__bounds__big": {server: "bounds", tool: "big"}},
	}
	mcpResult, err := adapter.Execute(ctx, runtime.ToolCall{
		ToolCallID: "call-mcp", ToolName: "mcp__bounds__big", ArgumentsJSON: mcpArgs,
		MessageBlockID: f.mcpBlock.String(), Approved: true, ApprovalID: mcpApprovalID,
	})
	if err != nil {
		t.Fatalf("execute MCP tool: %v", err)
	}
	if !strings.Contains(mcpResult.Content, "PART-A:") || !mcpResult.Truncated {
		t.Fatalf("adapter MCP result = len:%d truncated:%v", len(mcpResult.Content), mcpResult.Truncated)
	}
	if len(mcpResult.Content) > protocol.ApprovalExecutionContentLimit {
		t.Fatalf("adapter content len = %d, want <= %d", len(mcpResult.Content), protocol.ApprovalExecutionContentLimit)
	}
	persistedMCP, err := journal.CompleteExecution(ctx, mcpApprovalID, mcpResult)
	if err != nil {
		t.Fatalf("CompleteExecution MCP output: %v", err)
	}
	if !persistedMCP.Truncated || len(persistedMCP.Content) > protocol.ApprovalExecutionContentLimit {
		t.Fatalf("persisted MCP result = len:%d truncated:%v", len(persistedMCP.Content), persistedMCP.Truncated)
	}
	if !strings.Contains(persistedMCP.Content, "PART-A:") || !strings.Contains(persistedMCP.Content, "truncated") {
		t.Fatalf("persisted MCP content is not the bounded model result: %q", persistedMCP.Content[:min(len(persistedMCP.Content), 120)])
	}
	assertClaimCompletedResult(t, sysPool, mcpApprovalID, protocol.ApprovalExecutionFullOutputLimit, protocol.ApprovalExecutionContentLimit)
}

func assertClaimCompletedResult(t *testing.T, pool *pgxpool.Pool, approvalID string, maxFull, maxContent int) {
	t.Helper()
	var status, raw string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, result::text FROM approval_execution_claims WHERE approval_id=$1`, approvalID,
	).Scan(&status, &raw); err != nil {
		t.Fatalf("query claim result: %v", err)
	}
	if status != "completed" {
		t.Fatalf("claim status = %q, want completed (not claimed/in-flight)", status)
	}
	var stored struct {
		Content    string `json:"content"`
		FullOutput string `json:"full_output"`
		Truncated  bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatalf("decode stored result: %v", err)
	}
	if !stored.Truncated {
		t.Fatal("stored result is not marked truncated")
	}
	if len(stored.Content) > maxContent || len(stored.FullOutput) > maxFull {
		t.Fatalf("stored result exceeds limits: content=%d full=%d", len(stored.Content), len(stored.FullOutput))
	}
}
