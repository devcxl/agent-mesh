package real_e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// testAdminHistory proves the #141 delivery history and durable audit hooks
// over the public listener: a real workspace update, member add, notification
// channel create/test/delete, a durable delivery row, and audit rows with no
// endpoint/secret leakage.
func testAdminHistory(t *testing.T, f *e2eFixture) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	owner := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	createdWS, err := owner.auth.CreateWorkspace(ctx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:           "Real E2E History " + uuid.NewString()[:8],
		WorkspaceMode:  authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		IdempotencyKey: "real-e2e-history-ws-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("create history workspace: %v", err)
	}
	wsID := createdWS.Msg.GetWorkspace().GetId()
	clients := newClients(f.publicURL, f.ownerCfg.AccessToken, wsID)

	newName := "Real E2E History Renamed " + uuid.NewString()[:8]
	if _, err := clients.auth.UpdateWorkspace(ctx, connect.NewRequest(&authv1.UpdateWorkspaceRequest{
		Name: &newName,
	})); err != nil {
		t.Fatalf("UpdateWorkspace: %v", err)
	}

	targetUser := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role, status)
		VALUES ($1, $2, 'Real E2E Audit Target', 'member', 'active')`,
		targetUser, "real-e2e-audit-target-"+targetUser.String()[:8]+"@example.invalid"); err != nil {
		t.Fatalf("seed audit target user: %v", err)
	}
	if _, err := clients.auth.ManageWorkspaceMember(ctx, connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		UserId: targetUser.String(),
		Role:   authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER,
		Action: authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})); err != nil {
		t.Fatalf("ManageWorkspaceMember: %v", err)
	}

	const endpoint = "https://real-e2e-history.invalid/sk-realhistorysecret00000001"
	secretPlaintext := "sk-realhistorysecret-e2e-000000000002"
	f.h.secretTaint = append(f.h.secretTaint, secretPlaintext)
	// Workspace secret create/delete leaves redacted audit rows.
	secretResp, err := clients.vault.CreateSecret(ctx, connect.NewRequest(&hubv1.CreateSecretRequest{
		WorkspaceId:    wsID,
		Name:           "real-e2e-history-secret",
		SecretType:     hubv1.SecretType_SECRET_TYPE_API_KEY,
		PlaintextValue: secretPlaintext,
	}))
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	secretID := secretResp.Msg.GetSecret().GetId()
	if _, err := clients.vault.DeleteSecret(ctx, connect.NewRequest(&hubv1.DeleteSecretRequest{
		SecretId:    secretID,
		WorkspaceId: wsID,
	})); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}

	// A seeded workspace memory exercises verify + delete audit hooks.
	memoryID := uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO memories (id, workspace_id, memory_type, content)
		VALUES ($1, $2, 'fact', 'Real E2E audit memory')`, memoryID, wsID); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	if _, err := clients.admin.VerifyMemory(ctx, connect.NewRequest(&adminv1.VerifyMemoryRequest{
		WorkspaceId: wsID,
		MemoryId:    memoryID.String(),
		TrustLevel:  adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED,
	})); err != nil {
		t.Fatalf("VerifyMemory: %v", err)
	}
	if _, err := clients.admin.DeleteMemory(ctx, connect.NewRequest(&adminv1.DeleteMemoryRequest{
		WorkspaceId: wsID,
		MemoryId:    memoryID.String(),
	})); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}

	// Device workspace grant/remove leaves device audit rows.
	if _, err := clients.auth.ManageDeviceWorkspace(ctx, connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: wsID,
		DeviceId:    f.device.DeviceID,
		AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})); err != nil {
		t.Fatalf("ManageDeviceWorkspace upsert: %v", err)
	}
	if _, err := clients.auth.ManageDeviceWorkspace(ctx, connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: wsID,
		DeviceId:    f.device.DeviceID,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
	})); err != nil {
		t.Fatalf("ManageDeviceWorkspace remove: %v", err)
	}

	channel, err := clients.notify.CreateNotificationChannel(ctx, connect.NewRequest(&authv1.CreateNotificationChannelRequest{
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:        "Real E2E history hook",
		ConfigJson:  `{"url":"` + endpoint + `"}`,
		IsEnabled:   true,
	}))
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	channelID := channel.Msg.GetChannel().GetId()

	testResp, err := clients.notify.TestNotificationChannel(ctx, connect.NewRequest(&authv1.TestNotificationChannelRequest{
		ChannelId: channelID,
	}))
	if err != nil {
		t.Fatalf("TestNotificationChannel: %v", err)
	}
	if testResp.Msg.GetDelivered() {
		t.Fatalf("unreachable channel reported delivered=true")
	}
	if strings.Contains(testResp.Msg.GetErrorMessage(), endpoint) || strings.Contains(testResp.Msg.GetErrorMessage(), "sk-realhistorysecret") {
		t.Fatalf("test error leaked endpoint/secret: %q", testResp.Msg.GetErrorMessage())
	}

	deliveries, err := clients.admin.ListNotificationDeliveries(ctx, connect.NewRequest(&adminv1.ListNotificationDeliveriesRequest{
		WorkspaceId: wsID,
	}))
	if err != nil {
		t.Fatalf("ListNotificationDeliveries: %v", err)
	}
	if deliveries.Msg.GetTotalCount() < 1 || len(deliveries.Msg.GetDeliveries()) < 1 {
		t.Fatalf("delivery history empty: %+v", deliveries.Msg)
	}
	delivery := deliveries.Msg.GetDeliveries()[0]
	if delivery.GetEventType() != "notification.test" {
		t.Fatalf("delivery event_type = %q, want notification.test", delivery.GetEventType())
	}
	if delivery.GetStatus() != adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED {
		t.Fatalf("delivery status = %s, want FAILED for unreachable endpoint", delivery.GetStatus())
	}
	if delivery.GetAttempt() != 1 || delivery.GetFinishedAt() == nil {
		t.Fatalf("delivery attempt=%d finished=%v", delivery.GetAttempt(), delivery.GetFinishedAt())
	}
	if !strings.HasPrefix(delivery.GetRecipientHint(), "webhook/") {
		t.Fatalf("delivery recipient_hint = %q", delivery.GetRecipientHint())
	}
	if strings.Contains(deliveries.Msg.String(), endpoint) || strings.Contains(deliveries.Msg.String(), "sk-realhistorysecret") {
		t.Fatalf("delivery response leaked endpoint/secret")
	}

	if _, err := clients.notify.DeleteNotificationChannel(ctx, connect.NewRequest(&authv1.DeleteNotificationChannelRequest{
		ChannelId: channelID,
	})); err != nil {
		t.Fatalf("DeleteNotificationChannel: %v", err)
	}

	audit, err := clients.admin.ListAuditEvents(ctx, connect.NewRequest(&adminv1.ListAuditEventsRequest{
		WorkspaceId: wsID,
		Source: []adminv1.AuditEventSource{
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION,
		},
	}))
	if err != nil {
		t.Fatalf("ListAuditEvents durable sources: %v", err)
	}
	seen := map[string]bool{}
	for _, ev := range audit.Msg.GetEvents() {
		seen[ev.GetEventType()] = true
		if ev.GetActorType() != "user" {
			t.Fatalf("audit event %s actor_type = %s", ev.GetEventType(), ev.GetActorType())
		}
	}
	for _, want := range []string{
		"workspace.updated",
		"member.added",
		"device.grant_upserted",
		"device.grant_removed",
		"secret.created",
		"secret.deleted",
		"memory.verified",
		"memory.deleted",
		"notification.channel_created",
		"notification.channel_deleted",
	} {
		if !seen[want] {
			t.Fatalf("missing audit event %q (got %v)", want, seen)
		}
	}
	if strings.Contains(audit.Msg.String(), endpoint) || strings.Contains(audit.Msg.String(), "sk-realhistorysecret") {
		t.Fatalf("audit response leaked endpoint/secret")
	}
	if strings.Contains(audit.Msg.String(), secretPlaintext) {
		t.Fatalf("audit response leaked the workspace secret plaintext")
	}
}
