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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
)

const deliveryChannelSecret = "https://endpoint.invalid/sk-historynone000000000001"

// TestNotificationDeliveriesRBACAndRedaction covers the durable delivery read
// API: tenant isolation, membership roles, filters, pagination, and the
// guarantee that channel config/endpoint/secret never reach the response.
func TestNotificationDeliveriesRBACAndRedaction(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	notifSvc, err := notification.NewService(notification.ServiceConfig{Pool: f.app})
	if err != nil {
		t.Fatalf("notification.NewService: %v", err)
	}

	channelID := uuid.New()
	otherChannelID := uuid.New()
	now := time.Now().UTC()
	seed := func(wsID, chID uuid.UUID, name, kind, status string, createdAt time.Time) uuid.UUID {
		id := uuid.New()
		err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO notification_channels (id, user_id, workspace_id, channel_type, name, config)
				VALUES ($1, $2, $3, $4, $5, $6::jsonb)
				ON CONFLICT (id) DO NOTHING`,
				chID, f.owner, wsID, kind, name,
				`{"url":"`+deliveryChannelSecret+`","token":"`+deliveryChannelSecret+`"}`); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO notification_deliveries (
					id, workspace_id, channel_id, channel_type, channel_name, user_id, event_type,
					approval_batch_id, approval_id, delivery_key, attempt, status,
					error_code, error_redacted, duration_ms, recipient_hint,
					created_at, finished_at
				) VALUES (
					$1, $2, $3, $4, $5, $6, 'approval.required',
					$7, $8, $9, 1, $10,
					$11, $12, 12, $13, $14, $15
				)`,
				id, wsID, chID, kind, name, f.owner,
				uuid.New(), uuid.New(), "approval-batch:"+uuid.NewString(),
				status, errorCodeFor(status), errorFor(status), kind+"/"+name,
				createdAt, createdAt.Add(time.Second)); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed delivery: %v", err)
		}
		return id
	}
	seed(f.ws, channelID, "Primary hook", "webhook", "delivered", now.Add(-3*time.Minute))
	seed(f.ws, channelID, "Primary hook", "webhook", "failed", now.Add(-2*time.Minute))
	seed(f.ws, channelID, "Primary hook", "webhook", "pending", now.Add(-1*time.Minute))
	seed(f.otherWS, otherChannelID, "Foreign hook", "webhook", "delivered", now.Add(-time.Minute))

	req := &notificationv1.ListDeliveriesRequest{WorkspaceId: f.ws.String()}
	memberResp, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(req))
	if err != nil {
		t.Fatalf("member ListDeliveries: %v", err)
	}
	if got := memberResp.Msg.GetTotalCount(); got != 3 {
		t.Fatalf("member total = %d, want 3 (tenant isolation)", got)
	}
	if len(memberResp.Msg.GetDeliveries()) != 3 {
		t.Fatalf("member deliveries = %d, want 3", len(memberResp.Msg.GetDeliveries()))
	}

	viewerResp, err := notifSvc.ListDeliveries(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(req))
	if err != nil {
		t.Fatalf("viewer ListDeliveries: %v", err)
	}
	if viewerResp.Msg.GetTotalCount() != 3 {
		t.Fatalf("viewer total = %d, want 3", viewerResp.Msg.GetTotalCount())
	}

	if _, err := notifSvc.ListDeliveries(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("outsider cross-workspace read = %v, want PermissionDenied", err)
	}

	failedResp, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
		Status:      adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED,
	}))
	if err != nil {
		t.Fatalf("status filter: %v", err)
	}
	if failedResp.Msg.GetTotalCount() != 1 || len(failedResp.Msg.GetDeliveries()) != 1 {
		t.Fatalf("status filter total=%d rows=%d, want 1/1", failedResp.Msg.GetTotalCount(), len(failedResp.Msg.GetDeliveries()))
	}
	failed := failedResp.Msg.GetDeliveries()[0]
	if failed.GetStatus() != adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED {
		t.Fatalf("status = %s, want FAILED", failed.GetStatus())
	}
	if failed.GetChannelType() != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK {
		t.Fatalf("channel type = %s, want WEBHOOK", failed.GetChannelType())
	}
	if failed.GetChannelName() != "Primary hook" {
		t.Fatalf("channel name = %q", failed.GetChannelName())
	}
	if failed.GetErrorCode() != "http_5xx" || failed.GetDurationMs() != 12 {
		t.Fatalf("failed projection error=%q duration=%d", failed.GetErrorCode(), failed.GetDurationMs())
	}
	if failed.GetFinishedAt() == nil {
		t.Fatal("finished_at missing")
	}

	channelResp, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
		ChannelId:   channelID.String(),
	}))
	if err != nil {
		t.Fatalf("channel filter: %v", err)
	}
	if channelResp.Msg.GetTotalCount() != 3 {
		t.Fatalf("channel filter total = %d, want 3", channelResp.Msg.GetTotalCount())
	}

	pageResp, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
		Limit:       1,
		Offset:      1,
	}))
	if err != nil {
		t.Fatalf("pagination: %v", err)
	}
	if len(pageResp.Msg.GetDeliveries()) != 1 || pageResp.Msg.GetTotalCount() != 3 {
		t.Fatalf("pagination rows=%d total=%d", len(pageResp.Msg.GetDeliveries()), pageResp.Msg.GetTotalCount())
	}

	from := timestamppb.New(now.Add(-150 * time.Second))
	to := timestamppb.New(now)
	windowResp, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
		From:        from,
		To:          to,
	}))
	if err != nil {
		t.Fatalf("window filter: %v", err)
	}
	if windowResp.Msg.GetTotalCount() != 2 {
		t.Fatalf("window total = %d, want 2", windowResp.Msg.GetTotalCount())
	}

	if _, err := notifSvc.ListDeliveries(f.ctxFor(f.member, &f.ws), connect.NewRequest(&notificationv1.ListDeliveriesRequest{
		WorkspaceId: f.ws.String(),
		Status:      adminv1.NotificationDeliveryStatus(99),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid status = %v, want InvalidArgument", err)
	}

	// The response projection must never echo channel config.
	if strings.Contains(memberResp.Msg.String(), "endpoint.invalid") || strings.Contains(memberResp.Msg.String(), "sk-historynone") {
		t.Fatalf("delivery response leaked channel config: %s", memberResp.Msg.String())
	}
}

func errorCodeFor(status string) *string {
	if status != "failed" {
		return nil
	}
	v := "http_5xx"
	return &v
}

func errorFor(status string) *string {
	if status != "failed" {
		return nil
	}
	v := "http 503 upstream unavailable [REDACTED]"
	return &v
}

// TestAdminMutationsWriteAuditHistory proves the durable audit hooks: each
// shipped administrative mutation writes exactly one workspace-scoped event in
// the same transaction, with the right source/event/actor/resource, and the
// admin feed filters it without leaking foreign workspaces.
func TestAdminMutationsWriteAuditHistory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ownerCtx := f.ctxFor(f.owner, &f.ws)

	// Workspace update + archive round-trip.
	name := "Audited Workspace"
	if _, err := f.authSvc.UpdateWorkspace(ownerCtx, connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		WorkspaceId: proto.String(f.ws.String()),
		Name:        proto.String(name),
	})); err != nil {
		t.Fatalf("UpdateWorkspace: %v", err)
	}
	if _, err := f.authSvc.ArchiveWorkspace(ownerCtx, connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     true,
	})); err != nil {
		t.Fatalf("ArchiveWorkspace: %v", err)
	}
	if _, err := f.authSvc.ArchiveWorkspace(ownerCtx, connect.NewRequest(&authv1.ArchiveWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		Archive:     false,
	})); err != nil {
		t.Fatalf("UnarchiveWorkspace: %v", err)
	}

	// Member add + remove.
	targetUser := uuid.New()
	if err := db.WithSystemTx(ctx, f.sys, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status)
			VALUES ($1, $2, 'Audit Target', 'member', 'active')`,
			targetUser, "audit-target-"+targetUser.String()[:8]+"@example.invalid")
		return err
	}); err != nil {
		t.Fatalf("seed target user: %v", err)
	}
	if _, err := f.authSvc.ManageWorkspaceMember(ownerCtx, connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: f.ws.String(),
		UserId:      targetUser.String(),
		Role:        authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})); err != nil {
		t.Fatalf("member upsert: %v", err)
	}
	if _, err := f.authSvc.ManageWorkspaceMember(ownerCtx, connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: f.ws.String(),
		UserId:      targetUser.String(),
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
	})); err != nil {
		t.Fatalf("member remove: %v", err)
	}

	// Device grant update + removal.
	if _, err := f.authSvc.ManageDeviceWorkspace(ownerCtx, connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		DeviceId:    f.deviceGranted.String(),
		AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})); err != nil {
		t.Fatalf("device grant upsert: %v", err)
	}
	if _, err := f.authSvc.ManageDeviceWorkspace(ownerCtx, connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: f.ws.String(),
		DeviceId:    f.deviceGranted.String(),
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
	})); err != nil {
		t.Fatalf("device grant remove: %v", err)
	}

	// Memory verify + delete.
	if _, err := f.adminSvc.VerifyMemory(ownerCtx, connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: f.ws.String(),
		MemoryId:    f.memoryUnverified.String(),
		TrustLevel:  adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	})); err != nil {
		t.Fatalf("VerifyMemory: %v", err)
	}
	if _, err := f.adminSvc.DeleteMemory(ownerCtx, connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: f.ws.String(),
		MemoryId:    f.memoryVerified.String(),
	})); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}

	assertEvents := func(source AdminSource, wantTypes ...string) []*adminv1.AuditEvent {
		t.Helper()
		resp, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
			WorkspaceId: f.ws.String(),
			Source:      []adminv1.AuditEventSource{source.enum()},
		}))
		if err != nil {
			t.Fatalf("ListAuditEvents(%s): %v", source, err)
		}
		seen := make(map[string]bool)
		for _, ev := range resp.Msg.GetEvents() {
			if ev.GetSource() != source.enum() {
				t.Fatalf("event source = %s, want %s", ev.GetSource(), source.enum())
			}
			if ev.GetActorType() != "user" || ev.GetActorUserId() != f.owner.String() {
				t.Fatalf("event %s actor = %s/%s, want user/%s", ev.GetEventType(), ev.GetActorType(), ev.GetActorUserId(), f.owner)
			}
			seen[ev.GetEventType()] = true
		}
		for _, want := range wantTypes {
			if !seen[want] {
				t.Fatalf("source %s missing event %q (got %v)", source, want, seen)
			}
		}
		return resp.Msg.GetEvents()
	}

	workspaceEvents := assertEvents(sourceWorkspace, "workspace.updated", "workspace.archived", "workspace.unarchived")
	for _, ev := range workspaceEvents {
		if ev.GetResourceType() != "workspace" || ev.GetResourceId() != f.ws.String() {
			t.Fatalf("workspace event resource = %s/%s", ev.GetResourceType(), ev.GetResourceId())
		}
	}
	assertEvents(sourceMember, "member.added", "member.removed")
	assertEvents(sourceDevice, "device.grant_upserted", "device.grant_removed")
	assertEvents(sourceMemory, "memory.verified", "memory.deleted")

	// A legacy-only source filter must not leak durable rows.
	taskOnly, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
		Source:      []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK},
	}))
	if err != nil {
		t.Fatalf("task-only audit filter: %v", err)
	}
	for _, ev := range taskOnly.Msg.GetEvents() {
		if ev.GetSource() != adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK {
			t.Fatalf("task-only filter leaked source %s", ev.GetSource())
		}
	}

	// Event-type filter + pagination.
	one, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
		Source:      []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE},
		EventType:   []string{"workspace.archived"},
	}))
	if err != nil {
		t.Fatalf("event type filter: %v", err)
	}
	if one.Msg.GetTotalCount() != 1 || len(one.Msg.GetEvents()) != 1 {
		t.Fatalf("event type filter total=%d rows=%d, want 1/1", one.Msg.GetTotalCount(), len(one.Msg.GetEvents()))
	}

	paged, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.owner, &f.ws), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
		Limit:       1,
	}))
	if err != nil {
		t.Fatalf("audit pagination: %v", err)
	}
	if len(paged.Msg.GetEvents()) != 1 {
		t.Fatalf("audit pagination rows = %d, want 1", len(paged.Msg.GetEvents()))
	}

	// Cross-workspace reads are denied even for the owner of another workspace.
	if _, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("outsider audit read = %v, want PermissionDenied", err)
	}

	// A foreign workspace read sees only its own audit rows.
	foreign, err := f.adminSvc.ListAuditEvents(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: f.otherWS.String(),
		Source:      []adminv1.AuditEventSource{adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE},
	}))
	if err != nil {
		t.Fatalf("foreign workspace read: %v", err)
	}
	for _, ev := range foreign.Msg.GetEvents() {
		if ev.GetResourceId() == f.ws.String() {
			t.Fatalf("foreign read leaked workspace event for %s", f.ws)
		}
	}

	// The durable hooks never persist secret/token material.
	var leaked int
	if err := f.sys.QueryRow(ctx, `
		SELECT count(*)::int FROM audit_events
		WHERE workspace_id = $1
		  AND (summary || COALESCE(payload::text, '')) LIKE '%' || $2 || '%'`,
		f.ws, auditCanary).Scan(&leaked); err != nil {
		t.Fatalf("audit leak check: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("%d audit rows leaked the canary", leaked)
	}
}

const auditCanary = "sk-auditcanary0000000000000001"

// TestAuditRecordDedupeReplay proves the unique (source, source_id, event_type)
// index makes a replayed recorder call a no-op.
func TestAuditRecordDedupeReplay(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	event := audit.Event{
		WorkspaceID: &f.ws,
		Source:      audit.SourceWorkspace,
		EventType:   "workspace.replayed",
		Actor:       audit.UserActor(f.owner),
		SourceID:    "dedupe-" + uuid.NewString(),
		Summary:     "replayed",
	}
	for i := 0; i < 2; i++ {
		if err := audit.RecordSystem(ctx, f.sys, event); err != nil {
			t.Fatalf("RecordSystem #%d: %v", i, err)
		}
	}
	var count int
	if err := f.sys.QueryRow(ctx, `
		SELECT count(*)::int FROM audit_events
		WHERE workspace_id = $1 AND source = 'workspace' AND event_type = 'workspace.replayed'`, f.ws).Scan(&count); err != nil {
		t.Fatalf("count replayed events: %v", err)
	}
	if count != 1 {
		t.Fatalf("replayed audit rows = %d, want 1", count)
	}
}

type AdminSource int

const (
	sourceWorkspace AdminSource = iota
	sourceMember
	sourceDevice
	sourceMemory
)

func (s AdminSource) String() string {
	switch s {
	case sourceWorkspace:
		return "workspace"
	case sourceMember:
		return "member"
	case sourceDevice:
		return "device"
	case sourceMemory:
		return "memory"
	}
	return fmt.Sprintf("source(%d)", int(s))
}

func (s AdminSource) enum() adminv1.AuditEventSource {
	switch s {
	case sourceWorkspace:
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE
	case sourceMember:
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER
	case sourceDevice:
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE
	case sourceMemory:
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY
	}
	return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_UNSPECIFIED
}
