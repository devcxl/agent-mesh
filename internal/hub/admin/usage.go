package admin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultSeriesLimit = 50
	maxSeriesLimit     = 200
)

// GetUsageSummary aggregates workspace spend for an effective period. See the
// proto comments and sql/queries/admin.sql for the accounting rules: session
// spend is the single total, settled message cost drives series, and delegation
// budget is reported separately.
func (s *Service) GetUsageSummary(
	ctx context.Context,
	req *connect.Request[adminv1.GetUsageSummaryRequest],
) (*connect.Response[adminv1.GetUsageSummaryResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	groupBy, err := usageGroupByFromProto(req.Msg.GetGroupBy())
	if err != nil {
		return nil, err
	}
	seriesLimit, err := normalizeSeriesLimit(req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	reqStart, reqEnd, err := parseOptionalWindow(req.Msg.GetPeriodStart(), req.Msg.GetPeriodEnd())
	if err != nil {
		return nil, err
	}

	resp := &adminv1.GetUsageSummaryResponse{}
	txErr := s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		budget, err := q.AdminUsageWorkspaceBudget(ctx, pgUUID(wsID))
		if err != nil {
			return fmt.Errorf("read workspace budget: %w", err)
		}
		periodStart, periodEnd := resolveUsagePeriod(reqStart, reqEnd, budget.BudgetPeriodStart)

		// A closed period that exactly matches an immutable rollover snapshot is
		// served from history. The current live budget period always stays live.
		if snap, ok, err := closedUsageSnapshot(ctx, q, wsID, periodStart, periodEnd, budget); err != nil {
			return err
		} else if !ok {
			sessionTotals, err := q.AdminUsageSessionTotals(ctx, db.AdminUsageSessionTotalsParams{
				WorkspaceID: pgUUID(wsID),
				PeriodStart: pgtype.Timestamptz{Time: periodStart, Valid: true},
				PeriodEnd:   pgtype.Timestamptz{Time: periodEnd, Valid: true},
			})
			if err != nil {
				return fmt.Errorf("session usage totals: %w", err)
			}
			messageTotals, err := q.AdminUsageMessageTotals(ctx, db.AdminUsageMessageTotalsParams{
				WorkspaceID: pgUUID(wsID),
				PeriodStart: pgtype.Timestamptz{Time: periodStart, Valid: true},
				PeriodEnd:   pgtype.Timestamptz{Time: periodEnd, Valid: true},
			})
			if err != nil {
				return fmt.Errorf("message usage totals: %w", err)
			}
			delegationTotals, err := q.AdminUsageDelegationTotals(ctx, db.AdminUsageDelegationTotalsParams{
				WorkspaceID: pgUUID(wsID),
				PeriodStart: pgtype.Timestamptz{Time: periodStart, Valid: true},
				PeriodEnd:   pgtype.Timestamptz{Time: periodEnd, Valid: true},
			})
			if err != nil {
				return fmt.Errorf("delegation usage totals: %w", err)
			}

			totalSpent, err := formatUSD(sessionTotals.SpentUsd)
			if err != nil {
				return fmt.Errorf("format total spent: %w", err)
			}
			reserved, err := formatUSD(sessionTotals.ReservedUsd)
			if err != nil {
				return fmt.Errorf("format reserved: %w", err)
			}
			budgetUSD, err := formatUSD(budget.MonthlyBudgetUsd)
			if err != nil {
				return fmt.Errorf("format workspace budget: %w", err)
			}
			delegationSpent, err := formatUSD(delegationTotals.SpentUsd)
			if err != nil {
				return fmt.Errorf("format delegation spent: %w", err)
			}
			delegationReserved, err := formatUSD(delegationTotals.ReservedUsd)
			if err != nil {
				return fmt.Errorf("format delegation reserved: %w", err)
			}

			resp.TotalSpentUsd = totalSpent
			resp.ReservedUsd = reserved
			resp.BudgetUsd = budgetUSD
			resp.SessionCount = sessionTotals.SessionCount
			resp.MessageCount = messageTotals.MessageCount
			resp.DelegationSpentUsd = delegationSpent
			resp.DelegationReservedUsd = delegationReserved
			resp.Utilization = utilization(sessionTotals.SpentUsd, budget.MonthlyBudgetUsd)
			resp.PeriodStart = timestamppb.New(periodStart)
			resp.PeriodEnd = timestamppb.New(periodEnd)
			resp.BudgetPeriodStart = timestamppb.New(budget.BudgetPeriodStart.Time)
			resp.GeneratedAt = timestamppb.Now()
			resp.Source = usageSourceLive
		} else {
			if err := applyUsageSnapshot(resp, snap, budget, periodStart, periodEnd); err != nil {
				return err
			}
		}

		if groupBy == "" || seriesLimit == 0 {
			return nil
		}
		series, err := adminUsageSeries(ctx, q, wsID, periodStart, periodEnd, groupBy, seriesLimit)
		if err != nil {
			return err
		}
		resp.Series = series
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "usage summary failed")
	}
	return connect.NewResponse(resp), nil
}

// ListUsageRecords returns a typed, paginated feed of session/message/delegation
// spend rows. It never joins message content or prompts.
func (s *Service) ListUsageRecords(
	ctx context.Context,
	req *connect.Request[adminv1.ListUsageRecordsRequest],
) (*connect.Response[adminv1.ListUsageRecordsResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	kind, err := usageKindFilter(req.Msg.GetKind())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}
	fromTS, toTS, err := parseOptionalWindow(req.Msg.GetFrom(), req.Msg.GetTo())
	if err != nil {
		return nil, err
	}
	sessionID, err := parseOptionalUUID(req.Msg.GetSessionId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	agentID, err := parseOptionalUUID(req.Msg.GetAgentId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid agent_id"))
	}

	resp := &adminv1.ListUsageRecordsResponse{}
	txErr := s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		countParams := db.AdminCountUsageSessionRecordsParams{
			WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
			SessionID: sessionID, AgentID: agentID,
		}
		var total int64
		if kind == "" || kind == "session" {
			n, err := q.AdminCountUsageSessionRecords(ctx, countParams)
			if err != nil {
				return fmt.Errorf("count session records: %w", err)
			}
			total += n
		}
		if kind == "" || kind == "message" {
			n, err := q.AdminCountUsageMessageRecords(ctx, db.AdminCountUsageMessageRecordsParams{
				WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
				SessionID: sessionID, AgentID: agentID,
			})
			if err != nil {
				return fmt.Errorf("count message records: %w", err)
			}
			total += n
		}
		if kind == "" || kind == "delegation" {
			n, err := q.AdminCountUsageDelegationRecords(ctx, db.AdminCountUsageDelegationRecordsParams{
				WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
				SessionID: sessionID, AgentID: agentID,
			})
			if err != nil {
				return fmt.Errorf("count delegation records: %w", err)
			}
			total += n
		}

		var kindParam *string
		if kind != "" {
			kindParam = &kind
		}
		rows, err := q.AdminListUsageRecords(ctx, db.AdminListUsageRecordsParams{
			WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
			SessionID: sessionID, AgentID: agentID, Kind: kindParam,
			PageLimit: limit, PageOffset: offset,
		})
		if err != nil {
			return fmt.Errorf("list usage records: %w", err)
		}
		for _, row := range rows {
			record, err := usageRecordFromRow(row)
			if err != nil {
				return err
			}
			resp.Records = append(resp.Records, record)
		}
		resp.TotalCount = total
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "list usage records failed")
	}
	return connect.NewResponse(resp), nil
}

func usageRecordFromRow(row db.AdminListUsageRecordsRow) (*adminv1.UsageRecord, error) {
	switch row.Kind {
	case "session":
		spent, err := formatUSD(row.SpentUsd)
		if err != nil {
			return nil, fmt.Errorf("format session spent: %w", err)
		}
		reserved, err := formatUSD(row.ReservedUsd)
		if err != nil {
			return nil, fmt.Errorf("format session reserved: %w", err)
		}
		maxBudget, err := formatUSD(row.MaxBudgetUsd)
		if err != nil {
			return nil, fmt.Errorf("format session max budget: %w", err)
		}
		return &adminv1.UsageRecord{Record: &adminv1.UsageRecord_Session{Session: &adminv1.SessionUsageRecord{
			Id: pgUUIDString(row.ID), AgentId: pgUUIDString(row.AgentID), DeviceId: pgUUIDString(row.DeviceID),
			Status: row.Status, SpentUsd: spent, ReservedUsd: reserved, MaxBudgetUsd: maxBudget,
			CreatedAt: timestampOrNil(row.CreatedAt), UpdatedAt: timestampOrNil(row.UpdatedAt),
		}}}, nil
	case "message":
		cost, err := formatUSD(row.CostUsd)
		if err != nil {
			return nil, fmt.Errorf("format message cost: %w", err)
		}
		role := ""
		if row.Role != nil {
			role = *row.Role
		}
		return &adminv1.UsageRecord{Record: &adminv1.UsageRecord_Message{Message: &adminv1.MessageUsageRecord{
			Id: pgUUIDString(row.ID), SessionId: pgUUIDString(row.SessionID),
			ModelId: pgUUIDString(row.ModelID), DeviceId: pgUUIDString(row.DeviceID),
			Role: role, Status: row.Status, CostUsd: cost,
			InputTokens: row.InputTokens, OutputTokens: row.OutputTokens,
			CreatedAt: timestampOrNil(row.CreatedAt), SettledAt: timestampOrNil(row.SettledAt),
		}}}, nil
	case "delegation":
		budgetLimit, err := formatUSD(row.BudgetLimitUsd)
		if err != nil {
			return nil, fmt.Errorf("format delegation budget: %w", err)
		}
		spent, err := formatUSD(row.SpentUsd)
		if err != nil {
			return nil, fmt.Errorf("format delegation spent: %w", err)
		}
		reserved, err := formatUSD(row.ReservedUsd)
		if err != nil {
			return nil, fmt.Errorf("format delegation reserved: %w", err)
		}
		return &adminv1.UsageRecord{Record: &adminv1.UsageRecord_Delegation{Delegation: &adminv1.DelegationUsageRecord{
			Id: pgUUIDString(row.ID), ParentSessionId: pgUUIDString(row.SessionID),
			ChildSessionId: pgUUIDString(row.ChildSessionID),
			SourceAgentId:  pgUUIDString(row.SourceAgentID), TargetAgentId: pgUUIDString(row.TargetAgentID),
			Status: row.Status, BudgetLimitUsd: budgetLimit, SpentUsd: spent, ReservedUsd: reserved,
			CreatedAt: timestampOrNil(row.CreatedAt), CompletedAt: timestampOrNil(row.CompletedAt),
		}}}, nil
	default:
		return nil, fmt.Errorf("unknown usage record kind %q", row.Kind)
	}
}

func usageGroupByFromProto(group adminv1.UsageGroupBy) (string, error) {
	switch group {
	case adminv1.UsageGroupBy_USAGE_GROUP_BY_UNSPECIFIED:
		return "", nil
	case adminv1.UsageGroupBy_USAGE_GROUP_BY_MODEL:
		return "model", nil
	case adminv1.UsageGroupBy_USAGE_GROUP_BY_DEVICE:
		return "device", nil
	case adminv1.UsageGroupBy_USAGE_GROUP_BY_DAY:
		return "day", nil
	case adminv1.UsageGroupBy_USAGE_GROUP_BY_AGENT:
		return "agent", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported group_by %s", group))
	}
}

func usageKindFilter(kind adminv1.UsageRecordKind) (string, error) {
	switch kind {
	case adminv1.UsageRecordKind_USAGE_RECORD_KIND_UNSPECIFIED:
		return "", nil
	case adminv1.UsageRecordKind_USAGE_RECORD_KIND_SESSION:
		return "session", nil
	case adminv1.UsageRecordKind_USAGE_RECORD_KIND_MESSAGE:
		return "message", nil
	case adminv1.UsageRecordKind_USAGE_RECORD_KIND_DELEGATION:
		return "delegation", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported usage kind %s", kind))
	}
}

func normalizeSeriesLimit(limit int32) (int32, error) {
	if limit < 0 {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if limit == 0 {
		return defaultSeriesLimit, nil
	}
	if limit > maxSeriesLimit {
		return maxSeriesLimit, nil
	}
	return limit, nil
}

func parseOptionalWindow(
	startTS, endTS *timestamppb.Timestamp,
) (reqStart, reqEnd *time.Time, err error) {
	if startTS != nil {
		if err := startTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid period_start: %w", err))
		}
		t := startTS.AsTime()
		reqStart = &t
	}
	if endTS != nil {
		if err := endTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid period_end: %w", err))
		}
		t := endTS.AsTime()
		reqEnd = &t
	}
	if reqStart != nil && reqEnd != nil && !reqEnd.After(*reqStart) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("period_end must be after period_start"))
	}
	return reqStart, reqEnd, nil
}

// resolveUsagePeriod defaults to the workspace's current budget period and
// derives the missing bound when only one is supplied.
func resolveUsagePeriod(reqStart, reqEnd *time.Time, budgetStart pgtype.Timestamptz) (time.Time, time.Time) {
	anchor := time.Now().UTC()
	if budgetStart.Valid {
		anchor = budgetStart.Time.UTC()
	} else {
		anchor = time.Date(anchor.Year(), anchor.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	switch {
	case reqStart == nil && reqEnd == nil:
		return anchor, anchor.AddDate(0, 1, 0)
	case reqStart == nil:
		start := reqEnd.AddDate(0, -1, 0)
		return start, *reqEnd
	case reqEnd == nil:
		return *reqStart, reqStart.AddDate(0, 1, 0)
	default:
		return *reqStart, *reqEnd
	}
}

func timePtrToPG(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func parseOptionalUUID(raw string) (pgtype.UUID, error) {
	if raw == "" {
		return pgtype.UUID{}, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return pgtype.UUID{}, errors.New("invalid uuid")
	}
	return pgUUID(id), nil
}

func formatUSD(n pgtype.Numeric) (string, error) {
	if !n.Valid {
		return protocol.USDAmount(0).String(), nil
	}
	amount, err := protocol.FromPGNumeric(n)
	if err != nil {
		return "", err
	}
	return amount.String(), nil
}

func utilization(spent, budget pgtype.Numeric) float64 {
	if !budget.Valid {
		return 0
	}
	spentAmount, err := protocol.FromPGNumeric(spent)
	if err != nil {
		return 0
	}
	budgetAmount, err := protocol.FromPGNumeric(budget)
	if err != nil || budgetAmount <= 0 {
		return 0
	}
	ratio := float64(spentAmount) / float64(budgetAmount)
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return 0
	}
	if ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return ratio
}
