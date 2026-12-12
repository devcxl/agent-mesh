package admin_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	auditApprovalArgumentSecret = "sk-auditapprovalargument0000000001"
	auditApprovalModifiedSecret = "sk-auditapprovalmodified0000000001"
	auditApprovalDecisionNote   = "SECRET_DECISION_NOTE_must_not_leak"
	auditTaskPayloadToken       = "ghp_audittaskpayloadtoken1234567890"
)

type auditSeedIDs struct {
	boardID      uuid.UUID
	backlogID    uuid.UUID
	activeID     uuid.UUID
	taskID       uuid.UUID
	otherBoardID uuid.UUID
	otherBacklog uuid.UUID
	otherActive  uuid.UUID
	otherTask    uuid.UUID
	created      uuid.UUID
	moved        uuid.UUID
	tagAdded     uuid.UUID
	approved     uuid.UUID
	pending      uuid.UUID
	rejected     uuid.UUID
	expired      uuid.UUID
	modified     uuid.UUID
	otherEvent   uuid.UUID
	otherApprv   uuid.UUID
}

// seedAuditFixtures writes deterministic task events and approvals for the
// fixture's two workspaces. The audit test owns these rows; fixture cleanup
// removes them by deleting both workspaces.
func seedAuditFixtures(t *testing.T, f *fixture, now time.Time) auditSeedIDs {
	t.Helper()
	ids := auditSeedIDs{
		boardID:    uuid.New(),
		backlogID:  uuid.New(),
		activeID:   uuid.New(),
		taskID:     uuid.New(),
		otherTask:  uuid.New(),
		created:    uuid.New(),
		moved:      uuid.New(),
		tagAdded:   uuid.New(),
		approved:   uuid.New(),
		pending:    uuid.New(),
		rejected:   uuid.New(),
		expired:    uuid.New(),
		modified:   uuid.New(),
		otherEvent: uuid.New(),
		otherApprv: uuid.New(),
	}
	err := db.WithSystemTx(context.Background(), f.sys, func(ctx context.Context, tx pgx.Tx) error {
		boardID, backlogID, activeID, err := ensureAuditBoardTx(ctx, tx, f.ws, ids.boardID, ids.backlogID, ids.activeID)
		if err != nil {
			return err
		}
		ids.boardID, ids.backlogID, ids.activeID = boardID, backlogID, activeID
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, workspace_id, board_id, column_id, title, position, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'Audit fixture task', 1, $5, $5)`,
			ids.taskID, f.ws, ids.boardID, ids.backlogID, now.Add(-time.Hour)); err != nil {
			return fmt.Errorf("insert audit task: %w", err)
		}

		otherBoard, otherBacklog, otherActive, err := ensureAuditBoardTx(ctx, tx, f.otherWS, uuid.New(), uuid.New(), uuid.New())
		if err != nil {
			return err
		}
		ids.otherBoardID, ids.otherBacklog, ids.otherActive = otherBoard, otherBacklog, otherActive
		if _, err := tx.Exec(ctx, `
			INSERT INTO tasks (id, workspace_id, board_id, column_id, title, position, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'Foreign audit task', 1, $5, $5)`,
			ids.otherTask, f.otherWS, ids.otherBoardID, ids.otherBacklog, now.Add(-time.Hour)); err != nil {
			return fmt.Errorf("insert foreign audit task: %w", err)
		}

		events := []struct {
			id       uuid.UUID
			event    string
			actor    string
			user     *uuid.UUID
			device   *uuid.UUID
			agent    *uuid.UUID
			fromCol  *uuid.UUID
			toCol    *uuid.UUID
			payload  []byte
			created  time.Time
			otherWS  bool
			taskID   uuid.UUID
			eventTyp string
		}{
			{ids.created, "created", "user", &f.member, nil, nil, nil, &ids.backlogID,
				[]byte(`{"title":"Audit fixture task","column_id":"` + ids.backlogID.String() + `","position":"1"}`),
				now.Add(-30 * time.Minute), false, ids.taskID, "created"},
			{ids.moved, "moved", "agent", nil, &f.deviceGranted, &f.agentID, &ids.backlogID, &ids.activeID,
				[]byte(`{"position":"2","api_key":"` + auditTaskPayloadToken + `"}`),
				now.Add(-20 * time.Minute), false, ids.taskID, "moved"},
			{ids.tagAdded, "tag_added", "user", &f.wsAdmin, nil, nil, nil, nil,
				[]byte(`{"tag_id":"` + uuid.NewString() + `","source":"user"}`),
				now.Add(-10 * time.Minute), false, ids.taskID, "tag_added"},
			{ids.otherEvent, "created", "user", &f.outsider, nil, nil, nil, nil,
				[]byte(`{"title":"Foreign audit task"}`),
				now.Add(-8 * time.Minute), true, ids.otherTask, "created"},
		}
		for _, ev := range events {
			ws := f.ws
			if ev.otherWS {
				ws = f.otherWS
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO task_events (
					id, workspace_id, task_id, actor_type, actor_agent_id, actor_device_id,
					actor_user_id, event_type, from_column_id, to_column_id, payload, created_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
				ev.id, ws, ev.taskID, ev.actor, ev.agent, ev.device, ev.user, ev.eventTyp,
				ev.fromCol, ev.toCol, ev.payload, ev.created); err != nil {
				return fmt.Errorf("insert task event %s: %w", ev.event, err)
			}
		}

		approvals := []struct {
			id        uuid.UUID
			status    string
			tool      string
			risk      string
			created   time.Time
			decidedAt *time.Time
			reqDevice *uuid.UUID
			reqUser   *uuid.UUID
			decDevice *uuid.UUID
			decUser   *uuid.UUID
			args      []byte
			modified  []byte
			decision  *string
			otherWS   bool
			agent     uuid.UUID
			device    uuid.UUID
		}{
			{ids.approved, "approved", "write_file", "writes outside the worktree",
				now.Add(-15 * time.Minute), timePtr(now.Add(-12 * time.Minute)), &f.deviceGranted, nil, nil, &f.wsAdmin,
				[]byte(`{"path":"/etc/hosts","token":"` + auditApprovalArgumentSecret + `"}`), nil, strPtr(auditApprovalDecisionNote),
				false, f.agentID, f.deviceGranted},
			{ids.pending, "pending", "shell", "runs arbitrary commands",
				now.Add(-5 * time.Minute), nil, &f.deviceGranted, nil, nil, nil,
				[]byte(`{"command":"rm -rf /tmp/audit","token":"` + auditApprovalArgumentSecret + `"}`), nil, nil,
				false, f.agentID, f.deviceGranted},
			{ids.rejected, "rejected", "delete_file", "deletes repository files",
				now.Add(-25 * time.Minute), timePtr(now.Add(-24 * time.Minute)), &f.deviceGranted, nil, nil, &f.wsAdmin,
				[]byte(`{"path":"README.md"}`), nil, strPtr(auditApprovalDecisionNote),
				false, f.agentID, f.deviceGranted},
			{ids.expired, "expired", "deploy", "releases to production",
				now.Add(-40 * time.Minute), nil, &f.deviceGranted, nil, nil, nil,
				[]byte(`{"environment":"prod"}`), nil, nil,
				false, f.agentID, f.deviceGranted},
			{ids.modified, "modified_approved", "edit_config", "modifies runtime config",
				now.Add(-50 * time.Minute), timePtr(now.Add(-49 * time.Minute)), &f.deviceGranted, nil, nil, &f.member,
				[]byte(`{"path":"config.yaml"}`), []byte(`{"path":"config.safe.yaml","secret":"` + auditApprovalModifiedSecret + `"}`),
				strPtr("approved with a safer path"), false, f.agentID, f.deviceGranted},
			{ids.otherApprv, "approved", "write_file", "foreign workspace approval",
				now.Add(-9 * time.Minute), timePtr(now.Add(-8 * time.Minute)), &f.deviceForeign, nil, nil, &f.outsider,
				[]byte(`{"path":"/etc/shadow","token":"` + auditApprovalArgumentSecret + `"}`), nil,
				strPtr(auditApprovalDecisionNote), true, f.globalAgentID, f.deviceForeign},
		}
		for _, ap := range approvals {
			ws, taskID := f.ws, ids.taskID
			if ap.otherWS {
				ws, taskID = f.otherWS, ids.otherTask
			}
			if err := insertAuditApprovalTx(ctx, tx, ws, taskID, ap.id, ap.status, ap.tool, ap.risk,
				ap.created, ap.decidedAt, ap.reqDevice, ap.reqUser, ap.decDevice, ap.decUser,
				ap.args, ap.modified, ap.decision, ap.agent, ap.device); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed audit fixtures: %v", err)
	}
	return ids
}

func ensureAuditBoardTx(
	ctx context.Context,
	tx pgx.Tx,
	wsID, boardID, backlogID, activeID uuid.UUID,
) (uuid.UUID, uuid.UUID, uuid.UUID, error) {
	err := tx.QueryRow(ctx, `
		INSERT INTO task_boards (id, workspace_id, name)
		VALUES ($1, $2, 'Audit Board')
		ON CONFLICT (workspace_id) DO UPDATE SET updated_at = now()
		RETURNING id`, boardID, wsID).Scan(&boardID)
	if err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("ensure audit board: %w", err)
	}
	for _, col := range []struct {
		id       uuid.UUID
		name     string
		category string
		position string
	}{
		{backlogID, "Audit Backlog", "backlog", "1"},
		{activeID, "Audit Active", "active", "2"},
	} {
		if err := tx.QueryRow(ctx, `
			INSERT INTO task_columns (id, board_id, workspace_id, name, category, position)
			VALUES ($1, $2, $3, $4, $5, $6::numeric(20,10))
			ON CONFLICT (board_id, name) DO UPDATE SET category = excluded.category
			RETURNING id`, col.id, boardID, wsID, col.name, col.category, col.position).Scan(&col.id); err != nil {
			return uuid.Nil, uuid.Nil, uuid.Nil, fmt.Errorf("ensure audit column %s: %w", col.name, err)
		}
		if col.name == "Audit Backlog" {
			backlogID = col.id
		} else {
			activeID = col.id
		}
	}
	return boardID, backlogID, activeID, nil
}

func insertAuditApprovalTx(
	ctx context.Context,
	tx pgx.Tx,
	wsID, taskID, approvalID uuid.UUID,
	status, tool, risk string,
	created time.Time,
	decidedAt *time.Time,
	reqDevice, reqUser, decDevice, decUser *uuid.UUID,
	args, modified []byte,
	decision *string,
	agentID, deviceID uuid.UUID,
) error {
	sessionID, messageID, blockID := uuid.New(), uuid.New(), uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO sessions (id, workspace_id, agent_id, task_id, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'completed', $5, $5)`,
		sessionID, wsID, agentID, taskID, created); err != nil {
		return fmt.Errorf("insert approval session: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO messages (id, session_id, workspace_id, device_id, role, status, created_at)
		VALUES ($1, $2, $3, $4, 'assistant', 'completed', $5)`,
		messageID, sessionID, wsID, deviceID, created); err != nil {
		return fmt.Errorf("insert approval message: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO message_blocks (id, message_id, workspace_id, seq_index, block_type, payload)
		VALUES ($1, $2, $3, 0, 'tool_use', '{}'::jsonb)`,
		blockID, messageID, wsID); err != nil {
		return fmt.Errorf("insert approval block: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tool_approvals (
			id, workspace_id, session_id, message_block_id,
			requested_by_device_id, requested_by_user_id,
			tool_name, arguments_snapshot, risk_reason, status,
			modified_arguments, decision_note,
			decided_by_device_id, decided_by_user_id,
			expires_at, created_at, decided_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10,
			$11::jsonb, $12, $13, $14, $15, $16, $17
		)`,
		approvalID, wsID, sessionID, blockID, reqDevice, reqUser, tool, args, risk, status,
		nullableJSON(modified), decision, decDevice, decUser, created.Add(time.Hour), created, decidedAt); err != nil {
		return fmt.Errorf("insert tool approval: %w", err)
	}
	return nil
}

func nullableJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func timePtr(t time.Time) *time.Time { return &t }

func strPtr(s string) *string { return &s }

func TestListAuditEventsUnionFiltersAndIsolation(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UTC().Add(-time.Second) // keep "to" bounds in the past
	ids := seedAuditFixtures(t, f, now)

	list := func(ctx context.Context, req *adminv1.ListAuditEventsRequest) *adminv1.ListAuditEventsResponse {
		t.Helper()
		resp, err := f.adminSvc.ListAuditEvents(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatalf("ListAuditEvents: %v", err)
		}
		return resp.Msg
	}

	all := list(f.ctxFor(f.member, &f.ws), &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String()})
	if all.GetTotalCount() != 8 || len(all.GetEvents()) != 8 {
		t.Fatalf("audit events = %d total=%d, want 3 task + 5 approval", len(all.GetEvents()), all.GetTotalCount())
	}
	wantOrder := []uuid.UUID{ids.pending, ids.tagAdded, ids.approved, ids.moved, ids.rejected, ids.created, ids.expired, ids.modified}
	for i, want := range wantOrder {
		if got := all.GetEvents()[i].GetId(); got != want.String() {
			t.Fatalf("event[%d] id = %s, want %s (order: %+v)", i, got, want, auditEventIDs(all.GetEvents()))
		}
	}

	byID := make(map[string]*adminv1.AuditEvent, len(all.GetEvents()))
	for _, ev := range all.GetEvents() {
		byID[ev.GetId()] = ev
		for _, foreign := range []uuid.UUID{ids.otherEvent, ids.otherApprv, ids.otherTask} {
			if ev.GetId() == foreign.String() || ev.GetTaskId() == foreign.String() {
				t.Fatalf("cross-tenant event leaked into workspace feed: %+v", ev)
			}
		}
	}

	created := byID[ids.created.String()]
	if created.GetSource() != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK || created.GetEventType() != "created" {
		t.Fatalf("created event = %+v", created)
	}
	if created.GetActorType() != "user" || created.GetActorUserId() != f.member.String() || created.GetActorDeviceId() != "" {
		t.Fatalf("created actor = type:%q user:%q device:%q", created.GetActorType(), created.GetActorUserId(), created.GetActorDeviceId())
	}
	if created.GetTaskId() != ids.taskID.String() || created.GetApprovalId() != "" {
		t.Fatalf("created ids = task:%q approval:%q", created.GetTaskId(), created.GetApprovalId())
	}
	if !strings.Contains(created.GetSummary(), "Audit Backlog") {
		t.Fatalf("created summary = %q, want column name", created.GetSummary())
	}
	if created.GetCreatedAt().AsTime().Sub(now.Add(-30*time.Minute)).Abs() > time.Millisecond {
		t.Fatalf("created_at = %s, want %s", created.GetCreatedAt().AsTime(), now.Add(-30*time.Minute))
	}

	moved := byID[ids.moved.String()]
	if moved.GetActorType() != "agent" || moved.GetActorDeviceId() != f.deviceGranted.String() || moved.GetActorAgentId() != f.agentID.String() {
		t.Fatalf("moved actor = %+v", moved)
	}
	if moved.GetSummary() != `moved from "Audit Backlog" to "Audit Active"` {
		t.Fatalf("moved summary = %q", moved.GetSummary())
	}
	if !strings.Contains(moved.GetPayloadJson(), "[REDACTED]") || strings.Contains(moved.GetPayloadJson(), auditTaskPayloadToken) {
		t.Fatalf("moved payload was not redacted: %s", moved.GetPayloadJson())
	}

	approved := byID[ids.approved.String()]
	if approved.GetSource() != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL || approved.GetEventType() != "approval.approved" {
		t.Fatalf("approved event = %+v", approved)
	}
	if approved.GetActorType() != "user" || approved.GetActorUserId() != f.wsAdmin.String() || approved.GetActorDeviceId() != "" {
		t.Fatalf("approved actor = type:%q user:%q device:%q", approved.GetActorType(), approved.GetActorUserId(), approved.GetActorDeviceId())
	}
	if approved.GetTaskId() != ids.taskID.String() || approved.GetApprovalId() != ids.approved.String() || approved.GetSessionId() == "" {
		t.Fatalf("approved ids = task:%q approval:%q session:%q", approved.GetTaskId(), approved.GetApprovalId(), approved.GetSessionId())
	}
	if approved.GetSummary() != "write_file: writes outside the worktree" || approved.GetPayloadJson() != "" {
		t.Fatalf("approved summary/payload = %q/%q", approved.GetSummary(), approved.GetPayloadJson())
	}

	if got := byID[ids.pending.String()].GetEventType(); got != "approval.created" {
		t.Fatalf("pending event_type = %q", got)
	}
	if got := byID[ids.pending.String()].GetActorDeviceId(); got != f.deviceGranted.String() {
		t.Fatalf("pending actor device = %q", got)
	}
	for id, want := range map[uuid.UUID]string{
		ids.rejected: "approval.rejected",
		ids.expired:  "approval.expired",
		ids.modified: "approval.modified_approved",
	} {
		if got := byID[id.String()].GetEventType(); got != want {
			t.Fatalf("approval %s event_type = %q, want %q", id, got, want)
		}
	}
	if got := byID[ids.expired.String()].GetActorType(); got != "system" {
		t.Fatalf("expired actor type = %q, want system", got)
	}

	// The wire projection must never contain approval arguments, modified
	// arguments, or decision notes.
	raw, err := protojson.Marshal(all)
	if err != nil {
		t.Fatalf("marshal audit response: %v", err)
	}
	for _, forbidden := range []string{
		auditApprovalArgumentSecret,
		auditApprovalModifiedSecret,
		auditApprovalDecisionNote,
		auditTaskPayloadToken,
		"/etc/hosts",
		"rm -rf /tmp/audit",
	} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("audit response leaked %q: %s", forbidden, raw)
		}
	}
	for _, ev := range all.GetEvents() {
		if ev.GetSource() == adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL && ev.GetPayloadJson() != "" {
			t.Fatalf("approval event %s carried payload %q", ev.GetId(), ev.GetPayloadJson())
		}
	}

	filters := []struct {
		name string
		req  *adminv1.ListAuditEventsRequest
		want int64
		ids  []uuid.UUID
	}{
		{"task source", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), Source: []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK}}, 3,
			[]uuid.UUID{ids.tagAdded, ids.moved, ids.created}},
		{"approval source", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), Source: []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL}}, 5,
			[]uuid.UUID{ids.pending, ids.approved, ids.rejected, ids.expired, ids.modified}},
		{"event type moved", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), EventType: []string{"moved"}}, 1, []uuid.UUID{ids.moved}},
		{"event type approval uppercase", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), EventType: []string{"APPROVAL.APPROVED"}}, 1, []uuid.UUID{ids.approved}},
		{"actor user", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), ActorUserId: f.wsAdmin.String()}, 3,
			[]uuid.UUID{ids.tagAdded, ids.approved, ids.rejected}},
		{"actor device", &adminv1.ListAuditEventsRequest{WorkspaceId: f.ws.String(), ActorDeviceId: f.deviceGranted.String()}, 2,
			[]uuid.UUID{ids.pending, ids.moved}},
		{"time window", &adminv1.ListAuditEventsRequest{
			WorkspaceId: f.ws.String(),
			From:        timestamppb.New(now.Add(-16 * time.Minute)),
			To:          timestamppb.New(now.Add(-9 * time.Minute)),
		}, 2, []uuid.UUID{ids.tagAdded, ids.approved}},
	}
	for _, tc := range filters {
		resp := list(f.ctxFor(f.viewer, &f.ws), tc.req)
		if resp.GetTotalCount() != tc.want || len(resp.GetEvents()) != int(tc.want) {
			t.Fatalf("%s: total=%d len=%d, want %d", tc.name, resp.GetTotalCount(), len(resp.GetEvents()), tc.want)
		}
		for i, want := range tc.ids {
			if resp.GetEvents()[i].GetId() != want.String() {
				t.Fatalf("%s: event[%d] = %s, want %s", tc.name, i, resp.GetEvents()[i].GetId(), want)
			}
		}
	}

	paged := list(f.ctxFor(f.viewer, &f.ws), &adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(), Limit: 2, Offset: 1,
	})
	if paged.GetTotalCount() != 8 || len(paged.GetEvents()) != 2 {
		t.Fatalf("paged total/len = %d/%d", paged.GetTotalCount(), len(paged.GetEvents()))
	}
	if paged.GetEvents()[0].GetId() != ids.tagAdded.String() || paged.GetEvents()[1].GetId() != ids.approved.String() {
		t.Fatalf("paged ids = %v, want tag_added then approved", auditEventIDs(paged.GetEvents()))
	}
}

func TestListAuditEventsAuthorization(t *testing.T) {
	f := newFixture(t)
	ids := seedAuditFixtures(t, f, time.Now().UTC().Add(-time.Second))

	// Viewer and member reads are allowed.
	for name, user := range map[string]uuid.UUID{"member": f.member, "viewer": f.viewer} {
		if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(user, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
			WorkspaceId: f.ws.String(),
		})); err != nil {
			t.Fatalf("%s audit read: %v", name, err)
		}
	}

	// Unauthenticated callers are denied before any read.
	if _, err := f.adminSvc.ListAuditEvents(context.Background(), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unauthenticated audit read = %v, want PermissionDenied", err)
	}

	// A foreign workspace member cannot read this tenant, even with a matching
	// header: there is no cross-workspace system-admin path in Phase B3.
	if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace audit read (mismatched body) = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.outsider, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign member audit read = %v, want PermissionDenied", err)
	}

	// The system owner is not a member of the other workspace, so the feed stays
	// tenant-scoped rather than global.
	if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.otherWS), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.otherWS.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("system-owner foreign audit read = %v, want PermissionDenied", err)
	}

	// Header/body mismatch is rejected before the membership check.
	if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.otherWS), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("scope-mismatch audit read = %v, want PermissionDenied", err)
	}

	// The other workspace's own owner sees only its own rows.
	other := mustListAudit(t, f, f.ctxFor(f.outsider, &f.otherWS), &adminv1.ListAuditEventsRequest{
		WorkspaceId: f.otherWS.String(),
	})
	if other.GetTotalCount() != 2 || len(other.GetEvents()) != 2 {
		t.Fatalf("foreign workspace audit total = %d, want 2", other.GetTotalCount())
	}
	for _, ev := range other.GetEvents() {
		if ev.GetId() != ids.otherEvent.String() && ev.GetId() != ids.otherApprv.String() {
			t.Fatalf("foreign workspace feed leaked workspace row %+v", ev)
		}
	}
}

func mustListAudit(
	t *testing.T,
	f *fixture,
	ctx context.Context,
	req *adminv1.ListAuditEventsRequest,
) *adminv1.ListAuditEventsResponse {
	t.Helper()
	resp, err := f.adminSvc.ListAuditEvents(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	return resp.Msg
}

func auditEventIDs(events []*adminv1.AuditEvent) []string {
	ids := make([]string, 0, len(events))
	for _, ev := range events {
		ids = append(ids, ev.GetId())
	}
	return ids
}
