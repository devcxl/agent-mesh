package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

func TestPublicHubControlAllowlist(t *testing.T) {
	allowed := []string{
		hubv1connect.HubControlServiceSubscribeSessionStreamProcedure,
		hubv1connect.HubControlServiceListMessagesProcedure,
	}
	for _, path := range allowed {
		if !isPublicAllowedHubControlProcedure(path) {
			t.Fatalf("%s should be allowed on the public plane", path)
		}
	}
	blocked := []string{
		hubv1connect.HubControlServicePushMessageBlocksProcedure,
		hubv1connect.HubControlServiceSessionFinishProcedure,
	}
	for _, path := range blocked {
		if isPublicAllowedHubControlProcedure(path) {
			t.Fatalf("%s must stay internal-only", path)
		}
	}
}

func TestGuardPublicHubControlRejectsInternalRPCs(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	guarded := guardPublicHubControl(next)

	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServicePushMessageBlocksProcedure, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("internal RPC status = %d, want 403", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServiceListMessagesProcedure, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ListMessages status = %d, want 200", rec.Code)
	}
}
