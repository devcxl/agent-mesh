package tagging

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/devcxl/agent-mesh/internal/db"
)

// --- conversion helpers ------------------------------------------------------

func runViewFromRow(row db.TagClassificationRun) RunView {
	view := RunView{
		ID:            pgToUUID(row.ID),
		PolicyID:      pgToUUID(row.PolicyID),
		TaskID:        pgToUUID(row.TaskID),
		WorkspaceID:   pgToUUID(row.WorkspaceID),
		ClaimToken:    pgToUUID(row.ClaimToken),
		AttemptCount:  row.AttemptCount,
		MaxAttempts:   row.MaxAttempts,
		CreatedAt:     row.CreatedAt.Time,
		InputSnapshot: row.InputSnapshot,
	}
	return view
}

func uuidToPG(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: id != uuid.Nil}
}

func uuidPtrToPG(id *uuid.UUID) pgtype.UUID {
	if id == nil || *id == uuid.Nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

func uuidsToPG(ids []uuid.UUID) []pgtype.UUID {
	out := make([]pgtype.UUID, 0, len(ids))
	for _, id := range ids {
		if id == uuid.Nil {
			continue
		}
		out = append(out, uuidToPG(id))
	}
	return out
}

func pgToUUID(value pgtype.UUID) uuid.UUID {
	if !value.Valid {
		return uuid.Nil
	}
	return uuid.UUID(value.Bytes)
}

func pgToUUIDPtr(value pgtype.UUID) *uuid.UUID {
	if !value.Valid {
		return nil
	}
	id := uuid.UUID(value.Bytes)
	return &id
}

func pgToTimePtr(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	t := value.Time
	return &t
}

func pgToTime(value pgtype.Timestamptz) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return value.Time
}

func numericFloat(value pgtype.Numeric) (float64, error) {
	if !value.Valid {
		return 0, nil
	}
	f, err := value.Float64Value()
	if err != nil {
		return 0, fmt.Errorf("tagging: decode numeric: %w", err)
	}
	return f.Float64, nil
}

func ensureJSONArray(raw []byte) []byte {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return []byte("[]")
	}
	return raw
}

func ensureJSONObject(raw []byte) []byte {
	if len(strings.TrimSpace(string(raw))) == 0 || !json.Valid(raw) {
		return []byte("{}")
	}
	return raw
}
