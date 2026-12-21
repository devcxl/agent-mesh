package delegation

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// TestDelegationAdminProtoHasNoTicketFields is a structural guard: the admin
// console list/detail projections must never gain a ticket field, even by a
// future edit. It walks the response message graph recursively.
func TestDelegationAdminProtoHasNoTicketFields(t *testing.T) {
	roots := []protoreflect.MessageDescriptor{
		(&a2av1.ListDelegationsResponse{}).ProtoReflect().Descriptor(),
		(&a2av1.GetDelegationResponse{}).ProtoReflect().Descriptor(),
	}
	seen := map[protoreflect.FullName]bool{}
	var walk func(protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if md == nil || seen[md.FullName()] {
			return
		}
		seen[md.FullName()] = true
		fields := md.Fields()
		for i := 0; i < fields.Len(); i++ {
			fd := fields.Get(i)
			if strings.Contains(strings.ToLower(string(fd.Name())), "ticket") {
				t.Fatalf("%s.%s exposes ticket material", md.FullName(), fd.Name())
			}
			if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() && !fd.IsList() {
				walk(fd.Message())
			}
			if fd.IsList() && fd.Kind() == protoreflect.MessageKind {
				walk(fd.Message())
			}
		}
	}
	for _, root := range roots {
		walk(root)
	}
}

func TestDelegationAdminListAndGetIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedDelegationFixtures(t, sysPool, 10)
	svc, _ := newTestDelegationService(t, appPool)
	ctx := scopeCtx(f)

	viewerID := seedWorkspaceMember(t, sysPool, f.workspaceID, "viewer")
	memberID := seedWorkspaceMember(t, sysPool, f.workspaceID, "member")

	// Issue three real delegations, then drive one to completed (artifact) and
	// one to cancelled so status filters have distinct rows.
	first, firstTicket := issueDelegation(t, ctx, svc, f, "0.500000")
	second, secondTicket := issueDelegation(t, ctx, svc, f, "0.750000")
	third, thirdTicket := issueDelegation(t, ctx, svc, f, "1.250000")

	attachmentID := seedAttachment(t, sysPool, f.workspaceID)
	if _, err := svc.RegisterReturnArtifact(ctx, connect.NewRequest(&a2av1.RegisterReturnArtifactRequest{
		DelegationId:            second,
		Ticket:                  secondTicket,
		WorkspaceId:             f.workspaceID.String(),
		ReturnCommitSha:         "abcdef0",
		ReturnPatchAttachmentId: ptrString(attachmentID.String()),
		MergeStatus:             a2av1.MergeStatus_MERGE_STATUS_APPLIED,
	})); err != nil {
		t.Fatalf("RegisterReturnArtifact: %v", err)
	}
	if _, err := svc.Cancel(ctx, connect.NewRequest(&a2av1.CancelRequest{
		DelegationId: third,
		Ticket:       thirdTicket,
		WorkspaceId:  f.workspaceID.String(),
		Reason:       "admin test cancel",
	})); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	// Pin created_at so ordering and date filters are deterministic.
	base := time.Now().UTC().Add(-10 * time.Minute)
	times := map[string]time.Time{
		first:  base,
		second: base.Add(time.Minute),
		third:  base.Add(2 * time.Minute),
	}
	setDelegationCreatedAt(t, sysPool, times)
	setDelegationCallChain(t, sysPool, second, []uuid.UUID{uuid.New(), f.parentSess})

	ticketJTI := delegationTicketJTI(t, sysPool, first)

	owner := newAdminReadClient(t, svc, f.userID, f.workspaceID)
	viewer := newAdminReadClient(t, svc, viewerID, f.workspaceID)
	member := newAdminReadClient(t, svc, memberID, f.workspaceID)

	all, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
	}))
	if err != nil {
		t.Fatalf("ListDelegations: %v", err)
	}
	if all.Msg.GetTotalCount() != 3 || len(all.Msg.GetDelegations()) != 3 {
		t.Fatalf("list = %d rows / total %d, want 3/3", len(all.Msg.GetDelegations()), all.Msg.GetTotalCount())
	}
	wantOrder := []string{third, second, first}
	for i, want := range wantOrder {
		if got := all.Msg.GetDelegations()[i].GetId(); got != want {
			t.Fatalf("delegation[%d] = %s, want %s (created_at DESC, id DESC)", i, got, want)
		}
	}
	firstSummary := all.Msg.GetDelegations()[2]
	if firstSummary.GetBudgetLimitUsd() != "0.500000" ||
		firstSummary.GetReservedBudgetUsd() != "0.500000" ||
		firstSummary.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED {
		t.Fatalf("first summary = %+v", firstSummary)
	}
	if firstSummary.GetWorkspaceId() != f.workspaceID.String() ||
		firstSummary.GetParentSessionId() != f.parentSess.String() ||
		firstSummary.GetTargetAgentId() != f.targetAgent.String() ||
		firstSummary.GetTargetDeviceId() != f.execDeviceID.String() {
		t.Fatalf("first summary lineage = %+v", firstSummary)
	}

	// The issued ticket and its row-bound jti must never appear in a response.
	raw, err := protojson.Marshal(all.Msg)
	if err != nil {
		t.Fatalf("marshal list: %v", err)
	}
	if strings.Contains(string(raw), firstTicket) {
		t.Fatal("ListDelegations leaked the delegation ticket JWT")
	}
	if strings.Contains(string(raw), ticketJTI) {
		t.Fatal("ListDelegations leaked the delegation ticket jti")
	}

	// Viewer and member roles may read; status/parent/target/date filters work.
	if got, err := viewer.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
	})); err != nil || got.Msg.GetTotalCount() != 3 {
		t.Fatalf("viewer list = %v / total %d, want 3", err, got.Msg.GetTotalCount())
	}
	if got, err := member.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
	})); err != nil || got.Msg.GetTotalCount() != 3 {
		t.Fatalf("member list = %v / total %d, want 3", err, got.Msg.GetTotalCount())
	}
	if got, err := viewer.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.workspaceID.String(),
		DelegationId: first,
	})); err != nil || got.Msg.GetDetail().GetDelegation().GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED {
		t.Fatalf("viewer get = %v / %+v", err, got.Msg.GetDetail())
	}
	if _, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Limit:       -1,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("negative limit error = %v, want InvalidArgument", err)
	}
	if _, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Status:      []a2av1.DelegationStatus{a2av1.DelegationStatus_DELEGATION_STATUS_UNSPECIFIED},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unspecified status error = %v, want InvalidArgument", err)
	}

	dispatched, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Status:      []a2av1.DelegationStatus{a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED},
	}))
	if err != nil || dispatched.Msg.GetTotalCount() != 1 || dispatched.Msg.GetDelegations()[0].GetId() != first {
		t.Fatalf("dispatched filter = %v / %+v", err, dispatched.Msg.GetDelegations())
	}
	byParent, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId:     f.workspaceID.String(),
		ParentSessionId: ptrString(f.parentSess.String()),
	}))
	if err != nil || byParent.Msg.GetTotalCount() != 3 {
		t.Fatalf("parent filter = %v / total %d", err, byParent.Msg.GetTotalCount())
	}
	byTargetAgent, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId:   f.workspaceID.String(),
		TargetAgentId: ptrString(f.targetAgent.String()),
	}))
	if err != nil || byTargetAgent.Msg.GetTotalCount() != 3 {
		t.Fatalf("target agent filter = %v / total %d", err, byTargetAgent.Msg.GetTotalCount())
	}
	byTargetDevice, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId:    f.workspaceID.String(),
		TargetDeviceId: ptrString(f.execDeviceID.String()),
	}))
	if err != nil || byTargetDevice.Msg.GetTotalCount() != 3 {
		t.Fatalf("target device filter = %v / total %d", err, byTargetDevice.Msg.GetTotalCount())
	}

	fromSecond, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		From:        timestamppb.New(times[second]),
	}))
	if err != nil || fromSecond.Msg.GetTotalCount() != 2 || fromSecond.Msg.GetDelegations()[0].GetId() != third {
		t.Fatalf("from filter = %v / %+v", err, fromSecond.Msg.GetDelegations())
	}
	toSecond, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		To:          timestamppb.New(times[second]),
	}))
	if err != nil || toSecond.Msg.GetTotalCount() != 2 || toSecond.Msg.GetDelegations()[1].GetId() != first {
		t.Fatalf("to filter = %v / %+v", err, toSecond.Msg.GetDelegations())
	}
	if _, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		From:        timestamppb.New(times[third]),
		To:          timestamppb.New(times[first]),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("from>to error = %v, want InvalidArgument", err)
	}

	page, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Limit:       2,
		Offset:      0,
	}))
	if err != nil || page.Msg.GetTotalCount() != 3 || len(page.Msg.GetDelegations()) != 2 {
		t.Fatalf("page 0 = %v / %d rows", err, len(page.Msg.GetDelegations()))
	}
	if page.Msg.GetDelegations()[0].GetId() != third || page.Msg.GetDelegations()[1].GetId() != second {
		t.Fatalf("page 0 order = %+v", page.Msg.GetDelegations())
	}
	page2, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Limit:       2,
		Offset:      2,
	}))
	if err != nil || len(page2.Msg.GetDelegations()) != 1 || page2.Msg.GetDelegations()[0].GetId() != first {
		t.Fatalf("page 1 = %v / %+v", err, page2.Msg.GetDelegations())
	}
	clamped, err := owner.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
		Limit:       maxListDelegationsLimit + 50,
	}))
	if err != nil || len(clamped.Msg.GetDelegations()) != 3 {
		t.Fatalf("clamped limit = %v / %d rows", err, len(clamped.Msg.GetDelegations()))
	}

	// Detail: completed row carries the return artifact and full timeline.
	detail, err := owner.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.workspaceID.String(),
		DelegationId: second,
	}))
	if err != nil {
		t.Fatalf("GetDelegation: %v", err)
	}
	got := detail.Msg.GetDetail()
	if got.GetDelegation().GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED ||
		got.GetDelegation().GetMergeStatus() != a2av1.MergeStatus_MERGE_STATUS_APPLIED {
		t.Fatalf("detail status = %+v", got.GetDelegation())
	}
	if len(got.GetDelegation().GetCallChain()) != 2 {
		t.Fatalf("detail call_chain = %v, want 2 ancestors", got.GetDelegation().GetCallChain())
	}
	artifact := got.GetReturnArtifact()
	if artifact == nil || artifact.GetAttachmentId() != attachmentID.String() ||
		artifact.GetFilename() != "return.patch" || artifact.GetMimeType() != "application/x-git-patch" ||
		artifact.GetSizeBytes() != 42 || artifact.GetSha256() != strings.Repeat("a", 64) ||
		artifact.GetKind() != a2av1.GitArtifactKind_GIT_ARTIFACT_KIND_PATCH {
		t.Fatalf("return artifact = %+v", artifact)
	}
	events := map[string]bool{}
	for _, entry := range got.GetTimeline() {
		events[entry.GetEvent()] = true
		if entry.GetAt() == nil {
			t.Fatalf("timeline entry %q has no timestamp", entry.GetEvent())
		}
	}
	if !events["created"] || !events["dispatched"] || !events["completed"] {
		t.Fatalf("timeline events = %v", events)
	}
	rawDetail, err := protojson.Marshal(detail.Msg)
	if err != nil {
		t.Fatalf("marshal detail: %v", err)
	}
	if strings.Contains(string(rawDetail), firstTicket) || strings.Contains(string(rawDetail), ticketJTI) {
		t.Fatal("GetDelegation leaked ticket material")
	}

	// A dispatched delegation has no return artifact and no completed event.
	plainDetail, err := owner.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.workspaceID.String(),
		DelegationId: first,
	}))
	if err != nil {
		t.Fatalf("GetDelegation dispatched: %v", err)
	}
	if plainDetail.Msg.GetDetail().GetReturnArtifact() != nil {
		t.Fatal("dispatched delegation returned return-artifact metadata")
	}
	for _, entry := range plainDetail.Msg.GetDetail().GetTimeline() {
		if entry.GetEvent() == "completed" {
			t.Fatal("dispatched delegation has a completed timeline entry")
		}
	}

	// Missing and foreign ids are NotFound, never a cross-tenant read.
	if _, err := owner.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  f.workspaceID.String(),
		DelegationId: uuid.NewString(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing id error = %v, want NotFound", err)
	}
	foreign := seedDelegationFixtures(t, sysPool, 4)
	foreignClient := newAdminReadClient(t, svc, foreign.userID, foreign.workspaceID)
	if got, err := foreignClient.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: foreign.workspaceID.String(),
	})); err != nil || got.Msg.GetTotalCount() != 0 {
		t.Fatalf("foreign list = %v / total %d, want empty", err, got.Msg.GetTotalCount())
	}
	if _, err := foreignClient.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  foreign.workspaceID.String(),
		DelegationId: first,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign get error = %v, want NotFound", err)
	}

	// Body workspace disagreement with the authenticated scope is denied.
	mismatch := newAdminReadClient(t, svc, f.userID, f.workspaceID)
	if _, err := mismatch.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: foreign.workspaceID.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace list error = %v, want PermissionDenied", err)
	}
	if _, err := mismatch.GetDelegation(context.Background(), connect.NewRequest(&a2av1.GetDelegationRequest{
		WorkspaceId:  foreign.workspaceID.String(),
		DelegationId: first,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace get error = %v, want PermissionDenied", err)
	}

	// Non-members are rejected by the auth interceptor, not silently given an
	// empty page; simulate that boundary by scoping a random user to the
	// workspace and asserting RLS returns no rows.
	strangerID := seedWorkspaceMember(t, sysPool, foreign.workspaceID, "viewer")
	stranger := newAdminReadClient(t, svc, strangerID, f.workspaceID)
	if got, err := stranger.ListDelegations(context.Background(), connect.NewRequest(&a2av1.ListDelegationsRequest{
		WorkspaceId: f.workspaceID.String(),
	})); err != nil || got.Msg.GetTotalCount() != 0 {
		t.Fatalf("non-member list = %v / total %d, want empty", err, got.Msg.GetTotalCount())
	}
}

// adminReadClient wraps the service methods so the tests read like the real
// public API without constructing a Connect HTTP server.
type adminReadClient struct {
	svc *DelegationService
	ctx context.Context
}

func newAdminReadClient(t *testing.T, svc *DelegationService, userID, workspaceID uuid.UUID) adminReadClient {
	t.Helper()
	uid := userID
	ws := workspaceID
	return adminReadClient{svc: svc, ctx: auth.WithScope(context.Background(), db.Scope{UserID: &uid, WorkspaceID: &ws})}
}

func (c adminReadClient) ListDelegations(_ context.Context, req *connect.Request[a2av1.ListDelegationsRequest]) (*connect.Response[a2av1.ListDelegationsResponse], error) {
	// The scope lives in the context, so ignore the caller-supplied ctx and use
	// the captured one; this mirrors the HTTP interceptor injecting identity.
	return c.svc.ListDelegations(c.ctx, req)
}

func (c adminReadClient) GetDelegation(_ context.Context, req *connect.Request[a2av1.GetDelegationRequest]) (*connect.Response[a2av1.GetDelegationResponse], error) {
	return c.svc.GetDelegation(c.ctx, req)
}

func issueDelegation(t *testing.T, ctx context.Context, svc *DelegationService, f delegationFixtures, budget string) (string, string) {
	t.Helper()
	resp, err := svc.IssueTicket(ctx, connect.NewRequest(issueReq(f, f.execDeviceID, budget)))
	if err != nil {
		t.Fatalf("IssueTicket(%s): %v", budget, err)
	}
	return resp.Msg.GetDelegationId(), resp.Msg.GetTicket()
}

func ptrString(s string) *string { return &s }

func seedWorkspaceMember(t *testing.T, sysPool *pgxpool.Pool, workspaceID uuid.UUID, role string) uuid.UUID {
	t.Helper()
	userID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Delegation Reader', 'member')`,
			userID, "deleg-reader-"+userID.String()+"@example.invalid"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, $3)`,
			workspaceID, userID, role)
		return err
	}); err != nil {
		t.Fatalf("seed %s member: %v", role, err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
			return nil
		})
	})
	return userID
}

func seedAttachment(t *testing.T, sysPool *pgxpool.Pool, workspaceID uuid.UUID) uuid.UUID {
	t.Helper()
	attachmentID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO attachments (
				id, workspace_id, kind, filename, mime_type, size_bytes, sha256,
				storage_backend, storage_uri, upload_status
			) VALUES ($1, $2, 'git_patch', 'return.patch', 'application/x-git-patch', 42, $3,
				'local', 'local://return.patch', 'verified')`,
			attachmentID, workspaceID, strings.Repeat("a", 64))
		return err
	}); err != nil {
		t.Fatalf("seed attachment: %v", err)
	}
	return attachmentID
}

func setDelegationCreatedAt(t *testing.T, sysPool *pgxpool.Pool, times map[string]time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		for id, at := range times {
			if _, err := tx.Exec(ctx, `
				UPDATE agent_delegations SET created_at = $2 WHERE id = $1`,
				id, pgtype.Timestamptz{Time: at, Valid: true}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("pin created_at: %v", err)
	}
}

func setDelegationCallChain(t *testing.T, sysPool *pgxpool.Pool, delegationID string, chain []uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE agent_delegations SET call_chain = $2 WHERE id = $1`,
			delegationID, uuidSliceToPG(chain))
		return err
	}); err != nil {
		t.Fatalf("set call chain: %v", err)
	}
}

func delegationTicketJTI(t *testing.T, sysPool *pgxpool.Pool, delegationID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var jti pgtype.UUID
	if err := sysPool.QueryRow(ctx, `
		SELECT ticket_jti FROM agent_delegations WHERE id = $1`, delegationID).Scan(&jti); err != nil {
		t.Fatalf("read ticket_jti: %v", err)
	}
	if !jti.Valid {
		t.Fatal("issued delegation has no ticket_jti")
	}
	return pgToUUID(jti).String()
}
