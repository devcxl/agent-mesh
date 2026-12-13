// Package audit records durable, redacted administrative audit events.
//
// Every write happens inside the caller's transaction so an audit row commits
// only with the mutation it describes. Payloads are optional, redacted with the
// shared protocol redactor, and bounded to maxPayloadBytes; a payload that is
// still too large is replaced by a small truncation marker. Summaries are
// redacted and truncated before insert. Secrets, plaintext credentials, raw
// tool arguments, approval notes, endpoints, and notification bodies must never
// be passed in.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// maxPayloadBytes bounds the stored JSON payload.
	maxPayloadBytes = 4 * 1024
	maxSummaryRunes = 512
	maxSourceIDLen  = 160
	maxRequestIDLen = 160
)

// Sources accepted by audit_events.source.
const (
	SourceTask         = "task"
	SourceApproval     = "approval"
	SourceNotification = "notification"
	SourceWorkspace    = "workspace"
	SourceMember       = "member"
	SourceDevice       = "device"
	SourceCatalog      = "catalog"
	SourceSecret       = "secret"
	SourceMemory       = "memory"
)

// Actor types accepted by audit_events.actor_type.
const (
	ActorUser   = "user"
	ActorAgent  = "agent"
	ActorSystem = "system"
)

// Actor identifies who performed the mutation. A zero Actor is recorded as a
// system actor.
type Actor struct {
	Type     string
	UserID   *uuid.UUID
	DeviceID *uuid.UUID
	AgentID  *uuid.UUID
}

// UserActor returns a user actor for the given human ID.
func UserActor(userID uuid.UUID) Actor {
	id := userID
	return Actor{Type: ActorUser, UserID: &id}
}

// SystemActor returns the anonymous system actor.
func SystemActor() Actor { return Actor{Type: ActorSystem} }

// Event is one audit row. OccurredAt defaults to now.
type Event struct {
	WorkspaceID  *uuid.UUID
	Source       string
	EventType    string
	Actor        Actor
	ResourceType string
	ResourceID   *uuid.UUID
	TaskID       *uuid.UUID
	SessionID    *uuid.UUID
	ApprovalID   *uuid.UUID
	Summary      string
	Payload      any
	OccurredAt   time.Time
	SourceID     string
	RequestID    string
}

type actorContextKey struct{}

// WithActor annotates ctx so library-level recorders can attribute a mutation
// to the RPC caller without changing public signatures.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFromContext returns the actor annotated by WithActor, if any.
func ActorFromContext(ctx context.Context) (Actor, bool) {
	actor, ok := ctx.Value(actorContextKey{}).(Actor)
	return actor, ok
}

// RecordTx inserts one audit event in the caller's transaction. It never
// panics and never writes partial JSON: an unusable payload is replaced by an
// empty object.
func RecordTx(ctx context.Context, tx pgx.Tx, ev Event) error {
	if tx == nil {
		return errors.New("audit: transaction must not be nil")
	}
	return record(ctx, tx, ev)
}

// RecordSystem inserts one audit event in its own system transaction. Use this
// only for background work that has no surrounding mutation transaction.
func RecordSystem(ctx context.Context, pool *pgxpool.Pool, ev Event) error {
	if pool == nil {
		return db.ErrNilPool
	}
	return db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return record(ctx, tx, ev)
	})
}

func record(ctx context.Context, tx pgx.Tx, ev Event) error {
	source := strings.TrimSpace(ev.Source)
	if source == "" {
		return errors.New("audit: source is required")
	}
	eventType := strings.TrimSpace(ev.EventType)
	if eventType == "" {
		return errors.New("audit: event_type is required")
	}
	if len(eventType) > 96 {
		return fmt.Errorf("audit: event_type exceeds 96 characters")
	}

	actor := ev.Actor
	if actor.Type == "" {
		if actorFromCtx, ok := ActorFromContext(ctx); ok {
			actor = actorFromCtx
		}
	}
	if actor.Type == "" {
		actor.Type = ActorSystem
	}
	switch actor.Type {
	case ActorUser, ActorAgent, ActorSystem:
	default:
		return fmt.Errorf("audit: unsupported actor type %q", actor.Type)
	}

	payload, err := redactedPayload(ev.Payload)
	if err != nil {
		return err
	}

	var occurredAt *time.Time
	if !ev.OccurredAt.IsZero() {
		t := ev.OccurredAt.UTC()
		occurredAt = &t
	}

	summary, _ := protocol.DefaultRedactor.RedactText(strings.TrimSpace(ev.Summary))
	summary = truncateRunes(summary, maxSummaryRunes)

	var resourceType *string
	if trimmed := strings.TrimSpace(ev.ResourceType); trimmed != "" {
		if len(trimmed) > 32 {
			return errors.New("audit: resource_type exceeds 32 characters")
		}
		resourceType = &trimmed
	}

	requestID := boundString(ev.RequestID, maxRequestIDLen)
	sourceID := boundString(ev.SourceID, maxSourceIDLen)

	_, err = tx.Exec(ctx, `
		INSERT INTO audit_events (
			workspace_id, source, event_type, actor_type,
			actor_user_id, actor_device_id, actor_agent_id,
			resource_type, resource_id,
			task_id, session_id, approval_id,
			summary, payload, occurred_at, source_id, request_id
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7,
			$8, $9,
			$10, $11, $12,
			$13, $14::jsonb, COALESCE($15, now()), $16, $17
		)
		ON CONFLICT DO NOTHING`,
		ev.WorkspaceID, source, eventType, actor.Type,
		actor.UserID, actor.DeviceID, actor.AgentID,
		resourceType, ev.ResourceID,
		ev.TaskID, ev.SessionID, ev.ApprovalID,
		summary, payload, occurredAt, sourceID, requestID,
	)
	if err != nil {
		return fmt.Errorf("audit: insert %s/%s: %w", source, eventType, err)
	}
	return nil
}

// redactedPayload marshals and redacts an optional payload, bounding it to
// maxPayloadBytes. Oversized payloads are replaced by {"truncated":true} so the
// stored value is always valid JSON.
func redactedPayload(payload any) (*string, error) {
	if payload == nil {
		return nil, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("audit: marshal payload: %w", err)
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON(raw)
	if !json.Valid(redacted) {
		redacted = []byte("{}")
	}
	if len(redacted) > maxPayloadBytes {
		truncated := `{"truncated":true}`
		return &truncated, nil
	}
	value := string(redacted)
	return &value, nil
}

func boundString(value string, max int) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > max {
		trimmed = trimmed[:max]
	}
	return &trimmed
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}
