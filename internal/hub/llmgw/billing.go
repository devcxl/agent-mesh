package llmgw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var (
	ErrMessageNotFound   = errors.New("llmgw: message not found")
	ErrSettlementFailed  = errors.New("llmgw: message settlement rejected")
	ErrInvalidCostAmount = errors.New("llmgw: invalid cost amount")
)

// UsageRecord is the canonical JSONB payload persisted in messages.token_usage.
type UsageRecord struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	Estimated        bool  `json:"estimated,omitempty"`
}

// SettlementResult captures the outcome of idempotent message_cost_settle + workspace billing.
type SettlementResult struct {
	MessageID              uuid.UUID
	SessionID              uuid.UUID
	WorkspaceID            uuid.UUID
	Settled                bool
	Applied                bool
	CostUSD                protocol.USDAmount
	SessionSpentUSD        protocol.USDAmount
	WorkspacePeriodSpent   protocol.USDAmount
	WorkspacePeriodStart   time.Time
	WorkspaceMonthlyBudget *protocol.USDAmount
	Reason                 string
	Usage                  UsageRecord
}

// ComputeMessageCost computes exact 6-decimal fixed-point USD cost from integer token counts
// and ModelPricingMicros without ever touching float64.
func ComputeMessageCost(pricing modelcatalog.ModelPricingMicros, usage chat.TokenUsage) (protocol.USDAmount, error) {
	if usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.CacheReadTokens < 0 || usage.CacheWriteTokens < 0 {
		return 0, fmt.Errorf("%w: token counts must be non-negative", ErrInvalidCostAmount)
	}

	inCost, err := protocol.MulTokens(usage.InputTokens, pricing.InputUSD)
	if err != nil {
		return 0, err
	}
	outCost, err := protocol.MulTokens(usage.OutputTokens, pricing.OutputUSD)
	if err != nil {
		return 0, err
	}
	crCost, err := protocol.MulTokens(usage.CacheReadTokens, pricing.CacheReadUSD)
	if err != nil {
		return 0, err
	}
	cwCost, err := protocol.MulTokens(usage.CacheWriteTokens, pricing.CacheWriteUSD)
	if err != nil {
		return 0, err
	}

	total, err := protocol.CheckedAdd(inCost, outCost)
	if err != nil {
		return 0, err
	}
	total, err = protocol.CheckedAdd(total, crCost)
	if err != nil {
		return 0, err
	}
	total, err = protocol.CheckedAdd(total, cwCost)
	if err != nil {
		return 0, err
	}
	return total, nil
}

// EstimateAbortedUsage fills in missing token counts for aborted/cancelled streams that ended
// before the upstream provider delivered a final usage frame (~4 chars/token ceiling).
func EstimateAbortedUsage(
	req chat.ChatRequest,
	emittedText string,
	emittedThinking string,
	emittedToolArgs string,
	partial *chat.TokenUsage,
) UsageRecord {
	var rec UsageRecord
	if partial != nil {
		rec.InputTokens = max(partial.InputTokens, 0)
		rec.OutputTokens = max(partial.OutputTokens, 0)
		rec.CacheReadTokens = max(partial.CacheReadTokens, 0)
		rec.CacheWriteTokens = max(partial.CacheWriteTokens, 0)
	}

	if rec.InputTokens == 0 {
		inChars := utf8.RuneCountInString(req.SystemPrompt)
		for _, m := range req.Messages {
			for _, b := range m.Blocks {
				inChars += utf8.RuneCountInString(b.Text)
				inChars += utf8.RuneCountInString(b.Thinking)
				inChars += utf8.RuneCountInString(b.ArgumentsJSON)
				inChars += utf8.RuneCountInString(b.ResultJSON)
			}
		}
		if inChars > 0 {
			rec.InputTokens = int64((inChars + 3) / 4)
			rec.Estimated = true
		}
	}

	if rec.OutputTokens == 0 {
		outChars := utf8.RuneCountInString(emittedText) +
			utf8.RuneCountInString(emittedThinking) +
			utf8.RuneCountInString(emittedToolArgs)
		if outChars > 0 {
			rec.OutputTokens = int64((outChars + 3) / 4)
			rec.Estimated = true
		}
	}

	return rec
}

// SettleMessageInput specifies the final state of a streamed assistant message to settle.
type SettleMessageInput struct {
	MessageID uuid.UUID
	ModelID   *uuid.UUID
	Status    string // "completed", "failed", "aborted"
	Usage     UsageRecord
	CostUSD   protocol.USDAmount
}

// SettleMessage persists token_usage + 6-dp cost_usd for an unsettled message, invokes
// PostgreSQL message_cost_settle(p_message_id, p_expected_cost_usd) idempotently, and
// atomically updates workspaces.budget_period_spent_usd ONLY when applied == true
// (rolling over budget_period_start on month boundaries).
func SettleMessage(
	ctx context.Context,
	pool *pgxpool.Pool,
	scope *db.Scope,
	input SettleMessageInput,
) (*SettlementResult, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	if input.MessageID == uuid.Nil {
		return nil, fmt.Errorf("%w: message_id must not be nil", ErrSettlementFailed)
	}
	if input.CostUSD < 0 {
		return nil, fmt.Errorf("%w: negative cost %s", ErrInvalidCostAmount, input.CostUSD.String())
	}
	status := strings.TrimSpace(input.Status)
	if status != "completed" && status != "failed" && status != "aborted" {
		return nil, fmt.Errorf("%w: invalid terminal message status %q", ErrSettlementFailed, input.Status)
	}

	usageBytes, err := json.Marshal(input.Usage)
	if err != nil {
		return nil, fmt.Errorf("llmgw: marshal token_usage: %w", err)
	}

	var res *SettlementResult
	runTx := func(txFn func(context.Context, pgx.Tx) error) error {
		if scope != nil {
			return db.WithScopeTx(ctx, pool, *scope, txFn)
		}
		return db.WithSystemTx(ctx, pool, txFn)
	}

	err = runTx(func(ctx context.Context, tx pgx.Tx) error {
		var (
			msgSessionID uuid.UUID
			msgWSID      uuid.UUID
			msgStatus    string
			settledAt    *time.Time
			currentCost  pgtype.Numeric
		)
		err := tx.QueryRow(ctx, `
			SELECT session_id, workspace_id, status, cost_usd, settled_at
			FROM messages
			WHERE id = $1`, input.MessageID,
		).Scan(&msgSessionID, &msgWSID, &msgStatus, &currentCost, &settledAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrMessageNotFound
			}
			return err
		}

		// Lock the parent session before the message. Streaming preflight holds
		// the session lock (`FOR UPDATE OF s`) and then inserts/upserts the
		// message row; taking the message lock first here inverts that order and
		// deadlocks when the final block and settlement overlap. The SQL
		// function below re-locks both, which is a no-op inside this tx.
		var lockedSession uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT id FROM sessions WHERE id = $1 FOR UPDATE`, msgSessionID,
		).Scan(&lockedSession); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSettlementFailed
			}
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT 1 FROM messages WHERE id = $1 FOR UPDATE`, input.MessageID,
		).Scan(new(int)); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrMessageNotFound
			}
			return err
		}

		expectedCost := input.CostUSD
		if settledAt == nil {
			if _, err := tx.Exec(ctx, `
				UPDATE messages
				SET status      = $2,
				    model_id    = COALESCE($3, model_id),
				    token_usage = $4,
				    cost_usd    = $5
				WHERE id = $1
				  AND settled_at IS NULL`,
				input.MessageID,
				status,
				input.ModelID,
				usageBytes,
				expectedCost.ToPGNumeric(),
			); err != nil {
				return fmt.Errorf("llmgw: update message cost: %w", err)
			}
		} else {
			// On idempotent replay of an already settled message, verify against the stored cost
			// if caller passed expectedCost; message_cost_settle will still return cost_mismatch if different.
			_ = msgStatus
		}

		var (
			settled         bool
			applied         bool
			settledCostNum  pgtype.Numeric
			settledSessID   *uuid.UUID
			sessionSpentNum pgtype.Numeric
			reason          string
		)
		err = tx.QueryRow(ctx, `
			SELECT settled, applied, cost_usd, session_id, session_spent_usd, reason
			FROM message_cost_settle($1, $2)`,
			input.MessageID, expectedCost.ToPGNumeric(),
		).Scan(&settled, &applied, &settledCostNum, &settledSessID, &sessionSpentNum, &reason)
		if err != nil {
			return fmt.Errorf("llmgw: message_cost_settle: %w", err)
		}

		settledCost := expectedCost
		if settledCostNum.Valid {
			if parsed, convErr := protocol.FromPGNumeric(settledCostNum); convErr == nil {
				settledCost = parsed
			}
		}
		var sessionSpent protocol.USDAmount
		if sessionSpentNum.Valid {
			sessionSpent, err = protocol.FromPGNumeric(sessionSpentNum)
			if err != nil {
				return fmt.Errorf("llmgw: decode session_spent_usd: %w", err)
			}
		}

		if !settled {
			return fmt.Errorf("%w: %s", ErrSettlementFailed, reason)
		}

		var (
			wsMonthlyBudgetNum pgtype.Numeric
			wsPeriodStart      time.Time
			wsPeriodSpentNum   pgtype.Numeric
		)

		// ONLY when message_cost_settle returns applied == true do we increment workspaces.budget_period_spent_usd.
		if applied {
			// Lock the workspace row so the old accumulator is captured before it
			// is overwritten, and so concurrent settlements serialize the reset.
			var currentStart, oldStart time.Time
			var oldSpent pgtype.Numeric
			err = tx.QueryRow(ctx, `
				SELECT date_trunc('month', now()), budget_period_start, budget_period_spent_usd
				FROM workspaces
				WHERE id = $1
				FOR UPDATE`,
				msgWSID,
			).Scan(&currentStart, &oldStart, &oldSpent)
			if err != nil {
				return fmt.Errorf("llmgw: lock workspace budget period: %w", err)
			}

			if currentStart.After(oldStart) {
				// The closed period is append-only history from here on.
				if err := captureClosedBudgetPeriod(ctx, tx, msgWSID, oldStart, currentStart, oldSpent); err != nil {
					return err
				}
				err = tx.QueryRow(ctx, `
					UPDATE workspaces
					SET budget_period_spent_usd = $2::numeric(18,6),
					    budget_period_start     = $3
					WHERE id = $1
					RETURNING monthly_budget_usd, budget_period_start, budget_period_spent_usd`,
					msgWSID, settledCost.ToPGNumeric(), currentStart,
				).Scan(&wsMonthlyBudgetNum, &wsPeriodStart, &wsPeriodSpentNum)
			} else {
				err = tx.QueryRow(ctx, `
					UPDATE workspaces
					SET budget_period_spent_usd = budget_period_spent_usd + $2::numeric(18,6)
					WHERE id = $1
					RETURNING monthly_budget_usd, budget_period_start, budget_period_spent_usd`,
					msgWSID, settledCost.ToPGNumeric(),
				).Scan(&wsMonthlyBudgetNum, &wsPeriodStart, &wsPeriodSpentNum)
			}
			if err != nil {
				return fmt.Errorf("llmgw: update workspace period spend: %w", err)
			}
		} else {
			err = tx.QueryRow(ctx, `
				SELECT monthly_budget_usd, budget_period_start, budget_period_spent_usd
				FROM workspaces
				WHERE id = $1`,
				msgWSID,
			).Scan(&wsMonthlyBudgetNum, &wsPeriodStart, &wsPeriodSpentNum)
			if err != nil {
				return fmt.Errorf("llmgw: read workspace period spend: %w", err)
			}
		}

		wsPeriodSpent, err := protocol.FromPGNumeric(wsPeriodSpentNum)
		if err != nil {
			return fmt.Errorf("llmgw: decode workspace budget_period_spent_usd: %w", err)
		}
		var wsMonthlyPtr *protocol.USDAmount
		if wsMonthlyBudgetNum.Valid {
			mb, err := protocol.FromPGNumeric(wsMonthlyBudgetNum)
			if err != nil {
				return fmt.Errorf("llmgw: decode workspace monthly_budget_usd: %w", err)
			}
			wsMonthlyPtr = &mb
		}

		sessID := msgSessionID
		if settledSessID != nil {
			sessID = *settledSessID
		}

		res = &SettlementResult{
			MessageID:              input.MessageID,
			SessionID:              sessID,
			WorkspaceID:            msgWSID,
			Settled:                settled,
			Applied:                applied,
			CostUSD:                settledCost,
			SessionSpentUSD:        sessionSpent,
			WorkspacePeriodSpent:   wsPeriodSpent,
			WorkspacePeriodStart:   wsPeriodStart,
			WorkspaceMonthlyBudget: wsMonthlyPtr,
			Reason:                 reason,
			Usage:                  input.Usage,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
