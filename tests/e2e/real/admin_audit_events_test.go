package real_e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

const (
	e2eAuditArgumentSecret = "sk-realauditargument00000000000001"
	e2eAuditDecisionNote   = "SECRET_REAL_AUDIT_DECISION_NOTE"
	e2eAuditPayloadToken   = "ghp_realaudittaskpayloadtoken1234567"
)

// testAdminAuditEvents proves the read-only audit feed over the public listener:
// a real task creation event plus a seeded approval and moved event, with
// source/event filters, ordering, pagination, and no argument/note leakage.
func testAdminAuditEvents(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	owner := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	createdWS, err := owner.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E Admin Audit " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-admin-audit-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("create audit workspace: %v", err)
	}
	wsID := createdWS.Msg.GetWorkspace().GetId()
	if _, err := uuid.Parse(wsID); err != nil {
		t.Fatalf("created audit workspace id = %q: %v", wsID, err)
	}
	clients := newClients(f.publicURL, f.ownerCfg.AccessToken, wsID)

	board, err := clients.board.GetBoard(ctx, connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: wsID}))
	if err != nil {
		t.Fatalf("GetBoard audit workspace: %v", err)
	}
	columns := board.Msg.GetColumns()
	if len(columns) < 2 {
		t.Fatalf("audit workspace board has %d columns, want at least 2", len(columns))
	}
	fromColumnID, toColumnID := columns[0].GetId(), columns[1].GetId()

	// Real board fixture: CreateTask writes a `created` task_event through the
	// public listener.
	taskResp, err := clients.board.CreateTask(ctx, connect.NewRequest(&taskv1.CreateTaskRequest{
		WorkspaceId:    wsID,
		ColumnId:       fromColumnID,
		Title:          "Real E2E audit task",
		Description:    "created through the public board listener",
		IdempotencyKey: "real-e2e-audit-task-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateTask audit fixture: %v", err)
	}
	taskID := taskResp.Msg.GetTask().GetId()
	if _, err := uuid.Parse(taskID); err != nil {
		t.Fatalf("audit task id = %q: %v", taskID, err)
	}

	var ownerUserID uuid.UUID
	if err := f.h.adminPool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, f.ownerEmail).Scan(&ownerUserID); err != nil {
		t.Fatalf("read owner user id: %v", err)
	}

	b3AgentID := uuid.New()
	movedEventID := uuid.New()
	approvalID := uuid.New()
	sessionID, messageID, blockID := uuid.New(), uuid.New(), uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO agents (id, workspace_id, name, model_id, is_default)
		VALUES ($1, $2, $3, $4, false)`,
		b3AgentID, wsID, "real-e2e-audit-agent-"+b3AgentID.String()[:8], f.modelID); err != nil {
		t.Fatalf("seed audit agent: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO task_events (
			id, workspace_id, task_id, actor_type, actor_user_id, event_type,
			from_column_id, to_column_id, payload, created_at
		) VALUES ($1, $2, $3, 'user', $4, 'moved', $5, $6,
			$7::jsonb, now() - interval '2 minutes')`,
		movedEventID, wsID, taskID, ownerUserID, fromColumnID, toColumnID,
		`{"position":"2","api_key":"`+e2eAuditPayloadToken+`"}`); err != nil {
		t.Fatalf("seed audit moved event: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, task_id, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'completed', now() - interval '3 minutes', now() - interval '3 minutes')`,
		sessionID, wsID, b3AgentID, taskID); err != nil {
		t.Fatalf("seed audit session: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO messages (id, session_id, workspace_id, role, status, created_at)
		VALUES ($1, $2, $3, 'assistant', 'completed', now() - interval '3 minutes')`,
		messageID, sessionID, wsID); err != nil {
		t.Fatalf("seed audit message: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, workspace_id, seq_index, block_type, payload)
		VALUES ($1, $2, $3, 0, 'tool_use', '{}'::jsonb)`,
		blockID, messageID, wsID); err != nil {
		t.Fatalf("seed audit block: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO tool_approvals (
			id, workspace_id, session_id, message_block_id,
			requested_by_user_id, tool_name, arguments_snapshot, risk_reason,
			status, decision_note, decided_by_user_id,
			expires_at, created_at, decided_at
		) VALUES ($1, $2, $3, $4, $5, 'write_file', $6::jsonb,
			'writes a privileged file', 'approved', $7, $5,
			now() + interval '1 hour', now() - interval '3 minutes', now() - interval '1 minute')`,
		approvalID, wsID, sessionID, blockID, ownerUserID,
		`{"path":"/etc/shadow","token":"`+e2eAuditArgumentSecret+`"}`, e2eAuditDecisionNote); err != nil {
		t.Fatalf("seed audit approval: %v", err)
	}

	feed, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: wsID,
	}))
	if err != nil {
		t.Fatalf("public ListAuditEvents: %v", err)
	}
	if feed.Msg.GetTotalCount() != 3 || len(feed.Msg.GetEvents()) != 3 {
		t.Fatalf("audit feed = %d total=%d, want 3", len(feed.Msg.GetEvents()), feed.Msg.GetTotalCount())
	}
	events := feed.Msg.GetEvents()
	if events[0].GetEventType() != "created" || events[0].GetTaskId() != taskID ||
		events[0].GetSource() != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK {
		t.Fatalf("audit event[0] = %+v, want the real created task event", events[0])
	}
	if events[1].GetApprovalId() != approvalID.String() || events[1].GetEventType() != "approval.approved" ||
		events[1].GetSource() != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL {
		t.Fatalf("audit event[1] = %+v, want the approved approval", events[1])
	}
	if events[2].GetId() != movedEventID.String() || events[2].GetEventType() != "moved" {
		t.Fatalf("audit event[2] = %+v, want the seeded moved event", events[2])
	}
	if summary := events[1].GetSummary(); summary != "write_file: writes a privileged file" {
		t.Fatalf("approval summary = %q", summary)
	}
	if events[1].GetActorUserId() != ownerUserID.String() || events[1].GetPayloadJson() != "" {
		t.Fatalf("approval actor/payload = %q/%q", events[1].GetActorUserId(), events[1].GetPayloadJson())
	}
	if !strings.Contains(events[2].GetPayloadJson(), "[REDACTED]") || strings.Contains(events[2].GetPayloadJson(), e2eAuditPayloadToken) {
		t.Fatalf("moved payload was not redacted: %s", events[2].GetPayloadJson())
	}

	raw, err := protojson.Marshal(feed.Msg)
	if err != nil {
		t.Fatalf("marshal audit feed: %v", err)
	}
	for _, forbidden := range []string{e2eAuditArgumentSecret, e2eAuditDecisionNote, e2eAuditPayloadToken, "/etc/shadow"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("audit feed leaked %q: %s", forbidden, raw)
		}
	}

	// Source and event-type filters.
	approvalsOnly, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: wsID,
		Source:      []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL},
	}))
	if err != nil {
		t.Fatalf("public ListAuditEvents approvals only: %v", err)
	}
	if approvalsOnly.Msg.GetTotalCount() != 1 || approvalsOnly.Msg.GetEvents()[0].GetApprovalId() != approvalID.String() {
		t.Fatalf("approval filter = %+v", approvalsOnly.Msg.GetEvents())
	}
	movedOnly, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: wsID,
		EventType:   []string{"moved"},
	}))
	if err != nil {
		t.Fatalf("public ListAuditEvents moved only: %v", err)
	}
	if movedOnly.Msg.GetTotalCount() != 1 || movedOnly.Msg.GetEvents()[0].GetId() != movedEventID.String() {
		t.Fatalf("moved filter = %+v", movedOnly.Msg.GetEvents())
	}

	// Pagination across the merged sources.
	paged, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: wsID,
		Limit:       1,
		Offset:      1,
	}))
	if err != nil {
		t.Fatalf("public ListAuditEvents paged: %v", err)
	}
	if paged.Msg.GetTotalCount() != 3 || len(paged.Msg.GetEvents()) != 1 || paged.Msg.GetEvents()[0].GetApprovalId() != approvalID.String() {
		t.Fatalf("paged audit feed = %+v total=%d", paged.Msg.GetEvents(), paged.Msg.GetTotalCount())
	}

	// A header/body workspace mismatch is denied before the feed is read.
	if _, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.boot.WorkspaceID,
	})); connect.CodeOf(err) != connect.CodePermissionDenied && connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("cross-workspace audit read = %v, want a scope-mismatch denial", err)
	}
}
