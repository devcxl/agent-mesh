package hubclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
)

// Audit source values mirror admin.v1.AuditEventSource without leaking
// protobuf enums into the app. AuditSourceAll removes the source filter; the
// remaining values select one durable or projected source.
const (
	AuditSourceAll          = "all"
	AuditSourceTask         = "task"
	AuditSourceApproval     = "approval"
	AuditSourceNotification = "notification"
	AuditSourceWorkspace    = "workspace"
	AuditSourceMember       = "member"
	AuditSourceDevice       = "device"
	AuditSourceCatalog      = "catalog"
	AuditSourceSecret       = "secret"
	AuditSourceMemory       = "memory"
)

// AuditSourceValues is the filter order the desktop renders.
func AuditSourceValues() []string {
	return []string{
		AuditSourceAll,
		AuditSourceTask,
		AuditSourceApproval,
		AuditSourceNotification,
		AuditSourceWorkspace,
		AuditSourceMember,
		AuditSourceDevice,
		AuditSourceCatalog,
		AuditSourceSecret,
		AuditSourceMemory,
	}
}

// AuditTaskEventTypes and AuditApprovalEventTypes are the event types the
// desktop filter offers as known values. Task types are matched verbatim and
// approval types use the dotted audit names the Hub projects.
var (
	AuditTaskEventTypes = []string{
		"created",
		"updated",
		"moved",
		"assigned",
		"session_started",
		"session_waiting_approval",
		"session_completed",
		"session_failed",
		"session_aborted",
		"session_cancelled",
		"session_reaped",
		"wip_override",
		"review_rejected",
		"archived",
		"unarchived",
		"tag_added",
		"tag_removed",
		"tag_dismissed",
		"classification_applied",
		"classification_failed",
	}
	AuditApprovalEventTypes = []string{
		"approval.created",
		"approval.approved",
		"approval.modified_approved",
		"approval.rejected",
		"approval.expired",
		"approval.cancelled",
	}
	// AuditDurableEventTypes lists the dotted event types written by the
	// durable audit_events sources (notification/workspace/member/device/
	// catalog/secret/memory). They are suggestions only; the Hub accepts any
	// bounded exact event type.
	AuditDurableEventTypes = []string{
		"notification.channel_created",
		"notification.channel_deleted",
		"workspace.updated",
		"workspace.archived",
		"workspace.unarchived",
		"member.added",
		"member.updated",
		"member.removed",
		"device.grant_upserted",
		"device.grant_removed",
		"device.revoked",
		"device.enrollment_token_created",
		"catalog.provider_upserted",
		"catalog.provider_deleted",
		"catalog.model_upserted",
		"catalog.model_deleted",
		"secret.created",
		"secret.deleted",
		"memory.verified",
		"memory.unverified",
		"memory.deleted",
	}
)

// AuditEvent is one row of the read-only task/approval feed. Approval rows
// never carry PayloadJSON: the Hub omits arguments and decision notes.
type AuditEvent struct {
	ID            string
	Source        string
	EventType     string
	ActorType     string
	ActorUserID   string
	ActorDeviceID string
	ActorAgentID  string
	TaskID        string
	SessionID     string
	ApprovalID    string
	ResourceType  string
	ResourceID    string
	Summary       string
	PayloadJSON   string
	CreatedAt     time.Time
}

// AuditEventPage is one page of ListAuditEvents.
type AuditEventPage struct {
	Events []AuditEvent
	Total  int64
}

// ListAuditEventsInput filters the audit feed. Sources and EventTypes are
// exact filters; empty means no filter. From/To are optional and To is
// exclusive on the Hub.
type ListAuditEventsInput struct {
	WorkspaceID   string
	Sources       []string
	EventTypes    []string
	ActorUserID   string
	ActorDeviceID string
	From          time.Time
	To            time.Time
	Limit         int32
	Offset        int32
}

// ListAuditEvents pages the read-only union of task events and approvals.
func (c *Client) ListAuditEvents(ctx context.Context, in ListAuditEventsInput) (AuditEventPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return AuditEventPage{}, err
	}
	sources, err := auditSourceEnums(in.Sources)
	if err != nil {
		return AuditEventPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[adminv1.ListAuditEventsResponse], error) {
		return c.admin.ListAuditEvents(ctx, c.withAuth(connect.NewRequest(&adminv1.ListAuditEventsRequest{
			WorkspaceId:   in.WorkspaceID,
			Source:        sources,
			EventType:     trimNonEmpty(in.EventTypes),
			ActorUserId:   strings.TrimSpace(in.ActorUserID),
			ActorDeviceId: strings.TrimSpace(in.ActorDeviceID),
			From:          optionalTimestamp(in.From),
			To:            optionalTimestamp(in.To),
			Limit:         in.Limit,
			Offset:        in.Offset,
		})))
	})
	if err != nil {
		return AuditEventPage{}, mapAdminError(err)
	}
	page := AuditEventPage{Total: resp.GetTotalCount()}
	for _, event := range resp.GetEvents() {
		page.Events = append(page.Events, auditEventFromProto(event))
	}
	return page, nil
}

func auditEventFromProto(event *adminv1.AuditEvent) AuditEvent {
	return AuditEvent{
		ID:            event.GetId(),
		Source:        auditSourceLabel(event.GetSource()),
		EventType:     event.GetEventType(),
		ActorType:     event.GetActorType(),
		ActorUserID:   event.GetActorUserId(),
		ActorDeviceID: event.GetActorDeviceId(),
		ActorAgentID:  event.GetActorAgentId(),
		TaskID:        event.GetTaskId(),
		SessionID:     event.GetSessionId(),
		ApprovalID:    event.GetApprovalId(),
		ResourceType:  event.GetResourceType(),
		ResourceID:    event.GetResourceId(),
		Summary:       event.GetSummary(),
		PayloadJSON:   event.GetPayloadJson(),
		CreatedAt:     timestampTime(event.GetCreatedAt()),
	}
}

func auditSourceEnums(raw []string) ([]adminv1.AuditEventSource, error) {
	seen := map[string]bool{}
	var out []adminv1.AuditEventSource
	for _, value := range raw {
		normalized := strings.ToLower(strings.TrimSpace(value))
		switch normalized {
		case "", AuditSourceAll:
			return nil, nil
		case AuditSourceTask:
			if seen[normalized] {
				continue
			}
			seen[normalized] = true
			out = append(out, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK)
		case AuditSourceApproval:
			if seen[normalized] {
				continue
			}
			seen[normalized] = true
			out = append(out, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL)
		case AuditSourceNotification:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION)
		case AuditSourceWorkspace:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE)
		case AuditSourceMember:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER)
		case AuditSourceDevice:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE)
		case AuditSourceCatalog:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG)
		case AuditSourceSecret:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET)
		case AuditSourceMemory:
			out = appendAuditDurable(out, seen, normalized, adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY)
		default:
			return nil, fmt.Errorf("hubclient: unsupported audit source %q", value)
		}
	}
	return out, nil
}

func appendAuditDurable(out []adminv1.AuditEventSource, seen map[string]bool, name string, source adminv1.AuditEventSource) []adminv1.AuditEventSource {
	if seen[name] {
		return out
	}
	seen[name] = true
	return append(out, source)
}

func auditSourceLabel(source adminv1.AuditEventSource) string {
	switch source {
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_TASK:
		return AuditSourceTask
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_APPROVAL:
		return AuditSourceApproval
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_NOTIFICATION:
		return AuditSourceNotification
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_WORKSPACE:
		return AuditSourceWorkspace
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMBER:
		return AuditSourceMember
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_DEVICE:
		return AuditSourceDevice
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_CATALOG:
		return AuditSourceCatalog
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_SECRET:
		return AuditSourceSecret
	case adminv1.AuditEventSource_AUDIT_EVENT_SOURCE_MEMORY:
		return AuditSourceMemory
	default:
		return ""
	}
}

func trimNonEmpty(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}
