package admin

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func adminUsageSeries(
	ctx context.Context,
	q *db.Queries,
	wsID uuid.UUID,
	periodStart, periodEnd time.Time,
	groupBy string,
	limit int32,
) ([]*adminv1.UsageSeriesPoint, error) {
	params := func() (pgtype.UUID, pgtype.Timestamptz, pgtype.Timestamptz) {
		return pgUUID(wsID),
			pgtype.Timestamptz{Time: periodStart, Valid: true},
			pgtype.Timestamptz{Time: periodEnd, Valid: true}
	}
	workspaceID, start, end := params()

	switch groupBy {
	case "model":
		rows, err := q.AdminUsageSeriesByModel(ctx, db.AdminUsageSeriesByModelParams{
			WorkspaceID: workspaceID, PeriodStart: start, PeriodEnd: end, LimitCount: limit,
		})
		if err != nil {
			return nil, fmt.Errorf("model usage series: %w", err)
		}
		out := make([]*adminv1.UsageSeriesPoint, 0, len(rows))
		for _, row := range rows {
			spent, err := formatUSD(row.SpentUsd)
			if err != nil {
				return nil, fmt.Errorf("format model series: %w", err)
			}
			out = append(out, &adminv1.UsageSeriesPoint{
				Key: pgUUIDString(row.KeyID), SpentUsd: spent,
				InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, SessionCount: row.SessionCount,
			})
		}
		return out, nil
	case "device":
		rows, err := q.AdminUsageSeriesByDevice(ctx, db.AdminUsageSeriesByDeviceParams{
			WorkspaceID: workspaceID, PeriodStart: start, PeriodEnd: end, LimitCount: limit,
		})
		if err != nil {
			return nil, fmt.Errorf("device usage series: %w", err)
		}
		out := make([]*adminv1.UsageSeriesPoint, 0, len(rows))
		for _, row := range rows {
			spent, err := formatUSD(row.SpentUsd)
			if err != nil {
				return nil, fmt.Errorf("format device series: %w", err)
			}
			out = append(out, &adminv1.UsageSeriesPoint{
				Key: pgUUIDString(row.KeyID), SpentUsd: spent,
				InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, SessionCount: row.SessionCount,
			})
		}
		return out, nil
	case "agent":
		rows, err := q.AdminUsageSeriesByAgent(ctx, db.AdminUsageSeriesByAgentParams{
			WorkspaceID: workspaceID, PeriodStart: start, PeriodEnd: end, LimitCount: limit,
		})
		if err != nil {
			return nil, fmt.Errorf("agent usage series: %w", err)
		}
		out := make([]*adminv1.UsageSeriesPoint, 0, len(rows))
		for _, row := range rows {
			spent, err := formatUSD(row.SpentUsd)
			if err != nil {
				return nil, fmt.Errorf("format agent series: %w", err)
			}
			out = append(out, &adminv1.UsageSeriesPoint{
				Key: pgUUIDString(row.KeyID), SpentUsd: spent,
				InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, SessionCount: row.SessionCount,
			})
		}
		return out, nil
	case "day":
		rows, err := q.AdminUsageSeriesByDay(ctx, db.AdminUsageSeriesByDayParams{
			WorkspaceID: workspaceID, PeriodStart: start, PeriodEnd: end, LimitCount: limit,
		})
		if err != nil {
			return nil, fmt.Errorf("day usage series: %w", err)
		}
		out := make([]*adminv1.UsageSeriesPoint, 0, len(rows))
		for _, row := range rows {
			spent, err := formatUSD(row.SpentUsd)
			if err != nil {
				return nil, fmt.Errorf("format day series: %w", err)
			}
			out = append(out, &adminv1.UsageSeriesPoint{
				Key: row.KeyText, SpentUsd: spent,
				InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, SessionCount: row.SessionCount,
			})
		}
		return out, nil
	default:
		return nil, nil
	}
}
