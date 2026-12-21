package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const defaultSSEHeartbeatInterval = 15 * time.Second

// SubscribeSessionStream implements hubv1connect.HubControlServiceHandler.SubscribeSessionStream.
// It emits Snapshot + Delta events via protocol.Cursor and supports Last-Event-ID resume.
func (s *Server) SubscribeSessionStream(
	ctx context.Context,
	req *connect.Request[hubv1.SubscribeSessionStreamRequest],
	stream *connect.ServerStream[hubv1.SubscribeSessionStreamResponse],
) error {
	if req == nil || req.Msg == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated scope required"))
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	lastEventID := strings.TrimSpace(req.Msg.GetLastEventId())
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(req.Header().Get("Last-Event-ID"))
	}
	if lastEventID != "" {
		if _, err := protocol.ParseLastEventID(lastEventID); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid last_event_id: %w", err))
		}
	}

	topic := protocol.SessionTopic(sessionID.String())
	sub, err := s.broker.Subscribe(topic, lastEventID)
	if err != nil {
		if errors.Is(err, ErrBrokerClosed) {
			return connect.NewError(connect.CodeUnavailable, err)
		}
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	defer sub.Close()

	needSnapshot := lastEventID == "" || sub.ReplayGap
	var snapshot *hubv1.SessionSnapshot
	err = s.withSessionReadScope(ctx, scope, sessionID, func(ctx context.Context, tx pgx.Tx, resolvedScope db.Scope) error {
		if needSnapshot {
			snap, snapErr := loadSessionSnapshotTx(ctx, tx, sessionID)
			if snapErr != nil {
				return snapErr
			}
			snapshot = snap
			return nil
		}
		// Still enforce fail-closed RLS read check even when resuming purely from replay buffer.
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, sessionID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return mapGatewayDBError(err, "subscribe session stream")
	}

	if needSnapshot {
		snapCursor := sub.LatestCursor
		if snapCursor.IsZero() {
			snapCursor = protocol.Cursor{Seq: 0, ID: "snapshot"}
		}
		if err := stream.Send(&hubv1.SubscribeSessionStreamResponse{
			EventId:   snapCursor.Encode(),
			SessionId: sessionID.String(),
			Timestamp: timestamppb.New(s.now().UTC()),
			Payload: &hubv1.SubscribeSessionStreamResponse_Snapshot{
				Snapshot: snapshot,
			},
		}); err != nil {
			return err
		}
	} else {
		for _, msg := range sub.Replay {
			if msg.SessionEvent == nil {
				continue
			}
			if err := stream.Send(msg.SessionEvent); err != nil {
				return err
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-sub.C:
			if !ok {
				return nil
			}
			if msg.SessionEvent == nil {
				continue
			}
			if err := stream.Send(msg.SessionEvent); err != nil {
				return err
			}
		}
	}
}

// HandleSessionSSE serves HTTP Server-Sent Events for GET /v1/streams/sessions/{session_id}.
func (s *Server) HandleSessionSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope, err := s.authenticateHTTPRequest(r)
	if err != nil {
		writeHTTPAuthError(w, err)
		return
	}

	sessionIDStr := strings.TrimSpace(r.PathValue("session_id"))
	if sessionIDStr == "" {
		// Support fallback path parsing if served without Go 1.22 ServeMux pattern.
		trimmed := strings.TrimPrefix(r.URL.Path, "/v1/streams/sessions/")
		sessionIDStr = strings.Trim(trimmed, "/")
	}
	sessionID, err := uuid.Parse(sessionIDStr)
	if err != nil || sessionID == uuid.Nil {
		http.Error(w, "invalid session_id", http.StatusBadRequest)
		return
	}

	// A device JWT binds to the session's workspace and must hold an explicit
	// device_workspaces grant. Users keep the existing user/RLS path.
	scope, err = s.bindDeviceSessionScope(r.Context(), scope, sessionID)
	if err != nil {
		writeHTTPDBError(w, err)
		return
	}

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if lastEventID != "" {
		if _, err := protocol.ParseLastEventID(lastEventID); err != nil {
			http.Error(w, "invalid Last-Event-ID", http.StatusBadRequest)
			return
		}
	}

	topic := protocol.SessionTopic(sessionID.String())
	sub, err := s.broker.Subscribe(topic, lastEventID)
	if err != nil {
		if errors.Is(err, ErrBrokerClosed) {
			http.Error(w, "stream broker shutting down", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer sub.Close()

	needSnapshot := lastEventID == "" || sub.ReplayGap
	var snapshot *hubv1.SessionSnapshot
	err = s.withSessionReadScope(r.Context(), scope, sessionID, func(ctx context.Context, tx pgx.Tx, _ db.Scope) error {
		if needSnapshot {
			snap, snapErr := loadSessionSnapshotTx(ctx, tx, sessionID)
			if snapErr != nil {
				return snapErr
			}
			snapshot = snap
			return nil
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, sessionID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return pgx.ErrNoRows
		}
		return nil
	})
	if err != nil {
		writeHTTPDBError(w, err)
		return
	}

	flusher, ok := prepareSSEResponse(w)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	if needSnapshot {
		snapJSON, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(snapshot)
		if err != nil {
			http.Error(w, "failed to encode snapshot", http.StatusInternalServerError)
			return
		}
		snapCursor := sub.LatestCursor
		if snapCursor.IsZero() {
			snapCursor = protocol.Cursor{Seq: 0, ID: "snapshot"}
		}
		ev := protocol.SSEEvent{
			ID:        snapCursor,
			Topic:     topic,
			Kind:      protocol.SSEKindSnapshot,
			Timestamp: s.now().UTC(),
			Payload:   snapJSON,
		}
		if err := writeSSEEvent(w, flusher, ev); err != nil {
			return
		}
	} else {
		for _, msg := range sub.Replay {
			if err := writeSSEEvent(w, flusher, msg.Event); err != nil {
				return
			}
		}
	}

	s.streamSSELoop(r.Context(), w, flusher, topic, sub)
}

// HandleWorkspaceBoardSSE serves HTTP Server-Sent Events for GET /v1/streams/workspaces/{workspace_id}/board.
func (s *Server) HandleWorkspaceBoardSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scope, err := s.authenticateHTTPRequest(r)
	if err != nil {
		writeHTTPAuthError(w, err)
		return
	}

	wsIDStr := strings.TrimSpace(r.PathValue("workspace_id"))
	if wsIDStr == "" {
		trimmed := strings.TrimPrefix(r.URL.Path, "/v1/streams/workspaces/")
		trimmed = strings.TrimSuffix(trimmed, "/board")
		wsIDStr = strings.Trim(trimmed, "/")
	}
	wsID, err := uuid.Parse(wsIDStr)
	if err != nil || wsID == uuid.Nil {
		http.Error(w, "invalid workspace_id", http.StatusBadRequest)
		return
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != wsID {
		http.Error(w, "workspace_id does not match authenticated scope", http.StatusForbidden)
		return
	}
	scope, err = s.bindDeviceWorkspaceScope(r.Context(), scope, wsID)
	if err != nil {
		writeHTTPDBError(w, err)
		return
	}
	scope.WorkspaceID = &wsID

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if lastEventID != "" {
		if _, err := protocol.ParseLastEventID(lastEventID); err != nil {
			http.Error(w, "invalid Last-Event-ID", http.StatusBadRequest)
			return
		}
	}

	topic := protocol.WorkspaceBoardTopic(wsID.String())
	sub, err := s.broker.Subscribe(topic, lastEventID)
	if err != nil {
		if errors.Is(err, ErrBrokerClosed) {
			http.Error(w, "stream broker shutting down", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer sub.Close()

	needSnapshot := lastEventID == "" || sub.ReplayGap
	var boardSnapshotJSON json.RawMessage
	err = db.WithScopeReadOnlyTx(r.Context(), s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var boardID uuid.UUID
		var boardName string
		if err := tx.QueryRow(ctx, `SELECT id, name FROM task_boards WHERE workspace_id = $1`, wsID).Scan(&boardID, &boardName); err != nil {
			return err
		}
		if !needSnapshot {
			return nil
		}

		type colSnap struct {
			ID        uuid.UUID `json:"id"`
			Name      string    `json:"name"`
			Category  string    `json:"category"`
			IsDefault bool      `json:"is_default"`
		}
		type taskSnap struct {
			ID              uuid.UUID  `json:"id"`
			ColumnID        uuid.UUID  `json:"column_id"`
			Title           string     `json:"title"`
			Priority        string     `json:"priority"`
			ActiveSessionID *uuid.UUID `json:"active_session_id,omitempty"`
		}

		cols := make([]colSnap, 0, 5)
		cRows, err := tx.Query(ctx, `
			SELECT id, name, category, is_default
			FROM task_columns
			WHERE board_id = $1
			ORDER BY position ASC, id ASC`, boardID)
		if err != nil {
			return err
		}
		for cRows.Next() {
			var c colSnap
			if err := cRows.Scan(&c.ID, &c.Name, &c.Category, &c.IsDefault); err != nil {
				cRows.Close()
				return err
			}
			cols = append(cols, c)
		}
		if err := cRows.Err(); err != nil {
			cRows.Close()
			return err
		}
		cRows.Close()

		tasks := make([]taskSnap, 0)
		tRows, err := tx.Query(ctx, `
			SELECT id, column_id, title, priority, active_session_id
			FROM tasks
			WHERE board_id = $1 AND archived_at IS NULL
			ORDER BY position ASC, id ASC`, boardID)
		if err != nil {
			return err
		}
		for tRows.Next() {
			var t taskSnap
			if err := tRows.Scan(&t.ID, &t.ColumnID, &t.Title, &t.Priority, &t.ActiveSessionID); err != nil {
				tRows.Close()
				return err
			}
			tasks = append(tasks, t)
		}
		if err := tRows.Err(); err != nil {
			tRows.Close()
			return err
		}
		tRows.Close()

		raw, err := json.Marshal(struct {
			WorkspaceID uuid.UUID  `json:"workspace_id"`
			BoardID     uuid.UUID  `json:"board_id"`
			BoardName   string     `json:"board_name"`
			Columns     []colSnap  `json:"columns"`
			Tasks       []taskSnap `json:"tasks"`
		}{
			WorkspaceID: wsID,
			BoardID:     boardID,
			BoardName:   boardName,
			Columns:     cols,
			Tasks:       tasks,
		})
		if err != nil {
			return err
		}
		boardSnapshotJSON = raw
		return nil
	})
	if err != nil {
		writeHTTPDBError(w, err)
		return
	}

	flusher, ok := prepareSSEResponse(w)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	if needSnapshot {
		snapCursor := sub.LatestCursor
		if snapCursor.IsZero() {
			snapCursor = protocol.Cursor{Seq: 0, ID: "snapshot"}
		}
		ev := protocol.SSEEvent{
			ID:        snapCursor,
			Topic:     topic,
			Kind:      protocol.SSEKindSnapshot,
			Timestamp: s.now().UTC(),
			Payload:   boardSnapshotJSON,
		}
		if err := writeSSEEvent(w, flusher, ev); err != nil {
			return
		}
	} else {
		for _, msg := range sub.Replay {
			if err := writeSSEEvent(w, flusher, msg.Event); err != nil {
				return
			}
		}
	}

	s.streamSSELoop(r.Context(), w, flusher, topic, sub)
}

func (s *Server) streamSSELoop(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, topic string, sub Subscription) {
	hbInterval := s.heartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultSSEHeartbeatInterval
	}
	ticker := time.NewTicker(hbInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-sub.C:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, flusher, msg.Event); err != nil {
				return
			}
		case <-ticker.C:
			hb := protocol.SSEEvent{
				ID:        protocol.Cursor{Seq: 0, ID: "hb"},
				Topic:     topic,
				Kind:      protocol.SSEKindHeartbeat,
				Timestamp: s.now().UTC(),
				Payload:   json.RawMessage(`{}`),
			}
			if err := writeSSEEvent(w, flusher, hb); err != nil {
				return
			}
		}
	}
}

func prepareSSEResponse(w http.ResponseWriter) (http.Flusher, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	return flusher, true
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev protocol.SSEEvent) error {
	if _, err := w.Write([]byte(ev.FormatSSE())); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func (s *Server) withSessionReadScope(
	ctx context.Context,
	scope db.Scope,
	sessionID uuid.UUID,
	fn func(ctx context.Context, tx pgx.Tx, resolvedScope db.Scope) error,
) error {
	return db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		return fn(ctx, tx, scope)
	})
}

// bindDeviceSessionScope resolves the workspace for a device JWT on the session
// SSE path and enforces the `device_workspaces` grant. The join returns no row
// both for a missing session and for a device without access, so the endpoint
// cannot be used to enumerate sessions across workspaces.
func (s *Server) bindDeviceSessionScope(ctx context.Context, scope db.Scope, sessionID uuid.UUID) (db.Scope, error) {
	if scope.DeviceID == nil {
		return scope, nil
	}
	var wsID uuid.UUID
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT s.workspace_id
			FROM sessions s
			JOIN device_workspaces dw
			  ON dw.workspace_id = s.workspace_id AND dw.device_id = $2
			WHERE s.id = $1`, sessionID, *scope.DeviceID).Scan(&wsID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return scope, connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to session"))
	}
	if err != nil {
		return scope, connect.NewError(connect.CodeInternal, err)
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != wsID {
		return scope, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match session workspace"))
	}
	scope.WorkspaceID = &wsID
	return scope, nil
}

// bindDeviceWorkspaceScope enforces a device's `device_workspaces` grant for a
// board SSE stream and fills in the workspace when the request did not carry
// X-Workspace-Id.
func (s *Server) bindDeviceWorkspaceScope(ctx context.Context, scope db.Scope, wsID uuid.UUID) (db.Scope, error) {
	if scope.DeviceID == nil {
		return scope, nil
	}
	if scope.WorkspaceID != nil {
		if *scope.WorkspaceID != wsID {
			return scope, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		return scope, nil
	}
	var accessMode string
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
			*scope.DeviceID, wsID,
		).Scan(&accessMode)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return scope, connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
	}
	if err != nil {
		return scope, connect.NewError(connect.CodeInternal, err)
	}
	scope.WorkspaceID = &wsID
	return scope, nil
}

func loadSessionSnapshotTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) (*hubv1.SessionSnapshot, error) {
	var (
		wsID           uuid.UUID
		status         string
		headMessageID  *uuid.UUID
		summary        *string
		compactedMsgID *uuid.UUID
		maxBudgetNum   pgtype.Numeric
		spentNum       pgtype.Numeric
		reservedNum    pgtype.Numeric
	)
	const qSession = `
		SELECT
			workspace_id, status, head_message_id, summary, compacted_up_to_message_id,
			max_budget_usd, spent_usd, reserved_budget_usd
		FROM sessions
		WHERE id = $1`
	if err := tx.QueryRow(ctx, qSession, sessionID).Scan(
		&wsID, &status, &headMessageID, &summary, &compactedMsgID,
		&maxBudgetNum, &spentNum, &reservedNum,
	); err != nil {
		return nil, err
	}

	maxBudgetStr, err := numericToUSDString(maxBudgetNum)
	if err != nil {
		return nil, fmt.Errorf("convert max_budget_usd: %w", err)
	}
	spentStr, err := numericToUSDString(spentNum)
	if err != nil {
		return nil, fmt.Errorf("convert spent_usd: %w", err)
	}
	reservedStr, err := numericToUSDString(reservedNum)
	if err != nil {
		return nil, fmt.Errorf("convert reserved_budget_usd: %w", err)
	}

	snap := &hubv1.SessionSnapshot{
		SessionId:              sessionID.String(),
		WorkspaceId:            wsID.String(),
		Status:                 dbSessionStatusToProto(status),
		HeadMessageId:          uuidPtrStr(headMessageID),
		Summary:                connectx.DerefString(summary),
		CompactedUpToMessageId: uuidPtrStr(compactedMsgID),
		MaxBudgetUsd:           maxBudgetStr,
		SpentUsd:               spentStr,
		ReservedBudgetUsd:      reservedStr,
	}

	if headMessageID == nil {
		return snap, nil
	}

	messages, err := loadActiveBranchMessagesTx(ctx, tx, sessionID, compactedMsgID)
	if err != nil {
		return nil, err
	}
	snap.Messages = messages
	return snap, nil
}

// loadActiveBranchMessagesTx traverses sessions.head_message_id -> messages.parent_id
// via recursive CTE, stopping at compacted_up_to_message_id (inclusive or exclusive?
// ADR-0015 & prompt: "stopping at compacted_up_to_message_id"; messages up to compacted_up_to_message_id
// are summarized in `sessions.summary`, so stopping when parent traversal reaches compacted_up_to_message_id
// yields only the uncompacted active suffix, or if head == compacted_up_to_message_id returns empty/that boundary).
// Wait: stopping recursion when `b.id = compacted_up_to_message_id` includes messages after compacted_up_to_message_id;
// and filtering `WHERE compacted_up_to_message_id IS NULL OR id <> compacted_up_to_message_id` avoids duplicating
// the already-compacted message! Let's include `WHERE b.id <> compacted_up_to_message_id` in recursion and return
// the active uncompacted branch (excluding compacted_up_to_message_id itself only if head != compacted_up_to_message_id,
// or returning up to and stopping at compacted_up_to_message_id).
func loadActiveBranchMessagesTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID uuid.UUID,
	compactedUpTo *uuid.UUID,
) ([]*hubv1.SessionMessage, error) {
	const qBranch = `
		WITH RECURSIVE branch(
			id, session_id, parent_id, device_id, model_id, role, status,
			token_usage, cost_usd, created_at, settled_at, depth
		) AS (
			SELECT
				m.id, m.session_id, m.parent_id, m.device_id, m.model_id, m.role, m.status,
				m.token_usage, m.cost_usd, m.created_at, m.settled_at, 0
			FROM sessions s
			JOIN messages m ON m.id = s.head_message_id AND m.session_id = s.id
			WHERE s.id = $1
			  AND ($2::uuid IS NULL OR m.id <> $2::uuid)
			UNION ALL
			SELECT
				p.id, p.session_id, p.parent_id, p.device_id, p.model_id, p.role, p.status,
				p.token_usage, p.cost_usd, p.created_at, p.settled_at, b.depth + 1
			FROM branch b
			JOIN messages p ON p.id = b.parent_id AND p.session_id = b.session_id
			WHERE ($2::uuid IS NULL OR p.id <> $2::uuid)
			  AND b.depth < 10000
		)
		SELECT
			id, session_id, parent_id, device_id, model_id, role, status,
			token_usage, cost_usd, created_at, settled_at
		FROM branch
		ORDER BY depth DESC`

	rows, err := tx.Query(ctx, qBranch, sessionID, compactedUpTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []*hubv1.SessionMessage
	msgMap := make(map[uuid.UUID]*hubv1.SessionMessage)
	var msgIDs []uuid.UUID

	for rows.Next() {
		var (
			id         uuid.UUID
			sessID     uuid.UUID
			parentID   *uuid.UUID
			deviceID   *uuid.UUID
			modelID    *uuid.UUID
			role       string
			status     string
			tokenUsage []byte
			costNum    pgtype.Numeric
			createdAt  time.Time
			settledAt  *time.Time
		)
		if err := rows.Scan(
			&id, &sessID, &parentID, &deviceID, &modelID, &role, &status,
			&tokenUsage, &costNum, &createdAt, &settledAt,
		); err != nil {
			return nil, err
		}
		costStr, err := numericToUSDString(costNum)
		if err != nil {
			return nil, fmt.Errorf("convert message cost_usd: %w", err)
		}
		pbMsg := &hubv1.SessionMessage{
			Id:             id.String(),
			SessionId:      sessID.String(),
			ParentId:       uuidPtrStr(parentID),
			DeviceId:       uuidPtrStr(deviceID),
			ModelId:        uuidPtrStr(modelID),
			Role:           dbMessageRoleToProto(role),
			Status:         dbMessageStatusToProto(status),
			TokenUsageJson: string(tokenUsage),
			CostUsd:        costStr,
			CreatedAt:      timestamppb.New(createdAt),
		}
		if settledAt != nil {
			pbMsg.SettledAt = timestamppb.New(*settledAt)
		}
		msgs = append(msgs, pbMsg)
		msgMap[id] = pbMsg
		msgIDs = append(msgIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(msgIDs) == 0 {
		return msgs, nil
	}

	const qBlocks = `
		SELECT
			b.id, b.message_id, b.seq_index, b.block_type, b.content, b.payload,
			b.tool_id, b.tool_call_id, b.attachment_id, b.created_at, m.status
		FROM message_blocks b
		JOIN messages m ON m.id = b.message_id AND m.session_id = b.session_id
		WHERE b.session_id = $1
		  AND b.message_id = ANY($2::uuid[])
		ORDER BY b.message_id ASC, b.seq_index ASC`
	bRows, err := tx.Query(ctx, qBlocks, sessionID, msgIDs)
	if err != nil {
		return nil, err
	}
	defer bRows.Close()

	for bRows.Next() {
		var (
			id           uuid.UUID
			messageID    uuid.UUID
			seqIndex     int32
			blockType    string
			content      *string
			payload      []byte
			toolID       *uuid.UUID
			toolCallID   *string
			attachmentID *uuid.UUID
			createdAt    time.Time
			msgStatus    string
		)
		if err := bRows.Scan(
			&id, &messageID, &seqIndex, &blockType, &content, &payload,
			&toolID, &toolCallID, &attachmentID, &createdAt, &msgStatus,
		); err != nil {
			return nil, err
		}
		if parent, ok := msgMap[messageID]; ok {
			parent.Blocks = append(parent.Blocks, &hubv1.MessageBlock{
				Id:           id.String(),
				MessageId:    messageID.String(),
				SeqIndex:     seqIndex,
				BlockType:    dbBlockTypeToProto(blockType),
				Content:      connectx.DerefString(content),
				PayloadJson:  string(payload),
				ToolId:       uuidPtrStr(toolID),
				ToolCallId:   connectx.DerefString(toolCallID),
				AttachmentId: uuidPtrStr(attachmentID),
				CreatedAt:    timestamppb.New(createdAt),
				IsFinal:      msgStatus != "streaming",
				Status:       dbMessageStatusToProto(msgStatus),
			})
		}
	}
	if err := bRows.Err(); err != nil {
		return nil, err
	}

	return msgs, nil
}
