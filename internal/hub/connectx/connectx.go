// Package connectx holds small helpers shared by Hub ConnectRPC services:
// request parsing, deterministic hashing, pagination tokens, and error mapping.
package connectx

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ParseOptionalUUID parses a trimmed UUID string, returning nil when raw is empty.
func ParseOptionalUUID(raw, field string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	id, err := uuid.Parse(trimmed)
	if err != nil || id == uuid.Nil {
		return nil, fmt.Errorf("invalid %s", field)
	}
	return &id, nil
}

// ParseNonNilUUID parses a required non-nil UUID string.
func ParseNonNilUUID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("invalid %s", field)
	}
	return id, nil
}

// UUIDPtrString renders a UUID pointer, returning "" for nil.
func UUIDPtrString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// UUIDPtrStringNonNil renders a UUID pointer, returning "" for nil or the nil UUID.
func UUIDPtrStringNonNil(id *uuid.UUID) string {
	if id == nil || *id == uuid.Nil {
		return ""
	}
	return id.String()
}

// NewUUIDv7 returns a UUIDv7, falling back to a random UUID on error.
func NewUUIDv7() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil {
		return id
	}
	return uuid.New()
}

// HashStrings returns the hex SHA-256 of NUL-separated parts.
func HashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// HashPipeStrings returns the hex SHA-256 of "|"-joined parts. It is kept for
// request hashes already persisted by earlier Hub versions.
func HashPipeStrings(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

// DerefString dereferences a string pointer, returning "" for nil.
func DerefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// EncodePageOffset encodes a non-negative integer page offset.
func EncodePageOffset(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

// DecodePageOffset decodes a page offset token; empty means zero.
func DecodePageOffset(token string) (int, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid page_token")
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("invalid page_token")
	}
	return offset, nil
}

// EncodePageCursor encodes a (created_at, id) keyset cursor.
func EncodePageCursor(createdAt time.Time, id uuid.UUID) string {
	raw := createdAt.UTC().Format(time.RFC3339Nano) + "|" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodePageCursor decodes a (created_at, id) keyset cursor.
func DecodePageCursor(token string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token")
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token format")
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token timestamp")
	}
	id, err := uuid.Parse(parts[1])
	if err != nil || id == uuid.Nil {
		return time.Time{}, uuid.Nil, errors.New("invalid page_token id")
	}
	return ts, id, nil
}

// CommonError passes Connect errors through and maps missing
// principal/workspace errors to Unauthenticated.
func CommonError(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr, true
	}
	if errors.Is(err, db.ErrMissingPrincipal) || errors.Is(err, db.ErrMissingWorkspaceID) {
		return connect.NewError(connect.CodeUnauthenticated, err), true
	}
	return nil, false
}

// MapPGError maps common PostgreSQL error codes onto Connect codes. It returns
// (nil, false) when err is not a mapped *pgconn.PgError.
func MapPGError(err error) (error, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil, false
	}
	switch pgErr.Code {
	case "42501":
		return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy")), true
	case "23505":
		return connect.NewError(connect.CodeAlreadyExists, errors.New(pgErr.Message)), true
	case "23503", "23514":
		return connect.NewError(connect.CodeInvalidArgument, errors.New(pgErr.Message)), true
	}
	return nil, false
}

// NormalizeAndRedactJSON validates raw JSON (empty becomes "{}") and redacts
// secret-looking values through protocol.DefaultRedactor.
func NormalizeAndRedactJSON(raw, field string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []byte("{}"), nil
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, fmt.Errorf("%s must be valid JSON", field)
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	if !json.Valid(redacted) {
		return nil, fmt.Errorf("%s failed redaction validation", field)
	}
	return redacted, nil
}
