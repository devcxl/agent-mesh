package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	toolv1connect "github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
)

func TestPublicHubControlAllowlist(t *testing.T) {
	allowed := []string{
		hubv1connect.HubControlServiceSubscribeSessionStreamProcedure,
		hubv1connect.HubControlServiceListMessagesProcedure,
		hubv1connect.HubControlServiceListSessionsProcedure,
		hubv1connect.HubControlServiceAppendUserMessageProcedure,
		hubv1connect.HubControlServiceCloseSessionProcedure,
	}
	for _, path := range allowed {
		if !isPublicAllowedHubControlProcedure(path) {
			t.Fatalf("%s should be allowed on the public plane", path)
		}
	}
	blocked := []string{
		hubv1connect.HubControlServicePushMessageBlocksProcedure,
		hubv1connect.HubControlServiceSessionFinishProcedure,
		hubv1connect.HubControlServiceSessionTurnEndProcedure,
		hubv1connect.HubControlServiceWaitForTurnProcedure,
		hubv1connect.HubControlServiceWaitForWorkProcedure,
	}
	for _, path := range blocked {
		if isPublicAllowedHubControlProcedure(path) {
			t.Fatalf("%s must stay internal-only", path)
		}
	}
}

func TestGuardPublicBuiltinToolAllowsOnlyCatalog(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	guarded := guardPublicBuiltinTool(next)

	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, toolv1connect.BuiltinToolServiceListBuiltinCatalogProcedure, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ListBuiltinCatalog status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, toolv1connect.BuiltinToolServiceExecuteBuiltinProcedure, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ExecuteBuiltin status = %d, want 403", rec.Code)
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

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServiceListSessionsProcedure, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ListSessions status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServiceAppendUserMessageProcedure, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("AppendUserMessage status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServiceWaitForTurnProcedure, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("WaitForTurn status = %d, want 403", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, hubv1connect.HubControlServiceWaitForWorkProcedure, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("WaitForWork status = %d, want 403", rec.Code)
	}
}

func TestExtractClientIPUsesRightmostUntrustedHop(t *testing.T) {
	mustPrefixes := func(raw ...string) []netip.Prefix { return parseTrustedProxyPrefixes(raw) }

	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		xrealip    string
		trustProxy bool
		trusted    []netip.Prefix
		want       string
	}{
		{
			name:       "leftmost XFF is client-controlled and ignored",
			remoteAddr: "10.0.0.1:4242",
			xff:        "1.2.3.4, 198.51.100.7",
			trustProxy: true,
			want:       "198.51.100.7",
		},
		{
			name:       "skips trusted proxies right-to-left",
			remoteAddr: "10.0.0.2:4242",
			xff:        "203.0.113.9, 10.0.0.5, 10.0.0.6",
			trustProxy: true,
			trusted:    mustPrefixes("10.0.0.0/8"),
			want:       "203.0.113.9",
		},
		{
			name:       "all hops trusted falls back to peer",
			remoteAddr: "10.0.0.2:4242",
			xff:        "10.0.0.5, 10.0.0.6",
			trustProxy: true,
			trusted:    mustPrefixes("10.0.0.0/8"),
			want:       "10.0.0.2",
		},
		{
			name:       "ignores malformed hops",
			remoteAddr: "10.0.0.2:4242",
			xff:        "198.51.100.7, not-an-ip",
			trustProxy: true,
			want:       "198.51.100.7",
		},
		{
			name:       "X-Real-IP used when XFF absent",
			remoteAddr: "10.0.0.2:4242",
			xrealip:    "198.51.100.8",
			trustProxy: true,
			want:       "198.51.100.8",
		},
		{
			name:       "trust disabled ignores headers",
			remoteAddr: "10.0.0.2:4242",
			xff:        "1.2.3.4",
			xrealip:    "1.2.3.5",
			trustProxy: false,
			want:       "10.0.0.2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xrealip != "" {
				r.Header.Set("X-Real-IP", tc.xrealip)
			}
			if got := extractClientIP(r, tc.trustProxy, tc.trusted); got != tc.want {
				t.Fatalf("extractClientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDualPlaneConfigParsesTrustedProxyCIDRs(t *testing.T) {
	cfg := DualPlaneConfig{TrustedProxyCIDRs: []string{"10.0.0.0/8", " 192.168.1.5 ", "", "bogus"}}.withDefaults()
	if len(cfg.trustedProxyPrefixes) != 2 {
		t.Fatalf("parsed prefixes = %v, want 2", cfg.trustedProxyPrefixes)
	}
	if cfg.trustedProxyPrefixes[1] != netip.MustParsePrefix("192.168.1.5/32") {
		t.Fatalf("bare IP prefix = %v", cfg.trustedProxyPrefixes[1])
	}
}

type readinessFunc func(context.Context) error

func (f readinessFunc) Check(ctx context.Context) error { return f(ctx) }

func newReadinessTestServer(t *testing.T, checker ReadinessChecker, timeout time.Duration) *DualPlaneServer {
	t.Helper()
	srv, err := NewDualPlaneServer(DualPlaneConfig{
		AllowInsecurePublicHTTP: true,
		ReadinessTimeout:        timeout,
	}, ServerDeps{Readiness: checker})
	if err != nil {
		t.Fatalf("NewDualPlaneServer: %v", err)
	}
	return srv
}

func TestReadyzReportsReadyOnBothPlanes(t *testing.T) {
	srv := newReadinessTestServer(t, readinessFunc(func(context.Context) error { return nil }), 50*time.Millisecond)
	for name, handler := range map[string]http.Handler{
		"internal": srv.InternalHandler(),
		"public":   srv.PublicHandler(),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /readyz status = %d, want 200", name, rec.Code)
		}
		var body struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s decode readyz body: %v", name, err)
		}
		if body.Status != "ok" {
			t.Fatalf("%s readyz status = %q, want ok", name, body.Status)
		}
	}
}

func TestReadyzReportsUnreadyComponent(t *testing.T) {
	srv := newReadinessTestServer(t, readinessFunc(func(context.Context) error {
		return errors.New("dial tcp: connection refused")
	}), 50*time.Millisecond)

	for name, handler := range map[string]http.Handler{
		"internal": srv.InternalHandler(),
		"public":   srv.PublicHandler(),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s /readyz status = %d, want 503", name, rec.Code)
		}
		var body struct {
			Status     string            `json:"status"`
			Components map[string]string `json:"components"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s decode readyz body: %v", name, err)
		}
		if body.Status != "unready" || body.Components["database"] != "unavailable" {
			t.Fatalf("%s readyz body = %+v", name, body)
		}
		if strings.Contains(rec.Body.String(), "connection refused") {
			t.Fatalf("%s /readyz leaked the underlying DB error: %s", name, rec.Body.String())
		}
	}
}

func TestReadyzHonoursShortTimeout(t *testing.T) {
	blocked := readinessFunc(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	srv := newReadinessTestServer(t, blocked, 20*time.Millisecond)
	start := time.Now()
	rec := httptest.NewRecorder()
	srv.InternalHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("timed-out /readyz status = %d, want 503", rec.Code)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("/readyz took %s, want a bounded sub-second probe", elapsed)
	}
}

func TestHealthzDoesNotDependOnReadiness(t *testing.T) {
	srv := newReadinessTestServer(t, readinessFunc(func(context.Context) error {
		return errors.New("database down")
	}), 50*time.Millisecond)
	for name, handler := range map[string]http.Handler{
		"internal": srv.InternalHandler(),
		"public":   srv.PublicHandler(),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /healthz status = %d, want 200 even when readiness fails", name, rec.Code)
		}
	}
}

func TestReadyzWithoutCheckerIsUnready(t *testing.T) {
	srv := newReadinessTestServer(t, nil, 50*time.Millisecond)
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz without checker status = %d, want 503", rec.Code)
	}
}
