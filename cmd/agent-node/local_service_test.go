package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func statusSnapshotForTest(now time.Time) StatusSnapshot {
	return StatusSnapshot{
		NodeID:          "node-1",
		Version:         "1.2.3",
		Protocol:        "v1",
		ProtocolVersion: "v1",
		SessionID:       "session-1",
		WorktreeID:      "worktree-1",
		WorkspaceID:     "workspace-1",
		LeaseOwnerID:    "owner-1",
		LeaseSessionID:  "session-1",
		FencingToken:    7,
		State:           "running",
		StartedAt:       now.Add(-90 * time.Second),
	}
}

func newStatusTestService(t *testing.T) (*localService, *statusStore) {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	store := newStatusStore(statusSnapshotForTest(now), func() time.Time { return now })
	service := newLocalService(nil, "test-token", store)
	t.Cleanup(func() { _ = service.srv.Close() })
	return service, store
}

func getStatus(t *testing.T, service *localService, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthzIsUnauthenticatedAndMinimal(t *testing.T) {
	service, _ := newStatusTestService(t)
	rec := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if len(got) != 1 || got["status"] != "ok" {
		t.Fatalf("healthz body = %v, want only status=ok", got)
	}

	post := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", post.Code)
	}
}

func TestStatusRequiresToken(t *testing.T) {
	service, _ := newStatusTestService(t)
	if rec := getStatus(t, service, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", rec.Code)
	}
	if rec := getStatus(t, service, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status with wrong token = %d, want 401", rec.Code)
	}
}

func TestStatusReportsSupervisionFields(t *testing.T) {
	service, store := newStatusTestService(t)
	rec := getStatus(t, service, "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got StatusSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.Version != "1.2.3" || got.NodeID != "node-1" {
		t.Fatalf("identity fields = %+v", got)
	}
	if got.Protocol != "v1" || got.ProtocolVersion != "v1" {
		t.Fatalf("protocol fields = %+v", got)
	}
	if got.LeaseSessionID != "session-1" || got.FencingToken != 7 {
		t.Fatalf("lease fields = %+v", got)
	}
	if got.UptimeSeconds != 90 {
		t.Fatalf("uptime_seconds = %d, want 90", got.UptimeSeconds)
	}
	if got.WGHandshakeAt != "" {
		t.Fatalf("wg_handshake_at = %q, want empty while unknown", got.WGHandshakeAt)
	}

	// The JSON must omit wg_handshake_at entirely while it is unknown.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, present := raw["wg_handshake_at"]; present {
		t.Fatalf("wg_handshake_at should be omitted when unknown: %s", rec.Body.String())
	}

	handshake := time.Unix(1_700_000_050, 0).UTC()
	store.SetWGHandshakeAt(handshake)
	rec = getStatus(t, service, "test-token")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.WGHandshakeAt != handshake.Format(time.RFC3339) {
		t.Fatalf("wg_handshake_at = %q, want %q", got.WGHandshakeAt, handshake.Format(time.RFC3339))
	}
}

func TestStatusUptimeNeverNegative(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	store := newStatusStore(StatusSnapshot{State: "idle", StartedAt: now.Add(time.Minute)}, func() time.Time { return now })
	if up := store.Snapshot().UptimeSeconds; up != 0 {
		t.Fatalf("uptime_seconds = %d, want clamped 0", up)
	}
}

func TestSetStateAndFencingAreVisible(t *testing.T) {
	_, store := newStatusTestService(t)
	store.SetState("failed", os.ErrDeadlineExceeded)
	store.SetFencing(11)
	snap := store.Snapshot()
	if snap.State != "failed" || snap.LastError == "" || snap.FencingToken != 11 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestWriteTokenFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "local-service.token")
	if err := writeTokenFile(path, "secret"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("token file mode = %o, want 600", mode)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("state dir mode = %o, want 700", mode)
	}
}
