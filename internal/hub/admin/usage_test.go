package admin_test

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestGetUsageSummaryTotalsAndAccounting(t *testing.T) {
	f := newFixture(t)

	// A workspace member (not admin) may read workspace usage.
	resp, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("GetUsageSummary as member: %v", err)
	}
	got := resp.Msg
	if got.GetTotalSpentUsd() != "2.000000" {
		t.Fatalf("total_spent_usd = %q, want 2.000000 (session rows only)", got.GetTotalSpentUsd())
	}
	if got.GetReservedUsd() != "0.200000" {
		t.Fatalf("reserved_usd = %q, want 0.200000", got.GetReservedUsd())
	}
	if got.GetBudgetUsd() != "10.000000" {
		t.Fatalf("budget_usd = %q, want 10.000000", got.GetBudgetUsd())
	}
	if got.GetUtilization() < 0.199 || got.GetUtilization() > 0.201 {
		t.Fatalf("utilization = %f, want 0.2", got.GetUtilization())
	}
	if got.GetSessionCount() != 2 {
		t.Fatalf("session_count = %d, want 2", got.GetSessionCount())
	}
	if got.GetMessageCount() != 3 {
		t.Fatalf("message_count = %d, want 3 settled messages", got.GetMessageCount())
	}
	// Delegation spend is reported but never added to total_spent_usd.
	if got.GetDelegationSpentUsd() != "0.300000" {
		t.Fatalf("delegation_spent_usd = %q, want 0.300000", got.GetDelegationSpentUsd())
	}
	if got.GetDelegationReservedUsd() != "0.050000" {
		t.Fatalf("delegation_reserved_usd = %q, want 0.050000", got.GetDelegationReservedUsd())
	}
	if got.GetBudgetPeriodStart() == nil || got.GetPeriodStart() == nil || got.GetPeriodEnd() == nil || got.GetGeneratedAt() == nil {
		t.Fatalf("summary timestamps incomplete: %+v", got)
	}
	if len(got.GetSeries()) != 0 {
		t.Fatalf("series without group_by = %+v, want none", got.GetSeries())
	}

	// Viewers can read; cross-tenant callers cannot.
	if _, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
	})); err != nil {
		t.Fatalf("GetUsageSummary as viewer: %v", err)
	}
	if _, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.otherWS.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace usage read = %v, want PermissionDenied", err)
	}
	if _, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign workspace usage read = %v, want PermissionDenied", err)
	}

	// The same account in a foreign workspace sees only its own spend.
	other, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.otherWS.String(),
	}))
	if err != nil {
		t.Fatalf("GetUsageSummary other workspace: %v", err)
	}
	if other.Msg.GetTotalSpentUsd() != "9.000000" || other.Msg.GetSessionCount() != 1 {
		t.Fatalf("other workspace usage = spent %q sessions %d, want 9.000000/1",
			other.Msg.GetTotalSpentUsd(), other.Msg.GetSessionCount())
	}
	if other.Msg.GetUtilization() != 1 {
		t.Fatalf("other workspace utilization = %f, want clamped 1", other.Msg.GetUtilization())
	}

	// A system owner can read any workspace (cross-workspace console view).
	systemView, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.otherWS.String(),
	}))
	if err != nil {
		t.Fatalf("system owner cross-workspace usage read: %v", err)
	}
	if systemView.Msg.GetTotalSpentUsd() != "9.000000" {
		t.Fatalf("system owner cross-workspace total = %q", systemView.Msg.GetTotalSpentUsd())
	}
}

func TestGetUsageSummaryDateFilter(t *testing.T) {
	f := newFixture(t)

	start := time.Now().UTC().Add(-4 * time.Hour)
	end := time.Now().UTC().Add(-30 * time.Minute)
	resp, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
		PeriodStart: timestamppb.New(start),
		PeriodEnd:   timestamppb.New(end),
	}))
	if err != nil {
		t.Fatalf("GetUsageSummary filtered: %v", err)
	}
	got := resp.Msg
	if got.GetTotalSpentUsd() != "1.500000" {
		t.Fatalf("filtered total = %q, want 1.500000", got.GetTotalSpentUsd())
	}
	if got.GetSessionCount() != 1 {
		t.Fatalf("filtered sessions = %d, want 1", got.GetSessionCount())
	}
	if got.GetMessageCount() != 2 {
		t.Fatalf("filtered messages = %d, want 2", got.GetMessageCount())
	}
	if got.GetDelegationSpentUsd() != "0.300000" {
		t.Fatalf("filtered delegation spent = %q, want 0.300000", got.GetDelegationSpentUsd())
	}

	// An empty future window returns zeros, not stale period totals.
	futureStart := time.Now().UTC().Add(24 * time.Hour)
	futureEnd := futureStart.Add(24 * time.Hour)
	resp, err = f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
		PeriodStart: timestamppb.New(futureStart),
		PeriodEnd:   timestamppb.New(futureEnd),
		GroupBy:     adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL,
	}))
	if err != nil {
		t.Fatalf("GetUsageSummary empty period: %v", err)
	}
	got = resp.Msg
	if got.GetTotalSpentUsd() != "0.000000" || got.GetReservedUsd() != "0.000000" ||
		got.GetDelegationSpentUsd() != "0.000000" || got.GetSessionCount() != 0 || got.GetMessageCount() != 0 {
		t.Fatalf("empty period totals = %+v", got)
	}
	if len(got.GetSeries()) != 0 {
		t.Fatalf("empty period series = %+v, want none", got.GetSeries())
	}
	if got.GetUtilization() != 0 {
		t.Fatalf("empty period utilization = %f, want 0", got.GetUtilization())
	}
}

func TestGetUsageSummaryGroupBy(t *testing.T) {
	f := newFixture(t)

	seriesFor := func(group adminv1.UsageGroupBy) []*adminv1.UsageSeriesPoint {
		t.Helper()
		resp, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
			WorkspaceId: f.ws.String(),
			GroupBy:     group,
		}))
		if err != nil {
			t.Fatalf("GetUsageSummary group %s: %v", group, err)
		}
		return resp.Msg.GetSeries()
	}

	modelSeries := seriesFor(adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL)
	if len(modelSeries) != 1 {
		t.Fatalf("model series = %+v, want one model", modelSeries)
	}
	point := modelSeries[0]
	if point.GetKey() != f.modelID.String() || point.GetSpentUsd() != "1.900000" ||
		point.GetInputTokens() != 150 || point.GetOutputTokens() != 80 || point.GetSessionCount() != 2 {
		t.Fatalf("model series point = %+v", point)
	}

	deviceSeries := seriesFor(adminv1.UsageGroupBy_USAGE_GROUP_BY_DEVICE)
	if len(deviceSeries) != 1 || deviceSeries[0].GetKey() != f.deviceGranted.String() ||
		deviceSeries[0].GetSpentUsd() != "1.900000" || deviceSeries[0].GetSessionCount() != 2 {
		t.Fatalf("device series = %+v", deviceSeries)
	}

	agentSeries := seriesFor(adminv1.UsageGroupBy_USAGE_GROUP_BY_AGENT)
	byAgent := map[string]*adminv1.UsageSeriesPoint{}
	for _, p := range agentSeries {
		byAgent[p.GetKey()] = p
	}
	if len(byAgent) != 2 {
		t.Fatalf("agent series = %+v, want two agents", agentSeries)
	}
	if got := byAgent[f.agentID.String()]; got == nil || got.GetSpentUsd() != "1.500000" || got.GetSessionCount() != 1 {
		t.Fatalf("primary agent series = %+v", got)
	}
	if got := byAgent[f.globalAgentID.String()]; got == nil || got.GetSpentUsd() != "0.400000" || got.GetSessionCount() != 1 {
		t.Fatalf("global agent series = %+v", got)
	}

	daySeries := seriesFor(adminv1.UsageGroupBy_USAGE_GROUP_BY_DAY)
	var dayTotal float64
	for _, p := range daySeries {
		if len(p.GetKey()) != len("2006-01-02") || strings.Count(p.GetKey(), "-") != 2 {
			t.Fatalf("day key = %q, want YYYY-MM-DD", p.GetKey())
		}
		dayTotal += parseTestUSD(t, p.GetSpentUsd())
	}
	if len(daySeries) < 1 || dayTotal < 1.899 || dayTotal > 1.901 {
		t.Fatalf("day series = %+v total %f, want 1.9", daySeries, dayTotal)
	}

	// limit caps the series after ordering by spend DESC.
	limited, err := f.adminSvc.GetUsageSummary(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.GetUsageSummaryRequest{
		WorkspaceId: f.ws.String(),
		GroupBy:     adminv1.UsageGroupBy_USAGE_GROUP_BY_AGENT,
		Limit:       1,
	}))
	if err != nil {
		t.Fatalf("GetUsageSummary limited series: %v", err)
	}
	if len(limited.Msg.GetSeries()) != 1 || limited.Msg.GetSeries()[0].GetKey() != f.agentID.String() {
		t.Fatalf("limited agent series = %+v, want the higher-spend agent", limited.Msg.GetSeries())
	}
}

func TestListUsageRecords(t *testing.T) {
	f := newFixture(t)

	// 2 sessions + 4 messages (one unsettled) + 1 delegation.
	resp, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.member, &f.ws), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.ws.String(),
	}))
	if err != nil {
		t.Fatalf("ListUsageRecords as member: %v", err)
	}
	if resp.Msg.GetTotalCount() != 7 || len(resp.Msg.GetRecords()) != 7 {
		t.Fatalf("records = %d total=%d, want 7", len(resp.Msg.GetRecords()), resp.Msg.GetTotalCount())
	}
	var sawSession, sawMessage, sawDelegation bool
	for _, record := range resp.Msg.GetRecords() {
		switch r := record.GetRecord().(type) {
		case *adminv1.UsageRecord_Session:
			sawSession = true
			if r.Session.GetId() == "" || r.Session.GetSpentUsd() == "" {
				t.Fatalf("incomplete session record: %+v", r.Session)
			}
		case *adminv1.UsageRecord_Message:
			sawMessage = true
			if r.Message.GetSessionId() == "" {
				t.Fatalf("incomplete message record: %+v", r.Message)
			}
			// No message content or prompt fields exist on the projection.
			if strings.Contains(r.Message.String(), "deploy window") {
				t.Fatalf("message record leaked content: %+v", r.Message)
			}
		case *adminv1.UsageRecord_Delegation:
			sawDelegation = true
			if r.Delegation.GetBudgetLimitUsd() == "" || r.Delegation.GetSpentUsd() == "" {
				t.Fatalf("incomplete delegation record: %+v", r.Delegation)
			}
		default:
			t.Fatalf("unexpected record type %T", record.GetRecord())
		}
	}
	if !sawSession || !sawMessage || !sawDelegation {
		t.Fatalf("record kinds seen: session=%v message=%v delegation=%v", sawSession, sawMessage, sawDelegation)
	}

	cases := []struct {
		name string
		req  *adminv1.ListUsageRecordsRequest
		want int
	}{
		{"sessions", &adminv1.ListUsageRecordsRequest{WorkspaceId: f.ws.String(), Kind: adminv1.UsageRecordKind_USAGE_RECORD_KIND_SESSION}, 2},
		{"messages", &adminv1.ListUsageRecordsRequest{WorkspaceId: f.ws.String(), Kind: adminv1.UsageRecordKind_USAGE_RECORD_KIND_MESSAGE}, 4},
		{"delegations", &adminv1.ListUsageRecordsRequest{WorkspaceId: f.ws.String(), Kind: adminv1.UsageRecordKind_USAGE_RECORD_KIND_DELEGATION}, 1},
		{"session filter", &adminv1.ListUsageRecordsRequest{WorkspaceId: f.ws.String(), SessionId: f.usageSessionA.String()}, 4},
		{"agent filter", &adminv1.ListUsageRecordsRequest{WorkspaceId: f.ws.String(), AgentId: f.agentID.String()}, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(tc.req))
			if err != nil {
				t.Fatalf("ListUsageRecords %s: %v", tc.name, err)
			}
			if int(got.Msg.GetTotalCount()) != tc.want || len(got.Msg.GetRecords()) != tc.want {
				t.Fatalf("records = %d total=%d, want %d", len(got.Msg.GetRecords()), got.Msg.GetTotalCount(), tc.want)
			}
		})
	}

	start := time.Now().UTC().Add(-4 * time.Hour)
	end := time.Now().UTC().Add(-30 * time.Minute)
	filtered, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.ws.String(),
		From:        timestamppb.New(start),
		To:          timestamppb.New(end),
	}))
	if err != nil {
		t.Fatalf("ListUsageRecords date filter: %v", err)
	}
	if filtered.Msg.GetTotalCount() != 4 {
		t.Fatalf("date-filtered total = %d, want 4", filtered.Msg.GetTotalCount())
	}

	// Pagination is stable over created_at DESC, id DESC.
	page, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.viewer, &f.ws), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.ws.String(), Limit: 2, Offset: 2,
	}))
	if err != nil {
		t.Fatalf("ListUsageRecords pagination: %v", err)
	}
	if len(page.Msg.GetRecords()) != 2 || page.Msg.GetTotalCount() != 7 {
		t.Fatalf("page = %d total=%d, want 2/7", len(page.Msg.GetRecords()), page.Msg.GetTotalCount())
	}

	// Tenant isolation and scope mismatch.
	if _, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.ws.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign usage records = %v, want PermissionDenied", err)
	}
	other, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.outsider, &f.otherWS), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.otherWS.String(),
	}))
	if err != nil {
		t.Fatalf("ListUsageRecords other workspace: %v", err)
	}
	for _, record := range other.Msg.GetRecords() {
		if record.GetMessage().GetId() == f.usageMessageA1.String() {
			t.Fatal("cross-tenant usage record leaked")
		}
	}
	if other.Msg.GetTotalCount() != 2 { // one session + one message
		t.Fatalf("other workspace records = %d, want 2", other.Msg.GetTotalCount())
	}

	// System owner can query any workspace's records.
	systemAll, err := f.adminSvc.ListUsageRecords(f.ctxFor(f.owner, nil), connect.NewRequest(&adminv1.ListUsageRecordsRequest{
		WorkspaceId: f.otherWS.String(),
	}))
	if err != nil {
		t.Fatalf("system owner records: %v", err)
	}
	if systemAll.Msg.GetTotalCount() != 2 {
		t.Fatalf("system owner other-workspace records = %d, want 2", systemAll.Msg.GetTotalCount())
	}
}

func parseTestUSD(t *testing.T, raw string) float64 {
	t.Helper()
	amount, err := protocol.ParseUSD(raw)
	if err != nil {
		t.Fatalf("parse usd %q: %v", raw, err)
	}
	return float64(amount) / float64(protocol.MicrosPerUSD)
}
