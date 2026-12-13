package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	usageSourceLive     = "live"
	usageSourceSnapshot = "snapshot"

	usagePeriodKindBudgetPeriod = "budget_period"
)

// ListUsageSnapshots returns immutable closed-period snapshots for one
// workspace. Members and viewers can read; a non-member is denied by the
// scope transaction and RLS, and system owner/admins retain the same
// cross-workspace read behavior as GetUsageSummary.
func (s *Service) ListUsageSnapshots(
	ctx context.Context,
	req *connect.Request[adminv1.ListUsageSnapshotsRequest],
) (*connect.Response[adminv1.ListUsageSnapshotsResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}
	fromTS, toTS, err := parseOptionalWindow(req.Msg.GetPeriodStart(), req.Msg.GetPeriodEnd())
	if err != nil {
		return nil, err
	}

	resp := &adminv1.ListUsageSnapshotsResponse{}
	txErr := s.withWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		countParams := db.AdminCountUsageSnapshotsParams{
			WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
		}
		total, err := q.AdminCountUsageSnapshots(ctx, countParams)
		if err != nil {
			return fmt.Errorf("count usage snapshots: %w", err)
		}
		rows, err := q.AdminListUsageSnapshots(ctx, db.AdminListUsageSnapshotsParams{
			WorkspaceID: pgUUID(wsID), FromTs: timePtrToPG(fromTS), ToTs: timePtrToPG(toTS),
			PageLimit: limit, PageOffset: offset,
		})
		if err != nil {
			return fmt.Errorf("list usage snapshots: %w", err)
		}
		for _, row := range rows {
			snapshot, err := usageSnapshotFromRow(row)
			if err != nil {
				return err
			}
			resp.Snapshots = append(resp.Snapshots, snapshot)
		}
		resp.TotalCount = total
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "list usage snapshots failed")
	}
	return connect.NewResponse(resp), nil
}

// closedUsageSnapshot returns the immutable snapshot for an exactly matching
// closed period, unless the requested window is the workspace's current live
// budget period. History is only served from a snapshot; an arbitrary older
// window still falls back to live aggregation.
func closedUsageSnapshot(
	ctx context.Context,
	q *db.Queries,
	wsID uuid.UUID,
	periodStart, periodEnd time.Time,
	budget db.AdminUsageWorkspaceBudgetRow,
) (db.UsagePeriodSnapshot, bool, error) {
	if !periodEnd.After(time.Now()) && !isCurrentUsagePeriod(periodStart, periodEnd, budget) {
		snap, err := q.AdminGetUsageSnapshot(ctx, db.AdminGetUsageSnapshotParams{
			WorkspaceID: pgUUID(wsID),
			PeriodKind:  usagePeriodKindBudgetPeriod,
			PeriodStart: pgtype.Timestamptz{Time: periodStart, Valid: true},
			PeriodEnd:   pgtype.Timestamptz{Time: periodEnd, Valid: true},
		})
		if err == nil {
			return snap, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return db.UsagePeriodSnapshot{}, false, fmt.Errorf("read usage snapshot: %w", err)
		}
	}
	return db.UsagePeriodSnapshot{}, false, nil
}

func isCurrentUsagePeriod(periodStart, periodEnd time.Time, budget db.AdminUsageWorkspaceBudgetRow) bool {
	if !budget.BudgetPeriodStart.Valid {
		return false
	}
	start := budget.BudgetPeriodStart.Time.UTC()
	return periodStart.UTC().Equal(start) && periodEnd.UTC().Equal(start.AddDate(0, 1, 0))
}

func applyUsageSnapshot(
	resp *adminv1.GetUsageSummaryResponse,
	snap db.UsagePeriodSnapshot,
	budget db.AdminUsageWorkspaceBudgetRow,
	periodStart, periodEnd time.Time,
) error {
	// The snapshot values are authoritative for totals/counts. Any requested
	// series is still computed from live settled-message rows by the caller.
	var err error
	if resp.TotalSpentUsd, err = formatUSD(snap.TotalSpentUsd); err != nil {
		return fmt.Errorf("format snapshot total: %w", err)
	}
	if resp.ReservedUsd, err = formatUSD(snap.ReservedUsd); err != nil {
		return fmt.Errorf("format snapshot reserved: %w", err)
	}
	if resp.DelegationSpentUsd, err = formatUSD(snap.DelegationSpentUsd); err != nil {
		return fmt.Errorf("format snapshot delegation spent: %w", err)
	}
	if resp.DelegationReservedUsd, err = formatUSD(snap.DelegationReservedUsd); err != nil {
		return fmt.Errorf("format snapshot delegation reserved: %w", err)
	}
	if resp.BudgetUsd, err = formatUSD(budget.MonthlyBudgetUsd); err != nil {
		return fmt.Errorf("format workspace budget: %w", err)
	}
	resp.SessionCount = snap.SessionCount
	resp.MessageCount = snap.MessageCount
	resp.Utilization = utilization(snap.TotalSpentUsd, budget.MonthlyBudgetUsd)
	resp.PeriodStart = timestamppb.New(periodStart)
	resp.PeriodEnd = timestamppb.New(periodEnd)
	resp.BudgetPeriodStart = timestamppb.New(budget.BudgetPeriodStart.Time)
	resp.GeneratedAt = timestampOrNilOrNow(snap.GeneratedAt)
	resp.Source = usageSourceSnapshot
	return nil
}

func timestampOrNilOrNow(ts pgtype.Timestamptz) *timestamppb.Timestamp {
	if !ts.Valid {
		return timestamppb.Now()
	}
	return timestamppb.New(ts.Time)
}

func usageSnapshotFromRow(row db.UsagePeriodSnapshot) (*adminv1.UsageSnapshot, error) {
	total, err := formatUSD(row.TotalSpentUsd)
	if err != nil {
		return nil, fmt.Errorf("format snapshot total: %w", err)
	}
	reserved, err := formatUSD(row.ReservedUsd)
	if err != nil {
		return nil, fmt.Errorf("format snapshot reserved: %w", err)
	}
	settled, err := formatUSD(row.SettledMessageCostUsd)
	if err != nil {
		return nil, fmt.Errorf("format snapshot settled cost: %w", err)
	}
	delegationSpent, err := formatUSD(row.DelegationSpentUsd)
	if err != nil {
		return nil, fmt.Errorf("format snapshot delegation spent: %w", err)
	}
	delegationReserved, err := formatUSD(row.DelegationReservedUsd)
	if err != nil {
		return nil, fmt.Errorf("format snapshot delegation reserved: %w", err)
	}
	dimensions := ""
	if len(row.Dimensions) > 0 {
		dimensions = string(row.Dimensions)
	}
	return &adminv1.UsageSnapshot{
		Id:                    pgUUIDString(row.ID),
		WorkspaceId:           pgUUIDString(row.WorkspaceID),
		PeriodKind:            usagePeriodKindFromDB(row.PeriodKind),
		PeriodStart:           timestampOrNil(row.PeriodStart),
		PeriodEnd:             timestampOrNil(row.PeriodEnd),
		TotalSpentUsd:         total,
		ReservedUsd:           reserved,
		SettledMessageCostUsd: settled,
		DelegationSpentUsd:    delegationSpent,
		DelegationReservedUsd: delegationReserved,
		SessionCount:          row.SessionCount,
		MessageCount:          row.MessageCount,
		DimensionsJson:        dimensions,
		GeneratedAt:           timestampOrNil(row.GeneratedAt),
		CreatedAt:             timestampOrNil(row.CreatedAt),
	}, nil
}

func usagePeriodKindFromDB(kind string) adminv1.UsagePeriodKind {
	switch kind {
	case "calendar_month":
		return adminv1.UsagePeriodKind_USAGE_PERIOD_KIND_CALENDAR_MONTH
	case usagePeriodKindBudgetPeriod:
		return adminv1.UsagePeriodKind_USAGE_PERIOD_KIND_BUDGET_PERIOD
	default:
		return adminv1.UsagePeriodKind_USAGE_PERIOD_KIND_UNSPECIFIED
	}
}
