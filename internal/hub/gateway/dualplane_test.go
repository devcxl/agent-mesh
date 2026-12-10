package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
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
