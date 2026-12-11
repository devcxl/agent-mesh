package real_e2e

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

type sessionState struct {
	status          string
	headMessageID   *uuid.UUID
	leaseSessionID  *uuid.UUID
	leaseExpiresAt  *time.Time
	messageCount    int
	assistantCount  int
	assistantID     *uuid.UUID
	blockCount      int
	assistantBlocks int
	textContent     string
}

func (h *harness) readSessionState(sessionID, worktreeID string) sessionState {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var state sessionState
	err := h.adminPool.QueryRow(ctx, `
		SELECT s.status, s.head_message_id, w.lease_session_id, w.lease_expires_at,
		       (SELECT count(*) FROM messages m WHERE m.session_id = s.id),
		       (SELECT count(*) FROM messages m WHERE m.session_id = s.id AND m.role = 'assistant')
		FROM sessions s
		JOIN worktrees w ON w.id = s.worktree_id
		WHERE s.id = $1`, sessionID,
	).Scan(&state.status, &state.headMessageID, &state.leaseSessionID, &state.leaseExpiresAt,
		&state.messageCount, &state.assistantCount)
	if err != nil {
		h.t.Fatalf("read session state: %v", err)
	}

	rows, err := h.adminPool.Query(ctx, `
		SELECT m.id, mb.block_type, mb.content
		FROM messages m
		LEFT JOIN message_blocks mb ON mb.message_id = m.id
		WHERE m.session_id = $1 AND m.role = 'assistant'`, sessionID)
	if err != nil {
		h.t.Fatalf("read assistant blocks: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var blockType *string
		var content *string
		if err := rows.Scan(&id, &blockType, &content); err != nil {
			h.t.Fatalf("scan assistant block: %v", err)
		}
		if state.assistantID == nil {
			idCopy := id
			state.assistantID = &idCopy
		}
		if blockType == nil {
			continue
		}
		state.assistantBlocks++
		if *blockType == "text" && content != nil {
			state.textContent = *content
		}
	}
	if err := rows.Err(); err != nil {
		h.t.Fatalf("iterate assistant blocks: %v", err)
	}

	err = h.adminPool.QueryRow(ctx, `
		SELECT count(*)
		FROM message_blocks mb
		JOIN messages m ON m.id = mb.message_id
		WHERE m.session_id = $1`, sessionID).Scan(&state.blockCount)
	if err != nil {
		h.t.Fatalf("count session blocks: %v", err)
	}
	return state
}

func uuidPtr(id *uuid.UUID) string {
	if id == nil {
		return "<nil>"
	}
	return id.String()
}

func (h *harness) assertCompleted(t *testing.T, state sessionState, sessionID string) {
	t.Helper()
	if state.status != "completed" {
		t.Fatalf("session %s status = %s, want completed", sessionID, state.status)
	}
	if state.assistantCount != 1 {
		t.Fatalf("session %s has %d assistant messages, want exactly 1", sessionID, state.assistantCount)
	}
	if state.assistantBlocks != 1 {
		t.Fatalf("assistant message has %d blocks, want exactly 1", state.assistantBlocks)
	}
	if state.textContent != realE2EReply {
		t.Fatalf("assistant text = %q, want %q", state.textContent, realE2EReply)
	}
	if state.leaseSessionID != nil || state.leaseExpiresAt != nil {
		t.Fatalf("worktree lease still held: session=%v expires=%v", state.leaseSessionID, state.leaseExpiresAt)
	}
}

func (h *harness) logTail(name string) string {
	path := h.logs[name]
	if path == "" {
		return "(no log)"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "(log read failed: " + err.Error() + ")"
	}
	const maxTail = 8 << 10
	if len(data) > maxTail {
		data = data[len(data)-maxTail:]
	}
	return redact(string(data), h.secretTaint)
}
