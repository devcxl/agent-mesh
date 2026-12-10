package hubclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestStreamBoardResumesWithLastEventID(t *testing.T) {
	var requests atomic.Int32
	var secondLastID string
	boardSnapshot := `{"workspace_id":"ws-1","board_id":"b1","board_name":"Board","columns":[{"id":"c1","name":"Ready"}],"tasks":[{"id":"t1","column_id":"c1","title":"Fix"}]}`

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/streams/workspaces/ws-1/board", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer access-1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		switch requests.Add(1) {
		case 1:
			resp := &taskv1.SubscribeBoardEventsResponse{
				EventId:     "1:a",
				WorkspaceId: "ws-1",
				Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
					TaskUpserted: &taskv1.TaskUpsertedEvent{Task: &taskv1.Task{Id: "t1", ColumnId: "c1", Title: "Fix"}},
				},
			}
			raw, err := protojson.Marshal(resp)
			if err != nil {
				t.Error(err)
				return
			}
			writeSSE(w, protocol.SSEEvent{
				ID:        protocol.Cursor{Seq: 1, ID: "a"},
				Topic:     "workspace/ws-1/board",
				Kind:      protocol.SSEKindDelta,
				Timestamp: time.Now(),
				Payload:   raw,
			})
			// Return: the client reconnects.
		case 2:
			secondLastID = r.Header.Get("Last-Event-ID")
			writeSSE(w, protocol.SSEEvent{
				ID:        protocol.Cursor{Seq: 2, ID: "b"},
				Topic:     "workspace/ws-1/board",
				Kind:      protocol.SSEKindSnapshot,
				Timestamp: time.Now(),
				Payload:   []byte(boardSnapshot),
			})
			<-r.Context().Done()
		default:
			t.Errorf("unexpected extra connection")
			http.Error(w, "too many", http.StatusInternalServerError)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}

	var snapshot BoardSnapshot
	var deltaTask string
	err = c.StreamBoard(ctx, "ws-1", "", StreamConfig{ReconnectInitial: 10 * time.Millisecond}, BoardHandlers{
		OnSnapshot: func(s BoardSnapshot) {
			snapshot = s
			cancel()
		},
		OnEvent: func(e BoardEvent) {
			if e.Task != nil {
				deltaTask = e.Task.GetId()
			}
		},
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error: %v", err)
	}
	if deltaTask != "t1" {
		t.Fatalf("delta task = %q", deltaTask)
	}
	if secondLastID != "1:a" {
		t.Fatalf("Last-Event-ID on reconnect = %q, want 1:a", secondLastID)
	}
	if snapshot.BoardName != "Board" || len(snapshot.Tasks) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestStreamSessionSnapshotAndDelta(t *testing.T) {
	var gotCursor atomic.Value
	payload, err := protojson.Marshal(&hubv1.SessionSnapshot{
		SessionId:   "s1",
		WorkspaceId: "ws-1",
		Messages: []*hubv1.SessionMessage{{
			Id:   "m1",
			Role: hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT,
			Blocks: []*hubv1.MessageBlock{{
				Id:        "b1",
				SeqIndex:  0,
				BlockType: hubv1.BlockType_BLOCK_TYPE_TEXT,
				Content:   "hello",
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/streams/sessions/s1", func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, protocol.SSEEvent{
			ID:        protocol.Cursor{Seq: 1, ID: "snap"},
			Topic:     "session/s1",
			Kind:      protocol.SSEKindSnapshot,
			Timestamp: time.Now(),
			Payload:   payload,
		})
		writeSSE(w, protocol.SSEEvent{
			ID:        protocol.Cursor{Seq: 2, ID: "d1"},
			Topic:     "session/s1",
			Kind:      protocol.SSEKindDelta,
			Timestamp: time.Now(),
			Payload:   []byte(`{"type":"status_changed","previous_status":"running","new_status":"completed"}`),
		})
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}
	var snap SessionSnapshot
	var status SessionStatusEvent
	err = c.StreamSession(ctx, "s1", "", StreamConfig{ReconnectInitial: 10 * time.Millisecond}, SessionHandlers{
		OnSnapshot: func(s SessionSnapshot) { snap = s },
		OnStatus: func(s SessionStatusEvent) {
			status = s
			cancel()
		},
		OnCursor: func(id string) { gotCursor.Store(id) },
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error: %v", err)
	}
	if snap.SessionID != "s1" || len(snap.Messages) != 1 || len(snap.Messages[0].Blocks) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.Messages[0].Blocks[0].Content != "hello" {
		t.Fatalf("block content = %+v", snap.Messages[0].Blocks[0])
	}
	if status.NewStatus != "completed" {
		t.Fatalf("status = %+v", status)
	}
	if got, _ := gotCursor.Load().(string); got != "2:d1" {
		t.Fatalf("last cursor = %q", got)
	}
}

func writeSSE(w http.ResponseWriter, ev protocol.SSEEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprint(w, ev.FormatSSE())
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestStreamStopsOnPermanentForbidden(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/streams/sessions/s1", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}

	err = c.StreamSession(ctx, "s1", "", StreamConfig{ReconnectInitial: 5 * time.Millisecond}, SessionHandlers{})
	if !errors.Is(err, errPermanentStream) {
		t.Fatalf("expected permanent stream error, got %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("403 must not be retried, got %d requests", got)
	}
}

func TestStreamIgnoresClientTotalTimeout(t *testing.T) {
	snapshot, err := protojson.Marshal(&hubv1.SessionSnapshot{SessionId: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/streams/sessions/s1", func(w http.ResponseWriter, r *http.Request) {
		writeSSE(w, protocol.SSEEvent{
			ID:        protocol.Cursor{Seq: 1, ID: "hb"},
			Topic:     "session/s1",
			Kind:      protocol.SSEKindHeartbeat,
			Timestamp: time.Now(),
			Payload:   []byte(`{}`),
		})
		// Sleep well past the unary client timeout before the real event.
		time.Sleep(150 * time.Millisecond)
		writeSSE(w, protocol.SSEEvent{
			ID:        protocol.Cursor{Seq: 2, ID: "snap"},
			Topic:     "session/s1",
			Kind:      protocol.SSEKindSnapshot,
			Timestamp: time.Now(),
			Payload:   snapshot,
		})
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(Config{
		BaseURL:    srv.URL,
		HTTPClient: &http.Client{Timeout: 40 * time.Millisecond},
		Store:      &MemoryTokenStore{},
		DeviceID:   "dev",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.SaveTokens(ctx, Tokens{AccessToken: "access-1"}); err != nil {
		t.Fatal(err)
	}

	got := make(chan struct{})
	err = c.StreamSession(ctx, "s1", "", StreamConfig{ReconnectInitial: 5 * time.Millisecond}, SessionHandlers{
		OnSnapshot: func(SessionSnapshot) {
			close(got)
			cancel()
		},
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error: %v", err)
	}
	select {
	case <-got:
	default:
		t.Fatal("snapshot after the unary timeout was never delivered")
	}
}
