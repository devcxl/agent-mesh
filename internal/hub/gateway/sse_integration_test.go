package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

type gatewayFixture struct {
	userID    uuid.UUID
	wsID      uuid.UUID
	provider  uuid.UUID
	modelID   uuid.UUID
	agentID   uuid.UUID
	sessionID uuid.UUID
	boardID   uuid.UUID
}

func seedGatewayFixture(t *testing.T, sysPool *pgxpool.Pool) gatewayFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	f := gatewayFixture{
		userID: uuid.New(), wsID: uuid.New(), provider: uuid.New(),
		modelID: uuid.New(), agentID: uuid.New(), sessionID: uuid.New(), boardID: uuid.New(),
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name, system_role)
			VALUES ($1, $2, 'Gateway Owner', 'owner')`, f.userID, "gateway-"+f.userID.String()+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name) VALUES ($1, 'gateway-ws')`, f.wsID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, 'owner')`, f.wsID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO model_providers (id, name, provider_type, base_url)
			VALUES ($1, $2, 'openai_compatible', 'https://example.invalid')`,
			f.provider, "gateway-prov-"+f.provider.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			VALUES ($1, $2, 'gateway-model', 'Gateway Model', 8192, 2048)`, f.modelID, f.provider); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agents (id, workspace_id, name, model_id, is_default)
			VALUES ($1, $2, 'gateway-agent', $3, true)`, f.agentID, f.wsID, f.modelID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, workspace_id, agent_id, max_budget_usd, status)
			VALUES ($1, $2, $3, 5.000000, 'active')`, f.sessionID, f.wsID, f.agentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_boards (id, workspace_id, name)
			VALUES ($1, $2, 'Gateway Board')`, f.boardID, f.wsID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed gateway fixture: %v", err)
	}

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.wsID)
			_, _ = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, f.agentID)
			_, _ = tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, f.modelID)
			_, _ = tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, f.provider)
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, f.userID)
			return nil
		})
	})
	return f
}

// sseReader keeps one buffered scanner per stream so sequential reads do not lose
// lines that the scanner prefetched.
type sseReader struct {
	scanner *bufio.Scanner
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{scanner: bufio.NewScanner(r)}
}

func (r *sseReader) next(t *testing.T) string {
	t.Helper()
	result := make(chan string, 1)
	go func() {
		for r.scanner.Scan() {
			line := r.scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				result <- strings.TrimPrefix(line, "data: ")
				return
			}
		}
		result <- ""
	}()
	select {
	case data := <-result:
		if data == "" {
			t.Fatal("no SSE data line received")
		}
		return data
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE data line")
		return ""
	}
}

func TestSessionSSEIntegrationSnapshotAndReplay(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixture(t, sysPool)

	s := testServer(t, appPool, func(*http.Request) (db.Scope, error) {
		return userScope(f.userID, f.wsID), nil
	})
	t.Cleanup(func() { s.Broker().Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/streams/sessions/{session_id}", s.HandleSessionSSE)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/v1/streams/sessions/"+f.sessionID.String(), nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET snapshot stream: %v", err)
	}
	snapshotData := newSSEReader(resp.Body).next(t)
	var snapshotEnvelope struct {
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal([]byte(snapshotData), &snapshotEnvelope); err != nil {
		t.Fatalf("decode snapshot envelope %q: %v", snapshotData, err)
	}
	if snapshotEnvelope.Kind != "snapshot" {
		t.Fatalf("first kind = %q, want snapshot", snapshotEnvelope.Kind)
	}
	var snapshot struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(snapshotEnvelope.Payload, &snapshot); err != nil {
		t.Fatalf("decode snapshot payload: %v", err)
	}
	if snapshot.SessionID != f.sessionID.String() {
		t.Fatalf("snapshot session_id = %q, want %q", snapshot.SessionID, f.sessionID)
	}
	resp.Body.Close()

	// Publish two deltas, then resume from a cursor before both events.
	for i := 0; i < 2; i++ {
		if _, err := s.Broker().PublishSessionDelta(f.sessionID.String(), &hubv1.BlockDeltaEvent{
			MessageId:    fmt.Sprintf("msg-%d", i),
			SeqIndex:     int32(i),
			BlockType:    hubv1.BlockType_BLOCK_TYPE_TEXT,
			ContentDelta: fmt.Sprintf("chunk-%d", i),
			IsFinal:      i == 1,
		}); err != nil {
			t.Fatalf("publish delta %d: %v", i, err)
		}
	}

	replayReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/v1/streams/sessions/"+f.sessionID.String()+"?last_event_id=0:seed", nil)
	if err != nil {
		t.Fatalf("new replay request: %v", err)
	}
	replayResp, err := srv.Client().Do(replayReq)
	if err != nil {
		t.Fatalf("GET replay stream: %v", err)
	}
	defer replayResp.Body.Close()

	replayReader := newSSEReader(replayResp.Body)
	for i := 0; i < 2; i++ {
		data := replayReader.next(t)
		var envelope struct {
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			t.Fatalf("decode replay event %d %q: %v", i, data, err)
		}
		if envelope.Kind != "delta" {
			t.Fatalf("replay[%d] kind = %q, want delta", i, envelope.Kind)
		}
		var block struct {
			MessageID string `json:"message_id"`
			Delta     string `json:"content_delta"`
		}
		if err := json.Unmarshal(envelope.Payload, &block); err != nil {
			t.Fatalf("decode block delta: %v", err)
		}
		if block.MessageID != fmt.Sprintf("msg-%d", i) || block.Delta != fmt.Sprintf("chunk-%d", i) {
			t.Fatalf("replay[%d] block = %+v", i, block)
		}
	}
}

func TestWorkspaceBoardSSEIntegrationReplay(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixture(t, sysPool)

	s := testServer(t, appPool, func(*http.Request) (db.Scope, error) {
		return userScope(f.userID, f.wsID), nil
	})
	t.Cleanup(func() { s.Broker().Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/streams/workspaces/{workspace_id}/board", s.HandleWorkspaceBoardSSE)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if _, err := s.Broker().PublishWorkspaceBoardEvent(f.wsID.String(), "task_moved",
		json.RawMessage(`{"task_id":"`+f.sessionID.String()+`","position":"1500.0000000000"}`)); err != nil {
		t.Fatalf("publish board event: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/v1/streams/workspaces/"+f.wsID.String()+"/board?last_event_id=0:seed", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET board stream: %v", err)
	}
	defer resp.Body.Close()

	data := newSSEReader(resp.Body).next(t)
	var envelope struct {
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		t.Fatalf("decode board envelope %q: %v", data, err)
	}
	if envelope.Kind != "delta" {
		t.Fatalf("board kind = %q, want delta", envelope.Kind)
	}
	var board struct {
		Type string `json:"type"`
		Data struct {
			TaskID   string `json:"task_id"`
			Position string `json:"position"`
		} `json:"data"`
	}
	if err := json.Unmarshal(envelope.Payload, &board); err != nil {
		t.Fatalf("decode board payload: %v", err)
	}
	if board.Type != "task_moved" || board.Data.TaskID != f.sessionID.String() || board.Data.Position != "1500.0000000000" {
		t.Fatalf("unexpected board payload %+v", board)
	}
}

func TestSessionSSESnapshotBlocksCarryFinalStatusIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixtures(t, sysPool)

	s := testServer(t, appPool, func(*http.Request) (db.Scope, error) {
		return userScope(f.userID, f.workspace), nil
	})
	t.Cleanup(func() { s.Broker().Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/streams/sessions/{session_id}", s.HandleSessionSSE)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/v1/streams/sessions/"+f.sessionID.String(), nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET snapshot stream: %v", err)
	}
	defer resp.Body.Close()

	data := newSSEReader(resp.Body).next(t)
	var envelope struct {
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		t.Fatalf("decode snapshot envelope: %v", err)
	}
	var snap hubv1.SessionSnapshot
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(envelope.Payload, &snap); err != nil {
		t.Fatalf("decode snapshot payload: %v", err)
	}
	if len(snap.GetMessages()) == 0 {
		t.Fatal("snapshot has no active-branch messages")
	}
	blocks := 0
	for _, msg := range snap.GetMessages() {
		for _, block := range msg.GetBlocks() {
			blocks++
			if !block.GetIsFinal() {
				t.Fatalf("block %s in message %s is not final", block.GetId(), msg.GetId())
			}
			if block.GetStatus() != hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED {
				t.Fatalf("block %s status = %v, want COMPLETED", block.GetId(), block.GetStatus())
			}
		}
	}
	if blocks == 0 {
		t.Fatal("snapshot messages carry no blocks")
	}
}

func seedDeviceWorkspaceGrant(t *testing.T, sysPool *pgxpool.Pool, wsID uuid.UUID) uuid.UUID {
	t.Helper()
	deviceID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, status)
			VALUES ($1, $2, 'SSE Integration Device', 'desktop', 'worker_node', 'online')`,
			deviceID, "sse-int-"+deviceID.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode)
			VALUES ($1, $2, 'read_only')`, deviceID, wsID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed device workspace grant: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, deviceID)
			return nil
		})
	})
	return deviceID
}

func TestSessionSSEDeviceScopeIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedGatewayFixture(t, sysPool)
	deviceID := seedDeviceWorkspaceGrant(t, sysPool, f.wsID)

	newServer := func(scope db.Scope) *Server {
		s := testServer(t, appPool, func(*http.Request) (db.Scope, error) { return scope, nil })
		t.Cleanup(func() { s.Broker().Close() })
		return s
	}
	get := func(t *testing.T, s *Server) *http.Response {
		t.Helper()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/streams/sessions/{session_id}", s.HandleSessionSSE)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		resp, err := srv.Client().Get(srv.URL + "/v1/streams/sessions/" + f.sessionID.String())
		if err != nil {
			t.Fatalf("GET session stream: %v", err)
		}
		return resp
	}
	devScope := db.Scope{DeviceID: &deviceID}

	resp := get(t, newServer(devScope))
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("device session SSE status = %d, want 200", resp.StatusCode)
	}
	if data := newSSEReader(resp.Body).next(t); !strings.Contains(data, f.sessionID.String()) {
		resp.Body.Close()
		t.Fatalf("device snapshot = %q, want session %s", data, f.sessionID)
	}
	resp.Body.Close()

	// A device scope pinned to a different workspace must be rejected even
	// though the device holds a grant for the session's workspace.
	otherWS := uuid.New()
	resp = get(t, newServer(db.Scope{DeviceID: &deviceID, WorkspaceID: &otherWS}))
	if resp.StatusCode != http.StatusForbidden {
		resp.Body.Close()
		t.Fatalf("mismatched device workspace status = %d, want 403", resp.StatusCode)
	}
	resp.Body.Close()

	// Removing the grant denies the session read.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`, deviceID, f.wsID)
		return err
	}); err != nil {
		t.Fatalf("delete device grant: %v", err)
	}
	resp = get(t, newServer(devScope))
	if resp.StatusCode != http.StatusForbidden {
		resp.Body.Close()
		t.Fatalf("ungranted device session SSE status = %d, want 403", resp.StatusCode)
	}
	resp.Body.Close()
}
