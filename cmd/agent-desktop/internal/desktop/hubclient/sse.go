package hubclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// StreamConfig tunes SSE reconnect behavior. Zero values use defaults.
type StreamConfig struct {
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
	// MaxAttempts bounds consecutive connection failures before Stream returns.
	// Zero means keep retrying with capped backoff.
	MaxAttempts int
}

func (c StreamConfig) withDefaults() StreamConfig {
	if c.ReconnectInitial <= 0 {
		c.ReconnectInitial = 500 * time.Millisecond
	}
	if c.ReconnectMax <= 0 {
		c.ReconnectMax = 10 * time.Second
	}
	return c
}

// BoardHandlers receives typed board stream events.
type BoardHandlers struct {
	OnSnapshot  func(BoardSnapshot)
	OnEvent     func(BoardEvent)
	OnCursor    func(lastEventID string)
	OnError     func(error)
	OnReconnect func(ReconnectHint)
}

// StreamBoard subscribes to GET /v1/streams/workspaces/{id}/board until ctx is
// canceled. initialLastEventID may be empty for a full snapshot.
func (c *Client) StreamBoard(ctx context.Context, workspaceID, initialLastEventID string, cfg StreamConfig, h BoardHandlers) error {
	path := "/v1/streams/workspaces/" + workspaceID + "/board"
	return c.stream(ctx, path, initialLastEventID, cfg, func(ev sseMessage) error {
		switch ev.kind {
		case protocol.SSEKindSnapshot:
			var snap BoardSnapshot
			if err := json.Unmarshal(ev.payload, &snap); err != nil {
				return fmt.Errorf("hubclient: decode board snapshot: %w", err)
			}
			// The gateway's board snapshot omits WIP limits and rich task
			// fields; callers merge it instead of replacing their board.
			snap.Sparse = true
			if h.OnSnapshot != nil {
				h.OnSnapshot(snap)
			}
		case protocol.SSEKindDelta:
			event, snap, err := decodeBoardDelta(ev.payload)
			if err != nil {
				return err
			}
			if snap != nil && h.OnSnapshot != nil {
				h.OnSnapshot(*snap)
			}
			if event != nil && h.OnEvent != nil {
				h.OnEvent(*event)
			}
		case protocol.SSEKindReconnect:
			var hint ReconnectHint
			_ = json.Unmarshal(ev.payload, &hint)
			if h.OnReconnect != nil {
				h.OnReconnect(hint)
			}
		}
		if h.OnCursor != nil && ev.kind != protocol.SSEKindHeartbeat {
			h.OnCursor(ev.id)
		}
		return nil
	}, h.OnError)
}

// SessionHandlers receives typed session stream events. OnTyped receives the
// same events as the legacy callbacks, decoded into a single union with the
// event's Last-Event-ID cursor.
type SessionHandlers struct {
	OnSnapshot   func(SessionSnapshot)
	OnBlockDelta func(SessionBlockDelta)
	OnStatus     func(SessionStatusEvent)
	OnApproval   func(ApprovalSignal)
	OnReconnect  func(ReconnectHint)
	OnTyped      func(SessionEvent)
	OnCursor     func(lastEventID string)
	OnError      func(error)
}

// StreamSession subscribes to GET /v1/streams/sessions/{id} until ctx is
// canceled.
func (c *Client) StreamSession(ctx context.Context, sessionID, initialLastEventID string, cfg StreamConfig, h SessionHandlers) error {
	path := "/v1/streams/sessions/" + sessionID
	return c.stream(ctx, path, initialLastEventID, cfg, func(ev sseMessage) error {
		switch ev.kind {
		case protocol.SSEKindSnapshot:
			var snap SessionSnapshot
			if err := decodeSnapshotInto(ev.payload, &snap); err != nil {
				return err
			}
			if h.OnSnapshot != nil {
				h.OnSnapshot(snap)
			}
			if h.OnTyped != nil {
				h.OnTyped(SessionEvent{Kind: SessionEventSnapshot, EventID: ev.id, Snapshot: &snap})
			}
		case protocol.SSEKindDelta:
			typed, err := decodeSessionDeltaEvent(ev.payload, ev.id)
			if err != nil {
				return err
			}
			dispatchSessionDelta(typed, h)
		case protocol.SSEKindReconnect:
			if hint, ok := decodeReconnectHint(ev.payload); ok {
				if h.OnReconnect != nil {
					h.OnReconnect(hint)
				}
				if h.OnTyped != nil {
					h.OnTyped(SessionEvent{Kind: SessionEventReconnect, EventID: ev.id, Reconnect: &hint})
				}
			}
		}
		if h.OnCursor != nil && ev.kind != protocol.SSEKindHeartbeat {
			h.OnCursor(ev.id)
		}
		return nil
	}, h.OnError)
}

func decodeReconnectHint(payload []byte) (ReconnectHint, bool) {
	var hint ReconnectHint
	if err := json.Unmarshal(payload, &hint); err == nil && (hint.Reason != "" || hint.RetryAfterMS > 0) {
		return hint, true
	}
	var pb hubv1.ReconnectHintEvent
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &pb); err == nil && (pb.GetReason() != "" || pb.GetRetryAfterMs() > 0) {
		return ReconnectHint{Type: SessionEventReconnect, Reason: pb.GetReason(), RetryAfterMS: int(pb.GetRetryAfterMs())}, true
	}
	return hint, false
}

func dispatchSessionDelta(ev SessionEvent, h SessionHandlers) {
	switch ev.Kind {
	case SessionEventSnapshot:
		if h.OnSnapshot != nil && ev.Snapshot != nil {
			h.OnSnapshot(*ev.Snapshot)
		}
	case SessionEventBlockDelta:
		if h.OnBlockDelta != nil && ev.Delta != nil {
			h.OnBlockDelta(*ev.Delta)
		}
	case SessionEventStatus:
		if h.OnStatus != nil && ev.Status != nil {
			h.OnStatus(*ev.Status)
		}
	case SessionEventApproval:
		if h.OnApproval != nil && ev.Approval != nil {
			h.OnApproval(*ev.Approval)
		}
	case SessionEventReconnect:
		if h.OnReconnect != nil && ev.Reconnect != nil {
			h.OnReconnect(*ev.Reconnect)
		}
	}
	if h.OnTyped != nil && ev.Kind != "" {
		h.OnTyped(ev)
	}
}

type sseMessage struct {
	id      string
	kind    string
	topic   string
	payload json.RawMessage
}

// errPermanentStream marks a stream rejection that reconnecting cannot fix
// (for example a permission or not-found response).
var errPermanentStream = errors.New("hubclient: permanent stream error")

type permanentStreamError struct {
	path   string
	status int
	body   string
}

func (e *permanentStreamError) Error() string {
	return fmt.Sprintf("hubclient: stream %s: %d: %s", e.path, e.status, e.body)
}

func (e *permanentStreamError) Unwrap() error { return errPermanentStream }

type envelope struct {
	ID        string          `json:"id"`
	Topic     string          `json:"topic"`
	Kind      string          `json:"kind"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

func (c *Client) stream(
	ctx context.Context,
	path, lastEventID string,
	cfg StreamConfig,
	handle func(sseMessage) error,
	onError func(error),
) error {
	cfg = cfg.withDefaults()
	if err := c.ensureFresh(ctx, false); err != nil {
		return err
	}
	backoff := cfg.ReconnectInitial
	failures := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.streamOnce(ctx, path, lastEventID, &lastEventID, handle, func() {
			// A successful response means the transport recovered: start the
			// backoff budget over instead of staying at the cap forever.
			failures = 0
			backoff = cfg.ReconnectInitial
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, errPermanentStream) {
			return err
		}
		// A timeout on a per-request context (or a server-closed body) is not
		// fatal while the parent context is still alive: reconnect instead.
		if err == nil {
			err = io.EOF
		}
		if onError != nil {
			onError(err)
		}
		failures++
		if cfg.MaxAttempts > 0 && failures >= cfg.MaxAttempts {
			return fmt.Errorf("hubclient: SSE reconnect limit reached: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > cfg.ReconnectMax {
			backoff = cfg.ReconnectMax
		}
	}
}

func (c *Client) streamOnce(
	ctx context.Context,
	path, lastEventID string,
	cursor *string,
	handle func(sseMessage) error,
	onOpen func(),
) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if tok := c.bearer(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := c.sseHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		if _, rerr := c.refresh(ctx, c.bearer()); rerr != nil {
			return fmt.Errorf("hubclient: stream unauthorized and refresh failed: %w", rerr)
		}
		return errors.New("hubclient: stream token refreshed")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		err := fmt.Errorf("hubclient: stream %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
		switch resp.StatusCode {
		case http.StatusForbidden, http.StatusNotFound:
			return &permanentStreamError{path: path, status: resp.StatusCode, body: strings.TrimSpace(string(body))}
		}
		return err
	}
	if onOpen != nil {
		onOpen()
	}

	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	var (
		id     string
		idLine string
		event  string
		data   []string
	)
	dispatch := func() error {
		if len(data) == 0 && id == "" && event == "" {
			return nil
		}
		raw := strings.Join(data, "\n")
		id, event, data = "", "", data[:0]
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		var env envelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return fmt.Errorf("hubclient: decode SSE envelope: %w", err)
		}
		msg := sseMessage{
			id:      env.ID,
			kind:    env.Kind,
			topic:   env.Topic,
			payload: env.Payload,
		}
		if msg.kind == "" {
			msg.kind = strings.TrimSpace(event)
		}
		if msg.id == "" {
			msg.id = strings.TrimSpace(idLine)
		}
		if msg.kind == "" {
			return nil
		}
		if msg.kind == protocol.SSEKindHeartbeat {
			return nil
		}
		if msg.id != "" {
			*cursor = msg.id
		}
		return handle(msg)
	}

	// idLine holds the SSE "id" field separately: the JSON envelope usually
	// repeats it, but an older gateway may only set the field.
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && len(line) == 0 {
			if errors.Is(readErr, io.EOF) {
				_ = dispatch()
				return io.EOF
			}
			return readErr
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			idLine = ""
		} else if strings.HasPrefix(line, ":") {
			// comment / heartbeat
		} else {
			field, value, ok := strings.Cut(line, ":")
			if !ok {
				field, value = line, ""
			}
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "id":
				idLine = value
				id = value
			case "event":
				event = value
			case "data":
				data = append(data, value)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if err := dispatch(); err != nil {
					return err
				}
				return io.EOF
			}
			return readErr
		}
	}
}

func decodeBoardDelta(payload []byte) (*BoardEvent, *BoardSnapshot, error) {
	var probe struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &probe); err == nil && probe.Type != "" {
		event := &BoardEvent{Kind: normalizeBoardKind(probe.Type)}
		if event.Kind == protocol.SSEKindSnapshot {
			var snap BoardSnapshot
			if err := json.Unmarshal(probe.Data, &snap); err != nil {
				return nil, nil, fmt.Errorf("hubclient: decode board snapshot delta: %w", err)
			}
			if snap.Columns != nil || snap.Tasks != nil {
				snap.Sparse = true
			}
			return event, &snap, nil
		}
		switch event.Kind {
		case "task.upserted":
			var upsert taskv1.TaskUpsertedEvent
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(probe.Data, &upsert); err == nil {
				event.Task = upsert.GetTask()
			}
		case "task.moved":
			var moved taskv1.TaskMovedEvent
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(probe.Data, &moved); err == nil {
				event.Move = boardTaskMovedFromProto(&moved)
			}
		default:
			event.Deps = decodeTaskGraphBoardEvent(event.Kind, probe.Data)
		}
		if event.Task == nil && event.Move == nil && len(probe.Data) > 0 {
			var legacyResp taskv1.SubscribeBoardEventsResponse
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(probe.Data, &legacyResp); err == nil {
				event.Proto = &legacyResp
				event.EventID = legacyResp.GetEventId()
				if t := legacyResp.GetTaskUpserted().GetTask(); t != nil {
					event.Task = t
				}
				if m := legacyResp.GetTaskMoved(); m != nil {
					event.Move = boardTaskMovedFromProto(m)
				}
			}
		}
		return event, nil, nil
	}
	var resp taskv1.SubscribeBoardEventsResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &resp); err != nil {
		return nil, nil, fmt.Errorf("hubclient: decode board delta: %w", err)
	}
	event := &BoardEvent{
		EventID: resp.GetEventId(),
		Proto:   &resp,
	}
	switch {
	case resp.GetTaskUpserted() != nil:
		event.Kind = "task.upserted"
		event.Task = resp.GetTaskUpserted().GetTask()
	case resp.GetTaskMoved() != nil:
		event.Kind = "task.moved"
		event.Move = boardTaskMovedFromProto(resp.GetTaskMoved())
	case resp.GetTaskEvent() != nil:
		event.Kind = "task.event"
	case resp.GetSnapshot() != nil:
		event.Kind = protocol.SSEKindSnapshot
	}
	return event, nil, nil
}

// decodeTaskGraphBoardEvent decodes the {type,data} payload of a dependency/review
// board delta. Unknown kinds and malformed data return nil so callers ignore
// them rather than failing the stream.
func decodeTaskGraphBoardEvent(kind string, raw json.RawMessage) *BoardDepsEvent {
	switch kind {
	case BoardKindDependenciesChanged, BoardKindReviewRejected, BoardKindReviewResubmitted,
		BoardKindDecomposed, BoardKindStartOverride:
	default:
		return nil
	}
	var wire struct {
		WorkspaceID             string             `json:"workspace_id"`
		TaskID                  string             `json:"task_id"`
		ParentTaskID            string             `json:"parent_task_id"`
		Change                  string             `json:"change"`
		AddedDependencies       []wireBoardTaskRef `json:"added_dependencies"`
		RemovedDependencies     []wireBoardTaskRef `json:"removed_dependencies"`
		RemovedDependencyIDs    []string           `json:"removed_dependency_ids"`
		Dependencies            []wireBoardTaskRef `json:"dependencies"`
		Subtasks                []wireBoardTaskRef `json:"subtasks"`
		SubtaskCount            int                `json:"subtask_count"`
		UnfinishedDependencies  []wireBoardTaskRef `json:"unfinished_dependencies"`
		UnfinishedDependencyIDs []string           `json:"unfinished_dependency_ids"`
		ReviewNote              string             `json:"review_note"`
		Note                    string             `json:"note"`
		EdgeCount               int                `json:"edge_count"`
		GraphVersion            string             `json:"graph_version"`
		Actor                   wireBoardActor     `json:"actor"`
		CreatedAt               string             `json:"created_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil
	}
	out := &BoardDepsEvent{
		Kind:                    kind,
		WorkspaceID:             wire.WorkspaceID,
		TaskID:                  wire.TaskID,
		ParentTaskID:            wire.ParentTaskID,
		Change:                  wire.Change,
		Added:                   wireBoardTaskRefs(wire.AddedDependencies),
		Removed:                 wireBoardTaskRefs(wire.RemovedDependencies),
		RemovedDependencyIDs:    wire.RemovedDependencyIDs,
		Dependencies:            wireBoardTaskRefs(wire.Dependencies),
		Subtasks:                wireBoardTaskRefs(wire.Subtasks),
		SubtaskCount:            wire.SubtaskCount,
		Unfinished:              wireBoardTaskRefs(wire.UnfinishedDependencies),
		UnfinishedDependencyIDs: wire.UnfinishedDependencyIDs,
		ReviewNote:              wire.ReviewNote,
		Note:                    wire.Note,
		EdgeCount:               wire.EdgeCount,
		GraphVersion:            wire.GraphVersion,
		Actor: BoardEventActor{
			ActorType: wire.Actor.ActorType,
			UserID:    wire.Actor.UserID,
			DeviceID:  wire.Actor.DeviceID,
			AgentID:   wire.Actor.AgentID,
		},
	}
	if wire.CreatedAt != "" {
		if ts, err := time.Parse(time.RFC3339Nano, wire.CreatedAt); err == nil {
			out.CreatedAt = ts
		}
	}
	return out
}

type wireBoardTaskRef struct {
	TaskID         string `json:"task_id"`
	Title          string `json:"title"`
	ColumnID       string `json:"column_id"`
	ColumnCategory string `json:"column_category"`
	Archived       bool   `json:"archived"`
}

type wireBoardActor struct {
	ActorType string `json:"actor_type"`
	UserID    string `json:"user_id"`
	DeviceID  string `json:"device_id"`
	AgentID   string `json:"agent_id"`
}

func wireBoardTaskRefs(in []wireBoardTaskRef) []BoardTaskRef {
	if len(in) == 0 {
		return nil
	}
	out := make([]BoardTaskRef, 0, len(in))
	for _, ref := range in {
		out = append(out, BoardTaskRef{
			TaskID:         ref.TaskID,
			Title:          ref.Title,
			ColumnID:       ref.ColumnID,
			ColumnCategory: ref.ColumnCategory,
			Archived:       ref.Archived,
		})
	}
	return out
}

func boardTaskMovedFromProto(m *taskv1.TaskMovedEvent) *BoardTaskMoved {
	if m == nil {
		return nil
	}
	return &BoardTaskMoved{
		TaskID:       m.GetTaskId(),
		FromColumnID: m.GetFromColumnId(),
		ToColumnID:   m.GetToColumnId(),
		Position:     m.GetPosition(),
	}
}

// normalizeBoardKind accepts the legacy gateway spelling (task_moved,
// TASK_MOVED) and the canonical dotted form (task.moved).
func normalizeBoardKind(kind string) string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	kind = strings.ReplaceAll(kind, "_", ".")
	kind = strings.ReplaceAll(kind, "-", ".")
	return kind
}
