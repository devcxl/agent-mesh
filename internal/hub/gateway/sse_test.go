package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func testFlusher(t *testing.T) *Flusher {
	t.Helper()
	f, err := NewFlusher(FlusherConfig{
		PersistFn: func(context.Context, []BlockRecord) error { return nil },
	})
	if err != nil {
		t.Fatalf("new flusher: %v", err)
	}
	return f
}

func testServer(t *testing.T, pool *pgxpool.Pool, auth HTTPScopeAuthenticator) *Server {
	t.Helper()
	s, err := NewServer(ServerConfig{
		Pool:              pool,
		Broker:            NewBroker(BrokerConfig{}),
		Flusher:           testFlusher(t),
		HTTPAuthenticator: auth,
		HeartbeatInterval: time.Hour,
		Now:               func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return s
}

func userScope(userID, workspaceID uuid.UUID) db.Scope {
	return db.Scope{UserID: &userID, WorkspaceID: &workspaceID}
}

func TestCursorEncodeDecodeHelpers(t *testing.T) {
	valid := []struct {
		in   string
		want protocol.Cursor
	}{
		{"1:abc", protocol.Cursor{Seq: 1, ID: "abc"}},
		{"0:snapshot", protocol.Cursor{Seq: 0, ID: "snapshot"}},
		{"  42:id-1  ", protocol.Cursor{Seq: 42, ID: "id-1"}},
		{"7:a:b:c", protocol.Cursor{Seq: 7, ID: "a:b:c"}},
	}
	for _, tc := range valid {
		got, err := protocol.ParseCursor(tc.in)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("parse %q = %+v, want %+v", tc.in, got, tc.want)
		}
		roundTrip, err := protocol.ParseLastEventID(protocol.FormatLastEventID(got))
		if err != nil || roundTrip != got {
			t.Fatalf("round trip %+v: %v %+v", got, err, roundTrip)
		}
	}

	invalid := []string{"", "   ", "abc", ":id", "1:", "-1:id", "1.5:id", "+1:id", "1:a\nb"}
	for _, in := range invalid {
		if _, err := protocol.ParseCursor(in); !errors.Is(err, protocol.ErrInvalidCursor) && !errors.Is(err, protocol.ErrEmptyCursor) {
			t.Fatalf("parse %q error = %v, want cursor error", in, err)
		}
	}
}

func TestSSEEventEnvelopeFormatAndValidate(t *testing.T) {
	ts := time.Date(2026, 5, 6, 7, 8, 9, 10, time.UTC)
	ev := protocol.SSEEvent{
		ID:        protocol.Cursor{Seq: 9, ID: "evt-9"},
		Topic:     "session/s-9",
		Kind:      protocol.SSEKindDelta,
		Timestamp: ts,
		Payload:   json.RawMessage(`{"a":1}`),
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	formatted := ev.FormatSSE()
	if !strings.HasPrefix(formatted, "id: 9:evt-9\n") {
		t.Fatalf("missing id line: %q", formatted)
	}
	if !strings.Contains(formatted, "event: delta\n") {
		t.Fatalf("missing event line: %q", formatted)
	}
	if !strings.Contains(formatted, `data: {"id":"9:evt-9","topic":"session/s-9","kind":"delta","timestamp":"2026-05-06T07:08:09.00000001Z","payload":{"a":1}}`) {
		t.Fatalf("unexpected data line: %q", formatted)
	}
	if !strings.HasSuffix(formatted, "\n\n") {
		t.Fatalf("missing trailing blank line: %q", formatted)
	}

	// Non-JSON payloads are encoded as JSON strings so the SSE data line stays valid JSON.
	raw := protocol.SSEEvent{ID: protocol.Cursor{Seq: 1, ID: "x"}, Topic: "t", Kind: protocol.SSEKindDelta, Payload: json.RawMessage(`not json`)}
	if line := raw.FormatSSE(); !strings.Contains(line, `"payload":"not json"`) {
		t.Fatalf("non-json payload not stringified: %q", line)
	}

	// Header injection is neutralized in both id and event lines.
	inj := protocol.SSEEvent{ID: protocol.Cursor{Seq: 1, ID: "a\nb"}, Topic: "t", Kind: "delta\nx"}
	if got := inj.FormatSSE(); strings.Contains(got, "\na\n") || strings.Contains(got, "delta\nx") {
		t.Fatalf("header injection not sanitized: %q", got)
	}

	bad := []protocol.SSEEvent{
		{Topic: "t", Kind: "bogus", ID: protocol.Cursor{Seq: 1, ID: "x"}},
		{ID: protocol.Cursor{Seq: 1, ID: "x"}, Kind: protocol.SSEKindDelta},
		{Topic: "t", Kind: protocol.SSEKindDelta},
		{Topic: "t", Kind: protocol.SSEKindDelta, ID: protocol.Cursor{Seq: -1, ID: "x"}},
	}
	for i, ev := range bad {
		if err := ev.Validate(); !errors.Is(err, protocol.ErrInvalidSSE) {
			t.Fatalf("bad[%d] error = %v, want ErrInvalidSSE", i, err)
		}
	}
}

func TestSSEHandlersRejectUnauthenticatedAndInvalidRequests(t *testing.T) {
	s := testServer(t, &pgxpool.Pool{}, nil)
	validSession := uuid.NewString()
	validWS := uuid.NewString()

	tests := []struct {
		name    string
		session bool
		method  string
		path    string
		auth    HTTPScopeAuthenticator
		want    int
	}{
		{
			name:    "session unauthenticated",
			session: true,
			method:  http.MethodGet,
			path:    "/v1/streams/sessions/" + validSession,
			want:    http.StatusUnauthorized,
		},
		{
			name:    "session method not allowed checked before auth",
			session: true,
			method:  http.MethodPost,
			path:    "/v1/streams/sessions/" + validSession,
			want:    http.StatusMethodNotAllowed,
		},
		{
			name:    "session invalid id",
			session: true,
			method:  http.MethodGet,
			path:    "/v1/streams/sessions/not-a-uuid",
			auth: func(*http.Request) (db.Scope, error) {
				return userScope(uuid.New(), uuid.New()), nil
			},
			want: http.StatusBadRequest,
		},
		{
			name:    "session invalid last event id",
			session: true,
			method:  http.MethodGet,
			path:    "/v1/streams/sessions/" + validSession + "?last_event_id=garbage",
			auth: func(*http.Request) (db.Scope, error) {
				return userScope(uuid.New(), uuid.New()), nil
			},
			want: http.StatusBadRequest,
		},
		{
			name:   "board unauthenticated",
			method: http.MethodGet,
			path:   "/v1/streams/workspaces/" + validWS + "/board",
			want:   http.StatusUnauthorized,
		},
		{
			name:   "board invalid workspace",
			method: http.MethodGet,
			path:   "/v1/streams/workspaces/not-a-uuid/board",
			auth: func(*http.Request) (db.Scope, error) {
				return userScope(uuid.New(), uuid.New()), nil
			},
			want: http.StatusBadRequest,
		},
		{
			name:   "board workspace mismatch",
			method: http.MethodGet,
			path:   "/v1/streams/workspaces/" + validWS + "/board",
			auth: func(*http.Request) (db.Scope, error) {
				return userScope(uuid.New(), uuid.New()), nil
			},
			want: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := s
			if tc.auth != nil {
				srv = testServer(t, &pgxpool.Pool{}, tc.auth)
			}
			t.Cleanup(func() { srv.Broker().Close() })
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			handler := srv.HandleWorkspaceBoardSSE
			if tc.session {
				handler = srv.HandleSessionSSE
			}
			handler(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
