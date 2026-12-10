package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
)

// TestPushMessageBlocksTerminalRepublishIntegration pins the P1 recovery
// contract after #83: a final block that was committed but never broadcast
// (Hub crashed between commit and publish) is re-published by an idempotent
// retry, the retry stays deduplicated in the response, the block is persisted
// exactly once, and the Flusher evicts the terminal message from memory.
func TestPushMessageBlocksTerminalRepublishIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)

	auth := func(*http.Request) (db.Scope, error) {
		return userScope(f.userID, f.workspace), nil
	}
	s, err := NewServer(ServerConfig{
		Pool:              appPool,
		Broker:            NewBroker(BrokerConfig{}),
		Flusher:           testFlusher(t),
		ScopeExtractor:    func(context.Context) (db.Scope, bool) { return userScope(f.userID, f.workspace), true },
		HTTPAuthenticator: auth,
		HeartbeatInterval: time.Hour,
		Now:               func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { s.Broker().Close() })

	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(s))
	mux.HandleFunc("GET /v1/streams/sessions/{session_id}", s.HandleSessionSSE)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+"/v1/streams/sessions/"+f.sessionID.String(), nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET session stream: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	reader := newSSEReader(resp.Body)
	if snapshot := reader.next(t); snapshot == "" {
		t.Fatal("missing initial snapshot")
	}

	client := hubv1connect.NewHubControlServiceClient(ts.Client(), ts.URL)
	messageID := uuid.New()
	reqMsg := &hubv1.PushMessageBlocksRequest{
		SessionId:      f.sessionID.String(),
		IdempotencyKey: "terminal-republish",
		FencingToken:   5,
		Blocks: []*hubv1.MessageBlockInput{{
			MessageId:       messageID.String(),
			SeqIndex:        0,
			BlockType:       hubv1.BlockType_BLOCK_TYPE_TEXT,
			Content:         "final answer",
			IsFinal:         true,
			MessageRole:     hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			ParentMessageId: f.m4.String(),
			MessageStatus:   hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED,
		}},
	}

	first, err := client.PushMessageBlocks(ctx, connect.NewRequest(reqMsg))
	if err != nil {
		t.Fatalf("first push: %v", err)
	}
	if first.Msg.GetDeduplicated() || first.Msg.GetAcceptedCount() != 1 {
		t.Fatalf("first push response = %+v, want fresh acceptance", first.Msg)
	}
	assertFinalDelta(t, reader.next(t), messageID)

	// Simulate a retry after the transaction committed but before the broadcast
	// reached clients: the same key must re-publish the terminal block.
	retry, err := client.PushMessageBlocks(ctx, connect.NewRequest(reqMsg))
	if err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if !retry.Msg.GetDeduplicated() {
		t.Fatalf("retry response = %+v, want deduplicated", retry.Msg)
	}
	assertFinalDelta(t, reader.next(t), messageID)

	var blockRows int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM message_blocks WHERE message_id = $1`, messageID).Scan(&blockRows)
	}); err != nil {
		t.Fatalf("count message blocks: %v", err)
	}
	if blockRows != 1 {
		t.Fatalf("message blocks = %d, want exactly 1 after retry", blockRows)
	}
	if blocks := s.Flusher().Assembler().MessageBlocks(messageID); len(blocks) != 0 {
		t.Fatalf("flusher still tracks %d block(s) for terminal message", len(blocks))
	}
	if dirty := s.Flusher().Assembler().DirtyCount(); dirty != 0 {
		t.Fatalf("flusher dirty blocks = %d after terminal flush, want 0", dirty)
	}
}

func assertFinalDelta(t *testing.T, data string, messageID uuid.UUID) {
	t.Helper()
	var envelope struct {
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		t.Fatalf("decode SSE envelope %q: %v", data, err)
	}
	if envelope.Kind != "delta" {
		t.Fatalf("SSE kind = %q, want delta", envelope.Kind)
	}
	var delta struct {
		MessageID string `json:"message_id"`
		Delta     string `json:"content_delta"`
		IsFinal   bool   `json:"is_final"`
	}
	if err := json.Unmarshal(envelope.Payload, &delta); err != nil {
		t.Fatalf("decode block delta: %v", err)
	}
	if delta.MessageID != messageID.String() || !delta.IsFinal || delta.Delta != "final answer" {
		t.Fatalf("terminal delta = %+v, want final answer for %s", delta, messageID)
	}
}
