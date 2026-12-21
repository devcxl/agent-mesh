// Package idempotency implements the shared hub_idempotency_keys protocol used
// by every mutating Hub RPC that accepts an idempotency_key.
//
// The row is acquired (or replayed) inside the caller's transaction, so a failed
// request never leaves a durable marker and a successful request is visible only
// after commit. Replays return the exact response payload captured before commit
// via Complete, keeping retries byte-for-byte consistent.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// DefaultTTL is how long a completed response may be replayed.
	DefaultTTL = 24 * time.Hour
	// MaxKeyLen bounds client-supplied keys.
	MaxKeyLen = 160
)

// ValidateKey rejects idempotency keys longer than MaxKeyLen.
func ValidateKey(key string) error {
	if len(key) > MaxKeyLen {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", MaxKeyLen))
	}
	return nil
}

var (
	// ErrConflict is returned when a key is reused with a different operation or payload.
	ErrConflict = errors.New("idempotency: key reused with different payload")
	// ErrInProgress is returned when a previous request with the same key is still running.
	ErrInProgress = errors.New("idempotency: idempotent request in progress")
)

// AcquireOptional reserves key in workspace-scoped hub_idempotency_keys when
// workspaceID is non-nil, or in global_idempotency_keys when workspaceID is nil.
func AcquireOptional(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID *uuid.UUID,
	key, operation string,
	reqMsg proto.Message,
	outResp proto.Message,
	now time.Time,
	ttl time.Duration,
) (bool, error) {
	if workspaceID != nil {
		return Acquire(ctx, tx, *workspaceID, key, operation, reqMsg, outResp, now, ttl)
	}
	reqHash, err := HashRequest(operation, reqMsg)
	if err != nil {
		return false, err
	}
	payload, replayed, err := AcquireHashedGlobal(ctx, tx, key, operation, reqHash, now, ttl)
	if err != nil || !replayed {
		return replayed, err
	}
	if len(payload) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, outResp); err != nil {
			return false, fmt.Errorf("unmarshal cached global idempotency payload: %w", err)
		}
	}
	return true, nil
}

// AcquireHashedGlobal reserves key in global_idempotency_keys for system-level
// mutations that do not belong to any workspace.
func AcquireHashedGlobal(
	ctx context.Context,
	tx pgx.Tx,
	key, operation, requestHash string,
	now time.Time,
	ttl time.Duration,
) ([]byte, bool, error) {
	if len(key) > MaxKeyLen {
		return nil, false, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", MaxKeyLen))
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	expiresAt := now.UTC().Add(ttl)

	tag, err := tx.Exec(ctx, `
		INSERT INTO global_idempotency_keys (
			idempotency_key, operation, request_hash, status, expires_at
		) VALUES ($1, $2, $3, 'in_progress', $4)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		key, operation, requestHash, expiresAt,
	)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() > 0 {
		return nil, false, nil
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExp time.Time
	if err := tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM global_idempotency_keys
		WHERE idempotency_key = $1
		FOR UPDATE`,
		key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExp); err != nil {
		return nil, false, err
	}

	if !existingExp.After(now.UTC()) {
		if _, err := tx.Exec(ctx, `
			UPDATE global_idempotency_keys
			SET operation = $2, request_hash = $3, status = 'in_progress', response_payload = NULL, expires_at = $4
			WHERE idempotency_key = $1`,
			key, operation, requestHash, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	if existingOp != operation || existingHash != requestHash {
		return nil, false, connect.NewError(connect.CodeAlreadyExists, ErrConflict)
	}
	switch status {
	case "completed":
		if len(payload) == 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE global_idempotency_keys
				SET status = 'in_progress', response_payload = NULL, expires_at = $2
				WHERE idempotency_key = $1`,
				key, expiresAt,
			); err != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		return payload, true, nil
	case "in_progress":
		return nil, false, connect.NewError(connect.CodeAborted, ErrInProgress)
	default:
		if _, err := tx.Exec(ctx, `
			UPDATE global_idempotency_keys
			SET status = 'in_progress', response_payload = NULL, expires_at = $2
			WHERE idempotency_key = $1`,
			key, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
}

// Acquire reserves key for operation. When replayed is true outResp has been
// populated from the stored completed payload and the caller must return it
// unchanged without re-executing side effects.
//
// operation and the deterministic hash of reqMsg identify the request; reusing
// a key with either changed returns a connect AlreadyExists error. A key whose
// previous attempt expired is reset and reused.
func Acquire(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key, operation string,
	reqMsg proto.Message,
	outResp proto.Message,
	now time.Time,
	ttl time.Duration,
) (bool, error) {
	reqHash, err := HashRequest(operation, reqMsg)
	if err != nil {
		return false, err
	}
	payload, replayed, err := AcquireHashed(ctx, tx, workspaceID, key, operation, reqHash, now, ttl)
	if err != nil || !replayed {
		return replayed, err
	}
	if len(payload) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, outResp); err != nil {
			return false, fmt.Errorf("unmarshal cached idempotency payload: %w", err)
		}
	}
	return true, nil
}

// AcquireHashed is Acquire for callers that derive their own request
// fingerprint (e.g. from redacted domain fields rather than the raw proto).
//
// It returns the cached response payload when replayed is true. A fresh claim
// returns (nil, false, nil) and the caller must execute and then call Complete
// or CompletePayload in the same transaction. The insert is checked before the
// row is re-read, so a first use is never mistaken for an in-progress request:
// only a pre-existing committed claim yields CodeAborted. A key whose previous
// attempt expired is reset and reused; a key reused with a different operation
// or fingerprint yields CodeAlreadyExists.
func AcquireHashed(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	key, operation, requestHash string,
	now time.Time,
	ttl time.Duration,
) ([]byte, bool, error) {
	if len(key) > MaxKeyLen {
		return nil, false, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", MaxKeyLen))
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	expiresAt := now.UTC().Add(ttl)

	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (
			workspace_id, idempotency_key, operation, request_hash, status, expires_at
		) VALUES ($1, $2, $3, $4, 'in_progress', $5)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, key, operation, requestHash, expiresAt,
	)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() > 0 {
		return nil, false, nil
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExp time.Time
	if err := tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND idempotency_key = $2
		FOR UPDATE`,
		workspaceID, key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExp); err != nil {
		return nil, false, err
	}

	if !existingExp.After(now.UTC()) {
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
		return nil, false, connect.NewError(connect.CodeAlreadyExists, ErrConflict)
	}
	switch status {
	case "completed":
		if len(payload) == 0 {
			// A completed row without a recorded payload cannot be replayed
			// (legacy/manually repaired row); reclaim it instead of returning a
			// zero-valued response to the caller.
			if _, err := tx.Exec(ctx, `
				UPDATE hub_idempotency_keys
				SET status = 'in_progress', response_payload = NULL, expires_at = $3
				WHERE workspace_id = $1 AND idempotency_key = $2`,
				workspaceID, key, expiresAt,
			); err != nil {
				return nil, false, err
			}
			return nil, false, nil
		}
		return payload, true, nil
	case "in_progress":
		return nil, false, connect.NewError(connect.CodeAborted, ErrInProgress)
	default:
		// A previously failed attempt is reclaimable with the same request.
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET status = 'in_progress', response_payload = NULL, expires_at = $3
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			workspaceID, key, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
}

// Complete stores the response payload for later replay.
func Complete(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, key string, resp proto.Message) error {
	raw, err := protojson.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal idempotency payload: %w", err)
	}
	return CompletePayload(ctx, tx, workspaceID, key, raw)
}

// CompletePayloadOptional marks an optional-workspace idempotency key completed.
func CompletePayloadOptional(ctx context.Context, tx pgx.Tx, workspaceID *uuid.UUID, key string, payload []byte) error {
	if workspaceID != nil {
		return CompletePayload(ctx, tx, *workspaceID, key, payload)
	}
	_, err := tx.Exec(ctx, `
		UPDATE global_idempotency_keys
		SET status = 'completed', response_payload = $2
		WHERE idempotency_key = $1`,
		key, payload,
	)
	return err
}

// CompletePayload is Complete for callers that already encoded the response.
func CompletePayload(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, key string, payload []byte) error {
	_, err := tx.Exec(ctx, `
		UPDATE hub_idempotency_keys
		SET status = 'completed', response_payload = $3
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		workspaceID, key, payload,
	)
	return err
}

// HashRequest derives the stable request fingerprint stored in request_hash.
func HashRequest(operation string, msg proto.Message) (string, error) {
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("deterministic marshal: %w", err)
	}
	h := sha256.New()
	h.Write([]byte(operation))
	h.Write([]byte{0})
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil)), nil
}
