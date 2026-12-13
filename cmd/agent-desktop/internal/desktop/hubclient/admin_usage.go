package hubclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
)

// UsageGroupBy values mirror admin.v1.UsageGroupBy without leaking protobuf
// enums into the app. The empty string means "no series".
const (
	UsageGroupNone   = ""
	UsageGroupModel  = "model"
	UsageGroupDevice = "device"
	UsageGroupDay    = "day"
	UsageGroupAgent  = "agent"
)

// Usage record kinds mirror admin.v1.UsageRecordKind. "all" is the UI's
// no-filter value and maps to UNSPECIFIED.
const (
	UsageKindAll        = "all"
	UsageKindSession    = "session"
	UsageKindMessage    = "message"
	UsageKindDelegation = "delegation"
)

// UsageSeriesPoint is one grouped spend row. No floats are computed here: USD
// stays the Hub's fixed-point string until the view formats it.
type UsageSeriesPoint struct {
	Key          string
	SpentUSD     string
	InputTokens  int64
	OutputTokens int64
	SessionCount int64
}

// Usage summary sources mirror GetUsageSummaryResponse.source.
const (
	UsageSourceLive     = "live"
	UsageSourceSnapshot = "snapshot"
)

// UsageSummary is GetUsageSummary's projection. TotalSpentUSD is the single
// accounting source (SUM(sessions.spent_usd)); delegation spend is reported
// separately and never added to it. Source is "live" for the current rows or
// "snapshot" when a closed period exactly matches an immutable snapshot.
type UsageSummary struct {
	TotalSpentUSD         string
	ReservedUSD           string
	BudgetUSD             string
	Utilization           float64
	SessionCount          int64
	MessageCount          int64
	DelegationSpentUSD    string
	DelegationReservedUSD string
	PeriodStart           time.Time
	PeriodEnd             time.Time
	BudgetPeriodStart     time.Time
	GeneratedAt           time.Time
	Source                string
	Series                []UsageSeriesPoint
}

// Unlimited reports that the workspace has no monthly budget (the Hub reports
// "0.000000" in that case).
func (s UsageSummary) Unlimited() bool {
	raw := strings.TrimSpace(s.BudgetUSD)
	return raw == "" || raw == "0" || raw == "0.000000" || raw == "0.0000000"
}

// UsageSummaryInput filters a usage aggregation.
type UsageSummaryInput struct {
	WorkspaceID string
	PeriodStart time.Time
	PeriodEnd   time.Time
	GroupBy     string
	Limit       int32
}

// SessionUsageRecord is one session spend row.
type SessionUsageRecord struct {
	ID           string
	AgentID      string
	DeviceID     string
	Status       string
	SpentUSD     string
	ReservedUSD  string
	MaxBudgetUSD string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// MessageUsageRecord is one settled message spend row. It never carries
// content or prompts.
type MessageUsageRecord struct {
	ID           string
	SessionID    string
	ModelID      string
	DeviceID     string
	Role         string
	Status       string
	CostUSD      string
	InputTokens  int64
	OutputTokens int64
	CreatedAt    time.Time
	SettledAt    time.Time
}

// DelegationUsageRecord is one delegation spend row.
type DelegationUsageRecord struct {
	ID              string
	ParentSessionID string
	ChildSessionID  string
	SourceAgentID   string
	TargetAgentID   string
	Status          string
	BudgetLimitUSD  string
	SpentUSD        string
	ReservedUSD     string
	CreatedAt       time.Time
	CompletedAt     time.Time
}

// UsageRecord is a typed usage feed row. Exactly one pointer is set and Kind
// names it ("session", "message" or "delegation").
type UsageRecord struct {
	Kind       string
	Session    *SessionUsageRecord
	Message    *MessageUsageRecord
	Delegation *DelegationUsageRecord
}

// UsageRecordPage is one page of ListUsageRecords.
type UsageRecordPage struct {
	Records []UsageRecord
	Total   int64
}

// ListUsageRecordsInput filters the usage feed.
type ListUsageRecordsInput struct {
	WorkspaceID string
	Kind        string
	From        time.Time
	To          time.Time
	Limit       int32
	Offset      int32
	SessionID   string
	AgentID     string
}

// GetUsageSummary aggregates one workspace's spend and optional series.
func (c *Client) GetUsageSummary(ctx context.Context, in UsageSummaryInput) (UsageSummary, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return UsageSummary{}, err
	}
	groupBy, err := usageGroupByEnum(in.GroupBy)
	if err != nil {
		return UsageSummary{}, err
	}
	req := &adminv1.GetUsageSummaryRequest{
		WorkspaceId: in.WorkspaceID,
		GroupBy:     groupBy,
		Limit:       in.Limit,
		PeriodStart: optionalTimestamp(in.PeriodStart),
		PeriodEnd:   optionalTimestamp(in.PeriodEnd),
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.GetUsageSummaryResponse], error) {
		return c.admin.GetUsageSummary(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return UsageSummary{}, mapAdminError(err)
	}
	summary := UsageSummary{
		TotalSpentUSD:         resp.GetTotalSpentUsd(),
		ReservedUSD:           resp.GetReservedUsd(),
		BudgetUSD:             resp.GetBudgetUsd(),
		Utilization:           resp.GetUtilization(),
		SessionCount:          resp.GetSessionCount(),
		MessageCount:          resp.GetMessageCount(),
		DelegationSpentUSD:    resp.GetDelegationSpentUsd(),
		DelegationReservedUSD: resp.GetDelegationReservedUsd(),
		PeriodStart:           timestampTime(resp.GetPeriodStart()),
		PeriodEnd:             timestampTime(resp.GetPeriodEnd()),
		BudgetPeriodStart:     timestampTime(resp.GetBudgetPeriodStart()),
		GeneratedAt:           timestampTime(resp.GetGeneratedAt()),
		Source:                usageSourceLabel(resp.GetSource()),
	}
	for _, point := range resp.GetSeries() {
		summary.Series = append(summary.Series, UsageSeriesPoint{
			Key:          point.GetKey(),
			SpentUSD:     point.GetSpentUsd(),
			InputTokens:  point.GetInputTokens(),
			OutputTokens: point.GetOutputTokens(),
			SessionCount: point.GetSessionCount(),
		})
	}
	return summary, nil
}

// ListUsageRecords pages the typed session/message/delegation spend feed.
func (c *Client) ListUsageRecords(ctx context.Context, in ListUsageRecordsInput) (UsageRecordPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return UsageRecordPage{}, err
	}
	kind, err := usageKindEnum(in.Kind)
	if err != nil {
		return UsageRecordPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListUsageRecordsResponse], error) {
		return c.admin.ListUsageRecords(ctx, c.withAuth(connect.NewRequest(&adminv1.ListUsageRecordsRequest{
			WorkspaceId: in.WorkspaceID,
			Kind:        kind,
			From:        optionalTimestamp(in.From),
			To:          optionalTimestamp(in.To),
			Limit:       in.Limit,
			Offset:      in.Offset,
			SessionId:   strings.TrimSpace(in.SessionID),
			AgentId:     strings.TrimSpace(in.AgentID),
		})))
	})
	if err != nil {
		return UsageRecordPage{}, mapAdminError(err)
	}
	page := UsageRecordPage{Total: resp.GetTotalCount()}
	for _, record := range resp.GetRecords() {
		if mapped, ok := usageRecordFromProto(record); ok {
			page.Records = append(page.Records, mapped)
		}
	}
	return page, nil
}

func usageRecordFromProto(record *adminv1.UsageRecord) (UsageRecord, bool) {
	switch {
	case record.GetSession() != nil:
		row := record.GetSession()
		return UsageRecord{Kind: UsageKindSession, Session: &SessionUsageRecord{
			ID:           row.GetId(),
			AgentID:      row.GetAgentId(),
			DeviceID:     row.GetDeviceId(),
			Status:       row.GetStatus(),
			SpentUSD:     row.GetSpentUsd(),
			ReservedUSD:  row.GetReservedUsd(),
			MaxBudgetUSD: row.GetMaxBudgetUsd(),
			CreatedAt:    timestampTime(row.GetCreatedAt()),
			UpdatedAt:    timestampTime(row.GetUpdatedAt()),
		}}, true
	case record.GetMessage() != nil:
		row := record.GetMessage()
		return UsageRecord{Kind: UsageKindMessage, Message: &MessageUsageRecord{
			ID:           row.GetId(),
			SessionID:    row.GetSessionId(),
			ModelID:      row.GetModelId(),
			DeviceID:     row.GetDeviceId(),
			Role:         row.GetRole(),
			Status:       row.GetStatus(),
			CostUSD:      row.GetCostUsd(),
			InputTokens:  row.GetInputTokens(),
			OutputTokens: row.GetOutputTokens(),
			CreatedAt:    timestampTime(row.GetCreatedAt()),
			SettledAt:    timestampTime(row.GetSettledAt()),
		}}, true
	case record.GetDelegation() != nil:
		row := record.GetDelegation()
		return UsageRecord{Kind: UsageKindDelegation, Delegation: &DelegationUsageRecord{
			ID:              row.GetId(),
			ParentSessionID: row.GetParentSessionId(),
			ChildSessionID:  row.GetChildSessionId(),
			SourceAgentID:   row.GetSourceAgentId(),
			TargetAgentID:   row.GetTargetAgentId(),
			Status:          row.GetStatus(),
			BudgetLimitUSD:  row.GetBudgetLimitUsd(),
			SpentUSD:        row.GetSpentUsd(),
			ReservedUSD:     row.GetReservedUsd(),
			CreatedAt:       timestampTime(row.GetCreatedAt()),
			CompletedAt:     timestampTime(row.GetCompletedAt()),
		}}, true
	}
	return UsageRecord{}, false
}

func usageSourceLabel(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case UsageSourceSnapshot:
		return UsageSourceSnapshot
	case UsageSourceLive:
		return UsageSourceLive
	default:
		return UsageSourceLive
	}
}

// UsageSnapshot is one immutable closed-period aggregate. DimensionsJSON is a
// bounded aggregate object (model/device/agent/day totals); it never contains
// message content.
type UsageSnapshot struct {
	ID                    string
	WorkspaceID           string
	PeriodKind            string
	PeriodStart           time.Time
	PeriodEnd             time.Time
	TotalSpentUSD         string
	ReservedUSD           string
	SettledMessageCostUSD string
	DelegationSpentUSD    string
	DelegationReservedUSD string
	SessionCount          int64
	MessageCount          int64
	DimensionsJSON        string
	GeneratedAt           time.Time
	CreatedAt             time.Time
}

// UsageSnapshotPage is one page of ListUsageSnapshots.
type UsageSnapshotPage struct {
	Snapshots []UsageSnapshot
	Total     int64
}

// ListUsageSnapshotsInput filters closed-period snapshots.
type ListUsageSnapshotsInput struct {
	WorkspaceID string
	PeriodStart time.Time
	PeriodEnd   time.Time
	Limit       int32
	Offset      int32
}

// ListUsageSnapshots pages the immutable closed-period usage snapshots.
func (c *Client) ListUsageSnapshots(ctx context.Context, in ListUsageSnapshotsInput) (UsageSnapshotPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return UsageSnapshotPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListUsageSnapshotsResponse], error) {
		return c.admin.ListUsageSnapshots(ctx, c.withAuth(connect.NewRequest(&adminv1.ListUsageSnapshotsRequest{
			WorkspaceId: strings.TrimSpace(in.WorkspaceID),
			PeriodStart: optionalTimestamp(in.PeriodStart),
			PeriodEnd:   optionalTimestamp(in.PeriodEnd),
			Limit:       in.Limit,
			Offset:      in.Offset,
		})))
	})
	if err != nil {
		return UsageSnapshotPage{}, mapAdminError(err)
	}
	page := UsageSnapshotPage{Total: resp.GetTotalCount()}
	for _, snapshot := range resp.GetSnapshots() {
		page.Snapshots = append(page.Snapshots, usageSnapshotFromProto(snapshot))
	}
	return page, nil
}

func usageSnapshotFromProto(snapshot *adminv1.UsageSnapshot) UsageSnapshot {
	if snapshot == nil {
		return UsageSnapshot{}
	}
	return UsageSnapshot{
		ID:                    snapshot.GetId(),
		WorkspaceID:           snapshot.GetWorkspaceId(),
		PeriodKind:            normalizeEnum(snapshot.GetPeriodKind().String(), "USAGE_PERIOD_KIND_"),
		PeriodStart:           timestampTime(snapshot.GetPeriodStart()),
		PeriodEnd:             timestampTime(snapshot.GetPeriodEnd()),
		TotalSpentUSD:         snapshot.GetTotalSpentUsd(),
		ReservedUSD:           snapshot.GetReservedUsd(),
		SettledMessageCostUSD: snapshot.GetSettledMessageCostUsd(),
		DelegationSpentUSD:    snapshot.GetDelegationSpentUsd(),
		DelegationReservedUSD: snapshot.GetDelegationReservedUsd(),
		SessionCount:          snapshot.GetSessionCount(),
		MessageCount:          snapshot.GetMessageCount(),
		DimensionsJSON:        snapshot.GetDimensionsJson(),
		GeneratedAt:           timestampTime(snapshot.GetGeneratedAt()),
		CreatedAt:             timestampTime(snapshot.GetCreatedAt()),
	}
}

func optionalTimestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func usageGroupByEnum(groupBy string) (adminv1.UsageGroupBy, error) {
	switch strings.ToLower(strings.TrimSpace(groupBy)) {
	case "", "none":
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_UNSPECIFIED, nil
	case UsageGroupModel:
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL, nil
	case UsageGroupDevice:
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_DEVICE, nil
	case UsageGroupDay:
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_DAY, nil
	case UsageGroupAgent:
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_AGENT, nil
	default:
		return adminv1.UsageGroupBy_USAGE_GROUP_BY_UNSPECIFIED, fmt.Errorf("hubclient: unsupported usage group %q", groupBy)
	}
}

func usageKindEnum(kind string) (adminv1.UsageRecordKind, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", UsageKindAll:
		return adminv1.UsageRecordKind_USAGE_RECORD_KIND_UNSPECIFIED, nil
	case UsageKindSession:
		return adminv1.UsageRecordKind_USAGE_RECORD_KIND_SESSION, nil
	case UsageKindMessage:
		return adminv1.UsageRecordKind_USAGE_RECORD_KIND_MESSAGE, nil
	case UsageKindDelegation:
		return adminv1.UsageRecordKind_USAGE_RECORD_KIND_DELEGATION, nil
	default:
		return adminv1.UsageRecordKind_USAGE_RECORD_KIND_UNSPECIFIED, fmt.Errorf("hubclient: unsupported usage record kind %q", kind)
	}
}
