package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
)

type usageStub struct {
	adminv1connect.UnimplementedAdminServiceHandler

	summary   *adminv1.GetUsageSummaryResponse
	records   *adminv1.ListUsageRecordsResponse
	snapshots *adminv1.ListUsageSnapshotsResponse
	memories  *adminv1.ListMemoriesResponse
	search    *adminv1.SearchMemoriesResponse
	verify    *adminv1.VerifyMemoryResponse
	deleteOK  bool
	reembed   *adminv1.ReembedMemoriesResponse
	err       error

	lastSummary   *adminv1.GetUsageSummaryRequest
	lastRecords   *adminv1.ListUsageRecordsRequest
	lastSnapshots *adminv1.ListUsageSnapshotsRequest
	lastList      *adminv1.ListMemoriesRequest
	lastSearch    *adminv1.SearchMemoriesRequest
	lastVerify    *adminv1.VerifyMemoryRequest
	lastDelete    *adminv1.DeleteMemoryRequest
	lastReembed   *adminv1.ReembedMemoriesRequest
}

func (s *usageStub) GetUsageSummary(_ context.Context, req *connect.Request[adminv1.GetUsageSummaryRequest]) (*connect.Response[adminv1.GetUsageSummaryResponse], error) {
	s.lastSummary = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.summary == nil {
		return connect.NewResponse(&adminv1.GetUsageSummaryResponse{}), nil
	}
	return connect.NewResponse(s.summary), nil
}

func (s *usageStub) ListUsageRecords(_ context.Context, req *connect.Request[adminv1.ListUsageRecordsRequest]) (*connect.Response[adminv1.ListUsageRecordsResponse], error) {
	s.lastRecords = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.records == nil {
		return connect.NewResponse(&adminv1.ListUsageRecordsResponse{}), nil
	}
	return connect.NewResponse(s.records), nil
}

func (s *usageStub) ListUsageSnapshots(_ context.Context, req *connect.Request[adminv1.ListUsageSnapshotsRequest]) (*connect.Response[adminv1.ListUsageSnapshotsResponse], error) {
	s.lastSnapshots = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.snapshots == nil {
		return connect.NewResponse(&adminv1.ListUsageSnapshotsResponse{}), nil
	}
	return connect.NewResponse(s.snapshots), nil
}

func (s *usageStub) ReembedMemories(_ context.Context, req *connect.Request[adminv1.ReembedMemoriesRequest]) (*connect.Response[adminv1.ReembedMemoriesResponse], error) {
	s.lastReembed = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.reembed == nil {
		return connect.NewResponse(&adminv1.ReembedMemoriesResponse{}), nil
	}
	return connect.NewResponse(s.reembed), nil
}

func (s *usageStub) ListMemories(_ context.Context, req *connect.Request[adminv1.ListMemoriesRequest]) (*connect.Response[adminv1.ListMemoriesResponse], error) {
	s.lastList = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.memories == nil {
		return connect.NewResponse(&adminv1.ListMemoriesResponse{}), nil
	}
	return connect.NewResponse(s.memories), nil
}

func (s *usageStub) SearchMemories(_ context.Context, req *connect.Request[adminv1.SearchMemoriesRequest]) (*connect.Response[adminv1.SearchMemoriesResponse], error) {
	s.lastSearch = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.search == nil {
		return connect.NewResponse(&adminv1.SearchMemoriesResponse{}), nil
	}
	return connect.NewResponse(s.search), nil
}

func (s *usageStub) VerifyMemory(_ context.Context, req *connect.Request[adminv1.VerifyMemoryRequest]) (*connect.Response[adminv1.VerifyMemoryResponse], error) {
	s.lastVerify = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.verify == nil {
		return connect.NewResponse(&adminv1.VerifyMemoryResponse{}), nil
	}
	return connect.NewResponse(s.verify), nil
}

func (s *usageStub) DeleteMemory(_ context.Context, req *connect.Request[adminv1.DeleteMemoryRequest]) (*connect.Response[adminv1.DeleteMemoryResponse], error) {
	s.lastDelete = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&adminv1.DeleteMemoryResponse{Deleted: s.deleteOK}), nil
}

type delegationStub struct {
	a2av1connect.UnimplementedDelegationServiceHandler

	list   *a2av1.ListDelegationsResponse
	detail *a2av1.GetDelegationResponse
	err    error

	lastList   *a2av1.ListDelegationsRequest
	lastDetail *a2av1.GetDelegationRequest
}

func (s *delegationStub) ListDelegations(_ context.Context, req *connect.Request[a2av1.ListDelegationsRequest]) (*connect.Response[a2av1.ListDelegationsResponse], error) {
	s.lastList = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.list == nil {
		return connect.NewResponse(&a2av1.ListDelegationsResponse{}), nil
	}
	return connect.NewResponse(s.list), nil
}

func (s *delegationStub) GetDelegation(_ context.Context, req *connect.Request[a2av1.GetDelegationRequest]) (*connect.Response[a2av1.GetDelegationResponse], error) {
	s.lastDetail = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.detail == nil {
		return connect.NewResponse(&a2av1.GetDelegationResponse{}), nil
	}
	return connect.NewResponse(s.detail), nil
}

func newAdminDetailsClient(t *testing.T, admin *usageStub, delegations *delegationStub, notifications ...*notificationStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	adminPath, adminHandler := adminv1connect.NewAdminServiceHandler(admin)
	mux.Handle(adminPath, adminHandler)
	a2aPath, a2aHandler := a2av1connect.NewDelegationServiceHandler(delegations)
	mux.Handle(a2aPath, a2aHandler)
	notif := &notificationStub{}
	if len(notifications) > 0 && notifications[0] != nil {
		notif = notifications[0]
	}
	notificationPath, notificationHandler := notificationv1connect.NewNotificationServiceHandler(notif)
	mux.Handle(notificationPath, notificationHandler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	client, err := New(Config{
		BaseURL:  server.URL,
		Store:    &MemoryTokenStore{},
		DeviceID: "desktop-test",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.SaveTokens(context.Background(), Tokens{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveTokens: %v", err)
	}
	return client
}

func TestGetUsageSummaryMapsSummaryAndSeries(t *testing.T) {
	start := time.Unix(1_700_000_000, 0).UTC()
	stub := &usageStub{summary: &adminv1.GetUsageSummaryResponse{
		TotalSpentUsd:         "2.500000",
		ReservedUsd:           "0.250000",
		BudgetUsd:             "10.000000",
		Utilization:           0.25,
		SessionCount:          3,
		MessageCount:          7,
		DelegationSpentUsd:    "0.300000",
		DelegationReservedUsd: "0.050000",
		PeriodStart:           timestamppb.New(start),
		PeriodEnd:             timestamppb.New(start.Add(24 * time.Hour)),
		BudgetPeriodStart:     timestamppb.New(start),
		GeneratedAt:           timestamppb.New(start),
		Series: []*adminv1.UsageSeriesPoint{{
			Key: "e2e-model", SpentUsd: "2.000000", InputTokens: 110, OutputTokens: 55, SessionCount: 1,
		}},
	}}
	client := newAdminDetailsClient(t, stub, &delegationStub{})

	summary, err := client.GetUsageSummary(context.Background(), UsageSummaryInput{
		WorkspaceID: "ws-1", GroupBy: UsageGroupModel, PeriodStart: start,
		PeriodEnd: start.Add(24 * time.Hour), Limit: 10,
	})
	if err != nil {
		t.Fatalf("GetUsageSummary: %v", err)
	}
	if stub.lastSummary.GetGroupBy() != adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL {
		t.Fatalf("group_by = %v", stub.lastSummary.GetGroupBy())
	}
	if stub.lastSummary.GetPeriodStart().AsTime() != start {
		t.Fatalf("period_start = %v", stub.lastSummary.GetPeriodStart().AsTime())
	}
	if summary.TotalSpentUSD != "2.500000" || summary.MessageCount != 7 || summary.Utilization != 0.25 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Unlimited() {
		t.Fatal("a non-zero budget must not be unlimited")
	}
	if len(summary.Series) != 1 || summary.Series[0].InputTokens != 110 || summary.Series[0].Key != "e2e-model" {
		t.Fatalf("series = %+v", summary.Series)
	}
}

func TestListUsageRecordsMapsTypesAndFilters(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &usageStub{records: &adminv1.ListUsageRecordsResponse{
		TotalCount: 3,
		Records: []*adminv1.UsageRecord{
			{Record: &adminv1.UsageRecord_Session{Session: &adminv1.SessionUsageRecord{
				Id: "s-1", AgentId: "a-1", Status: "completed", SpentUsd: "2.500000",
				ReservedUsd: "0.250000", MaxBudgetUsd: "5.000000", CreatedAt: timestamppb.New(created),
			}}},
			{Record: &adminv1.UsageRecord_Message{Message: &adminv1.MessageUsageRecord{
				Id: "m-1", SessionId: "s-1", ModelId: "model-1", Status: "completed",
				CostUsd: "1.250000", InputTokens: 100, OutputTokens: 50, CreatedAt: timestamppb.New(created),
			}}},
			{Record: &adminv1.UsageRecord_Delegation{Delegation: &adminv1.DelegationUsageRecord{
				Id: "d-1", ParentSessionId: "s-1", Status: "completed", SpentUsd: "0.300000",
			}}},
		},
	}}
	client := newAdminDetailsClient(t, stub, &delegationStub{})

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	page, err := client.ListUsageRecords(context.Background(), ListUsageRecordsInput{
		WorkspaceID: "ws-1", Kind: UsageKindMessage, From: from, To: to, Limit: 20, Offset: 40,
	})
	if err != nil {
		t.Fatalf("ListUsageRecords: %v", err)
	}
	if stub.lastRecords.GetKind() != adminv1.UsageRecordKind_USAGE_RECORD_KIND_MESSAGE ||
		stub.lastRecords.GetLimit() != 20 || stub.lastRecords.GetOffset() != 40 ||
		!stub.lastRecords.GetFrom().AsTime().Equal(from) {
		t.Fatalf("request = %+v", stub.lastRecords)
	}
	if page.Total != 3 || len(page.Records) != 3 {
		t.Fatalf("page = %+v", page)
	}
	if page.Records[0].Kind != UsageKindSession || page.Records[0].Session.ID != "s-1" {
		t.Fatalf("session record = %+v", page.Records[0])
	}
	if page.Records[1].Kind != UsageKindMessage || page.Records[1].Message.InputTokens != 100 ||
		page.Records[1].Message.CostUSD != "1.250000" {
		t.Fatalf("message record = %+v", page.Records[1])
	}
	if page.Records[2].Kind != UsageKindDelegation || page.Records[2].Delegation.ParentSessionID != "s-1" {
		t.Fatalf("delegation record = %+v", page.Records[2])
	}
}

func TestListMemoriesMapsScopeFiltersAndPermissions(t *testing.T) {
	stub := &usageStub{memories: &adminv1.ListMemoriesResponse{
		TotalCount: 1,
		Memories: []*adminv1.MemoryProjection{{
			Id: "mem-1", WorkspaceId: "ws-1", MemoryType: adminv1.MemoryType_MEMORY_TYPE_FACT,
			Content: "deploy on friday", Importance: 5, Confidence: 0.6,
			TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED, HasEmbedding: true,
		}},
	}}
	client := newAdminDetailsClient(t, stub, &delegationStub{})

	page, err := client.ListMemories(context.Background(), ListMemoriesInput{
		WorkspaceID: "ws-1", Scope: MemoryScopeWorkspace, MemoryType: MemoryTypeFact,
		TrustLevel: MemoryTrustUnverified, IncludeSuperseded: true, Query: "deploy", Limit: 20,
	})
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	if stub.lastList.GetWorkspaceId() != "ws-1" ||
		stub.lastList.GetMemoryType() != adminv1.MemoryType_MEMORY_TYPE_FACT ||
		stub.lastList.GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_UNVERIFIED ||
		!stub.lastList.GetIncludeSuperseded() || stub.lastList.GetQuery() != "deploy" {
		t.Fatalf("request = %+v", stub.lastList)
	}
	if len(page.Memories) != 1 || page.Memories[0].TrustLevel != MemoryTrustUnverified ||
		page.Memories[0].MemoryType != MemoryTypeFact || !page.Memories[0].HasEmbedding {
		t.Fatalf("page = %+v", page)
	}

	// Global scope maps to an empty workspace id (system listing).
	if _, err := client.ListMemories(context.Background(), ListMemoriesInput{Scope: MemoryScopeGlobal}); err != nil {
		t.Fatalf("global list: %v", err)
	}
	if stub.lastList.GetWorkspaceId() != "" {
		t.Fatalf("global workspace_id = %q, want empty", stub.lastList.GetWorkspaceId())
	}

	// The Hub's role denial is tagged for the app.
	stub.err = connect.NewError(connect.CodePermissionDenied, errors.New("system owner required"))
	if _, err := client.ListMemories(context.Background(), ListMemoriesInput{Scope: MemoryScopeGlobal}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("global list error = %v, want ErrPermissionDenied", err)
	}
}

func TestSearchVerifyAndDeleteMemories(t *testing.T) {
	stub := &usageStub{
		search: &adminv1.SearchMemoriesResponse{
			Memories: []*adminv1.ScoredMemory{{
				Memory: &adminv1.MemoryProjection{
					Id: "mem-1", Content: "runbook", EmbeddingStatus: "failed",
					EmbeddingErrorRedacted: "provider 503", EmbeddingModelCode: "model-1",
				},
				Score: 0.75,
			}},
			SearchMode:     adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_HYBRID,
			DegradedReason: "",
		},
		verify:   &adminv1.VerifyMemoryResponse{Memory: &adminv1.MemoryProjection{Id: "mem-1", TrustLevel: adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED}},
		deleteOK: true,
	}
	client := newAdminDetailsClient(t, stub, &delegationStub{})

	result, err := client.SearchMemories(context.Background(), SearchMemoriesInput{
		WorkspaceID: "ws-1", Query: "backup", Limit: 10, TrustLevel: MemoryTrustVerified,
	})
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if stub.lastSearch.GetQuery() != "backup" || stub.lastSearch.GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED {
		t.Fatalf("search request = %+v", stub.lastSearch)
	}
	if len(result.Memories) != 1 || result.Memories[0].Score != 0.75 || result.Memories[0].Memory.ID != "mem-1" {
		t.Fatalf("hits = %+v", result)
	}
	if result.SearchMode != MemorySearchModeHybrid {
		t.Fatalf("search mode = %q, want hybrid", result.SearchMode)
	}
	hit := result.Memories[0].Memory
	if hit.EmbeddingStatus != "failed" || hit.EmbeddingErrorRedacted != "provider 503" ||
		hit.EmbeddingModelCode != "model-1" {
		t.Fatalf("embedding projection = %+v", hit)
	}

	updated, err := client.VerifyMemory(context.Background(), "ws-1", "mem-1", MemoryTrustVerified, "key-1")
	if err != nil {
		t.Fatalf("VerifyMemory: %v", err)
	}
	if stub.lastVerify.GetMemoryId() != "mem-1" ||
		stub.lastVerify.GetTrustLevel() != adminv1.MemoryTrustLevel_MEMORY_TRUST_LEVEL_VERIFIED ||
		stub.lastVerify.GetIdempotencyKey() != "key-1" || updated.TrustLevel != MemoryTrustVerified {
		t.Fatalf("verify = %+v / %+v", stub.lastVerify, updated)
	}

	deleted, err := client.DeleteMemory(context.Background(), "", "mem-2", "key-2")
	if err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}
	if !deleted || stub.lastDelete.GetWorkspaceId() != "" || stub.lastDelete.GetMemoryId() != "mem-2" {
		t.Fatalf("delete = %v / %+v", deleted, stub.lastDelete)
	}

	if _, err := client.VerifyMemory(context.Background(), "ws-1", "mem-1", MemoryTrustAgentInferred, ""); err == nil {
		t.Fatal("verify must reject a trust level other than verified/unverified")
	}
}

func TestListAndGetDelegationsMapReadOnlyProjection(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &delegationStub{
		list: &a2av1.ListDelegationsResponse{
			TotalCount: 1,
			Delegations: []*a2av1.DelegationSummary{{
				Id: "del-1", ParentSessionId: "s-parent", ChildSessionId: "s-child",
				SourceAgentId: "a-src", TargetAgentId: "a-dst", SourceDeviceId: "d-src", TargetDeviceId: "d-dst",
				CollaborationMode: a2av1.CollaborationMode_COLLABORATION_MODE_DELEGATE,
				DelegationDepth:   1, CallChain: []string{"root"}, Status: a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED,
				BudgetLimitUsd: "2.000000", SpentUsd: "0.300000", ReservedBudgetUsd: "0.050000",
				CreatedAt: timestamppb.New(created), MergeStatus: a2av1.MergeStatus_MERGE_STATUS_APPLIED,
				GitSyncRef: "refs/a2a/del-1",
			}},
		},
		detail: &a2av1.GetDelegationResponse{Detail: &a2av1.DelegationDetail{
			Delegation: &a2av1.DelegationSummary{Id: "del-1", Status: a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED},
			ReturnArtifact: &a2av1.DelegationAttachmentRef{
				AttachmentId: "att-1", Filename: "return.patch", MimeType: "text/x-diff",
				SizeBytes: 2048, Sha256: "abc123",
			},
			Timeline: []*a2av1.DelegationTimelineEntry{{Event: "created", At: timestamppb.New(created)}},
		}},
	}
	client := newAdminDetailsClient(t, &usageStub{}, stub)

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	page, err := client.ListDelegations(context.Background(), ListDelegationsInput{
		WorkspaceID: "ws-1", Statuses: []string{DelegationStatusCompleted},
		ParentSessionID: "s-parent", TargetAgentID: "a-dst",
		From: from, Limit: 20, Offset: 0,
	})
	if err != nil {
		t.Fatalf("ListDelegations: %v", err)
	}
	if stub.lastList.GetWorkspaceId() != "ws-1" ||
		len(stub.lastList.GetStatus()) != 1 ||
		stub.lastList.GetStatus()[0] != a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED ||
		stub.lastList.GetParentSessionId() != "s-parent" ||
		stub.lastList.GetTargetAgentId() != "a-dst" ||
		!stub.lastList.GetFrom().AsTime().Equal(from) {
		t.Fatalf("request = %+v", stub.lastList)
	}
	if page.Total != 1 || len(page.Delegations) != 1 || page.Delegations[0].MergeStatus != "applied" ||
		page.Delegations[0].Status != "completed" || page.Delegations[0].CollaborationMode != "delegate" {
		t.Fatalf("page = %+v", page)
	}

	detail, err := client.GetDelegation(context.Background(), "ws-1", "del-1")
	if err != nil {
		t.Fatalf("GetDelegation: %v", err)
	}
	if stub.lastDetail.GetDelegationId() != "del-1" {
		t.Fatalf("detail request = %+v", stub.lastDetail)
	}
	if detail.ReturnArtifact == nil || detail.ReturnArtifact.Filename != "return.patch" ||
		detail.ReturnArtifact.SizeBytes != 2048 || detail.ReturnArtifact.SHA256 != "abc123" {
		t.Fatalf("artifact = %+v", detail.ReturnArtifact)
	}
	if len(detail.Timeline) != 1 || detail.Timeline[0].Event != "created" {
		t.Fatalf("timeline = %+v", detail.Timeline)
	}
}

func TestDelegationErrorsMapPermissionDenied(t *testing.T) {
	stub := &delegationStub{err: connect.NewError(connect.CodePermissionDenied, errors.New("not a member"))}
	client := newAdminDetailsClient(t, &usageStub{}, stub)
	if _, err := client.ListDelegations(context.Background(), ListDelegationsInput{WorkspaceID: "ws-1"}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("ListDelegations error = %v, want ErrPermissionDenied", err)
	}
}

func TestUsageSnapshotsDeliveriesAndReembedMappings(t *testing.T) {
	start := time.Unix(1_690_000_000, 0)
	end := time.Unix(1_692_000_000, 0)
	created := time.Unix(1_700_000_000, 0)
	stub := &usageStub{
		summary: &adminv1.GetUsageSummaryResponse{TotalSpentUsd: "1.750000", Source: UsageSourceSnapshot},
		snapshots: &adminv1.ListUsageSnapshotsResponse{
			TotalCount: 1,
			Snapshots: []*adminv1.UsageSnapshot{{
				Id: "snap-1", WorkspaceId: "ws-1",
				PeriodKind:  adminv1.UsagePeriodKind_USAGE_PERIOD_KIND_BUDGET_PERIOD,
				PeriodStart: timestamppb.New(start), PeriodEnd: timestamppb.New(end),
				TotalSpentUsd: "1.750000", ReservedUsd: "0.100000",
				SettledMessageCostUsd: "1.500000", DelegationSpentUsd: "0.200000",
				DelegationReservedUsd: "0.020000", SessionCount: 2, MessageCount: 3,
				DimensionsJson: `{"legacy_budget_period_spent_usd":"1.750000"}`,
				GeneratedAt:    timestampProto(created), CreatedAt: timestampProto(created),
			}},
		},
		reembed: &adminv1.ReembedMemoriesResponse{Processed: 2, Ready: 1, Failed: 0, Skipped: 1},
	}
	notifStub := &notificationStub{
		deliveries: &notificationv1.ListDeliveriesResponse{
			TotalCount: 1,
			Deliveries: []*adminv1.NotificationDelivery{{
				Id: "del-1", ChannelId: "ch-1",
				ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
				ChannelName: "e2e-notify", EventType: "notification.test",
				Status:  adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED,
				Attempt: 1, HttpStatus: 204, DurationMs: 12,
				RecipientHint: "webhook e2e-notify", CreatedAt: timestampProto(created),
				FinishedAt: timestampProto(created),
			}},
		},
	}
	client := newAdminDetailsClient(t, stub, &delegationStub{}, notifStub)

	summary, err := client.GetUsageSummary(context.Background(), UsageSummaryInput{WorkspaceID: "ws-1"})
	if err != nil {
		t.Fatalf("GetUsageSummary: %v", err)
	}
	if summary.Source != UsageSourceSnapshot {
		t.Fatalf("summary source = %q", summary.Source)
	}

	page, err := client.ListUsageSnapshots(context.Background(), ListUsageSnapshotsInput{
		WorkspaceID: "ws-1", PeriodStart: start, PeriodEnd: end, Limit: 20,
	})
	if err != nil {
		t.Fatalf("ListUsageSnapshots: %v", err)
	}
	if stub.lastSnapshots.GetLimit() != 20 || stub.lastSnapshots.GetWorkspaceId() != "ws-1" {
		t.Fatalf("snapshot request = %+v", stub.lastSnapshots)
	}
	if page.Total != 1 || len(page.Snapshots) != 1 || page.Snapshots[0].PeriodKind != "budget_period" ||
		page.Snapshots[0].TotalSpentUSD != "1.750000" || page.Snapshots[0].SessionCount != 2 {
		t.Fatalf("snapshots = %+v", page)
	}

	deliveries, err := client.ListNotificationDeliveries(context.Background(), ListNotificationDeliveriesInput{
		WorkspaceID: "ws-1", ChannelID: "ch-1", Status: DeliveryStatusDelivered, Limit: 20,
	})
	if err != nil {
		t.Fatalf("ListNotificationDeliveries: %v", err)
	}
	if notifStub.lastDeliveries.GetChannelId() != "ch-1" ||
		notifStub.lastDeliveries.GetStatus() != adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED {
		t.Fatalf("delivery request = %+v", notifStub.lastDeliveries)
	}
	if deliveries.Total != 1 || deliveries.Deliveries[0].ChannelType != "webhook" ||
		deliveries.Deliveries[0].Status != DeliveryStatusDelivered ||
		deliveries.Deliveries[0].RecipientHint != "webhook e2e-notify" || deliveries.Deliveries[0].HTTPStatus != 204 {
		t.Fatalf("deliveries = %+v", deliveries)
	}

	result, err := client.ReembedMemories(context.Background(), "ws-1", 100)
	if err != nil {
		t.Fatalf("ReembedMemories: %v", err)
	}
	if stub.lastReembed.GetWorkspaceId() != "ws-1" || stub.lastReembed.GetLimit() != 100 {
		t.Fatalf("reembed request = %+v", stub.lastReembed)
	}
	if result.Processed != 2 || result.Ready != 1 || result.Failed != 0 || result.Skipped != 1 {
		t.Fatalf("reembed result = %+v", result)
	}
}

func timestampProto(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

func TestSearchMemoriesReportsTextFallbackReason(t *testing.T) {
	stub := &usageStub{search: &adminv1.SearchMemoriesResponse{
		SearchMode:     adminv1.MemorySearchMode_MEMORY_SEARCH_MODE_TEXT,
		DegradedReason: "query embedding unavailable: provider down",
	}}
	client := newAdminDetailsClient(t, stub, &delegationStub{})
	result, err := client.SearchMemories(context.Background(), SearchMemoriesInput{WorkspaceID: "ws-1", Query: "backup"})
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if result.SearchMode != MemorySearchModeText ||
		result.DegradedReason != "query embedding unavailable: provider down" {
		t.Fatalf("fallback = %+v", result)
	}
}
