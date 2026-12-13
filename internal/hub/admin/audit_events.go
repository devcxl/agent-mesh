package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// maxAuditPayloadBytes bounds the task-event payload returned by the feed.
	// Approval rows never carry a payload.
	maxAuditPayloadBytes = 4096
	maxAuditEventTypes   = 50
	maxAuditEventTypeLen = 64
	maxAuditSummaryRunes = 256
)

// ListAuditEvents returns a read-only, workspace-scoped audit feed. Durable
// audit_events rows (administrative mutations) are the primary source; task
// events and tool approvals keep being projected from their source tables so
// live lifecycle events appear without a second write path. Backfilled
// task/approval audit rows are intentionally not projected twice.
//
// Authorization intentionally prefers workspace membership for every caller,
// including system owner/admins: unlike usage reporting there is no
// cross-workspace admin read in Phase B3. The scoped transaction still applies
// RLS, so a foreign row can never appear even if the explicit check regressed.
func (s *Service) ListAuditEvents(
	ctx context.Context,
	req *connect.Request[adminv1.ListAuditEventsRequest],
) (*connect.Response[adminv1.ListAuditEventsResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	sources, includeTask, includeApproval, err := auditSourceFilter(req.Msg.GetSource())
	if err != nil {
		return nil, err
	}
	eventTypes, err := normalizeAuditEventTypes(req.Msg.GetEventType())
	if err != nil {
		return nil, err
	}
	actorUserID, err := parseOptionalUUID(req.Msg.GetActorUserId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid actor_user_id"))
	}
	actorDeviceID, err := parseOptionalUUID(req.Msg.GetActorDeviceId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid actor_device_id"))
	}
	fromTime, toTime, err := parseAuditWindow(req.Msg.GetFrom(), req.Msg.GetTo())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}

	params := db.AdminListAuditEventsParams{
		WorkspaceID:     pgUUID(wsID),
		IncludeTask:     includeTask,
		IncludeApproval: includeApproval,
		Sources:         sources,
		EventTypes:      eventTypes,
		ActorUserID:     actorUserID,
		ActorDeviceID:   actorDeviceID,
		FromTs:          timePtrToPG(fromTime),
		ToTs:            timePtrToPG(toTime),
		PageLimit:       limit,
		PageOffset:      offset,
	}

	resp := &adminv1.ListAuditEventsResponse{}
	txErr := s.withAuditWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		total, err := q.AdminCountAuditEvents(ctx, db.AdminCountAuditEventsParams{
			WorkspaceID:     params.WorkspaceID,
			IncludeTask:     params.IncludeTask,
			IncludeApproval: params.IncludeApproval,
			Sources:         params.Sources,
			EventTypes:      params.EventTypes,
			ActorUserID:     params.ActorUserID,
			ActorDeviceID:   params.ActorDeviceID,
			FromTs:          params.FromTs,
			ToTs:            params.ToTs,
		})
		if err != nil {
			return fmt.Errorf("count audit events: %w", err)
		}
		rows, err := q.AdminListAuditEvents(ctx, params)
		if err != nil {
			return fmt.Errorf("list audit events: %w", err)
		}
		events := make([]*adminv1.AuditEvent, 0, len(rows))
		for _, row := range rows {
			event, err := auditEventFromRow(row)
			if err != nil {
				return err
			}
			events = append(events, event)
		}
		resp.Events = events
		resp.TotalCount = total
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "list audit events failed")
	}
	return connect.NewResponse(resp), nil
}

// withAuditWorkspaceRead runs fn in a scoped read-only transaction and always
// requires an explicit workspace membership row, even for system owner/admins.
// Global/system reads are not part of the audit feed.
func (s *Service) withAuditWorkspaceRead(
	ctx context.Context,
	userID, wsID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx) error,
) error {
	scope := db.Scope{UserID: &userID, WorkspaceID: &wsID}
	return db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireActiveUserTx(ctx, tx, userID); err != nil {
			return err
		}
		if _, err := requireWorkspaceRoleTx(ctx, tx, wsID, userID, "owner", "admin", "member", "viewer"); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

func auditSourceFilter(sources []adminv1.AuditEventSource) (selected []string, includeTask, includeApproval bool, err error) {
	if len(sources) == 0 {
		return nil, true, true, nil
	}
	seen := make(map[string]struct{}, len(sources))
	includeTask, includeApproval = false, false
	for _, source := range sources {
		switch source {
		case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_UNSPECIFIED:
			// Treat as "no constraint for this entry"; the defaults below still
			// apply when the request contains only the zero value.
		case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK:
			includeTask = true
		case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL:
			includeApproval = true
		case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET,
			adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY:
			name, mapErr := auditSourceFromProto(source)
			if mapErr != nil {
				return nil, false, false, mapErr
			}
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				selected = append(selected, name)
			}
		default:
			return nil, false, false, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported audit source %s", source))
		}
	}
	if !includeTask && !includeApproval && len(selected) == 0 {
		return nil, true, true, nil
	}
	if selected == nil {
		// A legacy-only filter must still suppress durable sources; a nil slice
		// would be interpreted by SQL as "no durable filter".
		selected = []string{}
	}
	return selected, includeTask, includeApproval, nil
}

// auditSourceFromProto maps a durable-only source enum to its audit_events value.
func auditSourceFromProto(source adminv1.AuditEventSource) (string, error) {
	switch source {
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION:
		return "notification", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE:
		return "workspace", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER:
		return "member", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE:
		return "device", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG:
		return "catalog", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET:
		return "secret", nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY:
		return "memory", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("source %s is not a durable audit source", source))
	}
}

func normalizeAuditEventTypes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxAuditEventTypes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at most %d event_type filters are allowed", maxAuditEventTypes))
	}
	normalized := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if len(value) > maxAuditEventTypeLen {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("event_type filter is too long"))
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

func parseAuditWindow(
	startTS, endTS *timestamppb.Timestamp,
) (from, to *time.Time, err error) {
	if startTS != nil {
		if err := startTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid from: %w", err))
		}
		t := startTS.AsTime()
		from = &t
	}
	if endTS != nil {
		if err := endTS.CheckValid(); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid to: %w", err))
		}
		t := endTS.AsTime()
		to = &t
	}
	if from != nil && to != nil && !to.After(*from) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("to must be after from"))
	}
	return from, to, nil
}

func auditEventFromRow(row db.AdminListAuditEventsRow) (*adminv1.AuditEvent, error) {
	source, err := auditSourceFromDB(row.Source)
	if err != nil {
		return nil, err
	}
	event := &adminv1.AuditEvent{
		Id:            pgUUIDString(row.ID),
		Source:        source,
		EventType:     row.EventType,
		ActorType:     row.ActorType,
		ActorUserId:   pgUUIDString(row.ActorUserID),
		ActorDeviceId: pgUUIDString(row.ActorDeviceID),
		ActorAgentId:  pgUUIDString(row.ActorAgentID),
		TaskId:        pgUUIDString(row.TaskID),
		SessionId:     pgUUIDString(row.SessionID),
		ApprovalId:    pgUUIDString(row.ApprovalID),
		ResourceType:  stringOrEmpty(row.ResourceType),
		ResourceId:    pgUUIDString(row.ResourceID),
		CreatedAt:     timestampOrNil(row.CreatedAt),
	}
	switch source {
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL:
		// Approval rows never expose arguments, modified arguments, or decision
		// notes. The summary is tool name + risk only.
		event.Summary = approvalAuditSummary(row)
		return event, nil
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK:
		event.Summary = taskAuditSummary(row)
		payload, err := boundedRedactedPayload(row.Payload)
		if err != nil {
			return nil, err
		}
		event.PayloadJson = payload
		return event, nil
	default:
		// Durable audit_events rows already carry a redacted, bounded summary
		// and payload written by internal/hub/audit. Re-bound defensively.
		summary := strings.TrimSpace(row.StoredSummary)
		if summary == "" {
			summary = row.EventType
		}
		event.Summary = truncateRunes(summary, maxAuditSummaryRunes)
		payload, err := boundedRedactedPayload(row.Payload)
		if err != nil {
			return nil, err
		}
		event.PayloadJson = payload
		return event, nil
	}
}

func auditSourceFromDB(source string) (adminv1.AuditEventSource, error) {
	switch source {
	case "task":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK, nil
	case "approval":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL, nil
	case "notification":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION, nil
	case "workspace":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE, nil
	case "member":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER, nil
	case "device":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE, nil
	case "catalog":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG, nil
	case "secret":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET, nil
	case "memory":
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY, nil
	default:
		return adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_UNSPECIFIED, fmt.Errorf("unknown audit source %q", source)
	}
}

func taskAuditSummary(row db.AdminListAuditEventsRow) string {
	from := stringOrEmpty(row.FromColumnName)
	to := stringOrEmpty(row.ToColumnName)
	switch row.EventType {
	case "created":
		if to != "" {
			return fmt.Sprintf("created in %q", to)
		}
		return "created"
	case "updated":
		return "updated"
	case "moved":
		switch {
		case from != "" && to != "":
			return fmt.Sprintf("moved from %q to %q", from, to)
		case to != "":
			return fmt.Sprintf("moved to %q", to)
		default:
			return "moved"
		}
	case "assigned":
		return "assignee changed"
	case "session_started":
		return "session started"
	case "session_waiting_approval":
		return "session waiting for approval"
	case "session_completed":
		return "session completed"
	case "session_failed":
		return "session failed"
	case "session_aborted":
		return "session aborted"
	case "session_cancelled":
		return "session cancelled"
	case "session_reaped":
		return "session reaped"
	case "wip_override":
		return "WIP limit overridden"
	case "review_rejected":
		return "review rejected"
	case "archived":
		return "archived"
	case "unarchived":
		return "unarchived"
	case "tag_added":
		return "tag added"
	case "tag_removed":
		return "tag removed"
	case "tag_dismissed":
		return "tag suggestion dismissed"
	case "classification_applied":
		return "classification tags applied"
	case "classification_failed":
		return "classification failed"
	default:
		return row.EventType
	}
}

func approvalAuditSummary(row db.AdminListAuditEventsRow) string {
	tool := strings.TrimSpace(stringOrEmpty(row.ToolName))
	if tool == "" {
		tool = "tool approval"
	}
	risk := sanitizeSummary(stringOrEmpty(row.RiskReason))
	summary := tool
	if risk != "" {
		summary = tool + ": " + risk
	}
	// Risk text is authored upstream; redact defensively before bounding so a
	// leaked credential in either field cannot reach the console.
	redacted, _ := protocol.DefaultRedactor.RedactText(summary)
	return truncateRunes(redacted, maxAuditSummaryRunes)
}

// boundedRedactedPayload redacts the task-event payload and bounds its size.
// An oversized payload is replaced by a small valid JSON marker instead of being
// cut mid-UTF-8 or mid-token, so callers always receive parseable JSON.
func boundedRedactedPayload(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON(raw)
	if !json.Valid(redacted) {
		redacted = []byte("{}")
	}
	if len(redacted) > maxAuditPayloadBytes {
		return `{"truncated":true}`, nil
	}
	return string(redacted), nil
}

func sanitizeSummary(value string) string {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
