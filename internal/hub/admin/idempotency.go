package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	maxIdempotencyKeyLen = 160
	adminIdempotencyTTL  = 24 * time.Hour
)

var errAdminIdempotencyConflict = errors.New("admin: idempotency key reused with different request")

// claimAdminIdempotency reserves an idempotency key for a workspace-scoped
// memory mutation. It mirrors the vault/catalog pattern: the first caller wins,
// a completed duplicate returns the cached response payload, and a key reused
// with a different operation or request hash is rejected.
func claimAdminIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key, operation, requestHash string,
) ([]byte, bool, error) {
	expiresAt := time.Now().UTC().Add(adminIdempotencyTTL)
	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (workspace_id, idempotency_key, operation, request_hash, status, expires_at)
		VALUES ($1, $2, $3, $4, 'in_progress', $5)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, key, operation, requestHash, expiresAt,
	)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() == 1 {
		return nil, false, nil
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExpires time.Time
	err = tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND idempotency_key = $2
		FOR UPDATE`,
		workspaceID, key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExpires)
	if err != nil {
		return nil, false, err
	}
	if !existingExpires.After(time.Now().UTC()) || status == "failed" {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET operation = $3, request_hash = $4, status = 'in_progress', response_payload = NULL, expires_at = $5
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			workspaceID, key, operation, requestHash, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	if existingOp != operation || existingHash != requestHash {
		return nil, false, errAdminIdempotencyConflict
	}
	if status == "completed" && len(payload) > 0 {
		return payload, true, nil
	}
	return nil, false, errAdminIdempotencyConflict
}

func completeAdminIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key string,
	payload []byte,
) error {
	_, err := tx.Exec(ctx, `
		UPDATE hub_idempotency_keys
		SET status = 'completed', response_payload = $3
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		workspaceID, key, payload,
	)
	return err
}

func memoryIdempotencyHash(workspaceID, memoryID uuid.UUID, operation, trustLevel string) string {
	raw := fmt.Sprintf("%s|%s|%s|%s", workspaceID.String(), memoryID.String(), operation, trustLevel)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
