package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesShellAndSPAFallback(t *testing.T) {
	h := Handler()

	cases := []struct {
		path        string
		wantStatus  int
		wantContain string
		wantAbsent  string
	}{
		{"/", http.StatusOK, "<title>Agent Mesh", ""},
		{"/workspace/00000000-0000-4000-8000-000000000001/task/00000000-0000-4000-8000-000000000002", http.StatusOK, "<title>Agent Mesh", ""},
		{"/styles.css", http.StatusOK, ":root", ""},
		{"/app.js", http.StatusOK, "import", ""},
		{"/embed.go", http.StatusOK, "<title>Agent Mesh", "package web"},
		{"/manifest.webmanifest", http.StatusOK, "start_url", ""},
		{"/sw.js", http.StatusOK, "agentmesh-shell", ""},
		{"/i18n/index.js", http.StatusOK, "resolveLocale", ""},
		{"/i18n/en.js", http.StatusOK, "export default", ""},
		{"/i18n/zh-CN.js", http.StatusOK, "export default", ""},
		// Test and packaging sources under i18n/ must never be reachable.
		{"/i18n/catalog_test.mjs", http.StatusOK, "<title>Agent Mesh", "node --test"},
		{"/i18n/package.json", http.StatusOK, "<title>Agent Mesh", "agent-mesh-web-i18n"},
		// Self-hosted type and its OFL license are public assets, not SPA routes.
		{"/fonts/archivo-latin-var.woff2", http.StatusOK, "wOF2", ""},
		{"/fonts/ibm-plex-mono-latin-400.woff2", http.StatusOK, "wOF2", ""},
		{"/fonts/OFL-Archivo.txt", http.StatusOK, "SIL OPEN FONT LICENSE", ""},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d", tc.path, rec.Code, tc.wantStatus)
		}
		if !strings.Contains(rec.Body.String(), tc.wantContain) {
			t.Fatalf("%s: body missing %q", tc.path, tc.wantContain)
		}
		if tc.wantAbsent != "" && strings.Contains(rec.Body.String(), tc.wantAbsent) {
			t.Fatalf("%s: body unexpectedly contains %q", tc.path, tc.wantAbsent)
		}
	}
}

func TestWithVAPIDPublicKeyOverlaysConfig(t *testing.T) {
	underlying := WithVAPIDPublicKey(Assets, "BH_test_key")
	raw, err := fs.ReadFile(underlying, "config.json")
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(raw), `"vapidPublicKey": "BH_test_key"`) {
		t.Fatalf("config.json missing runtime key: %s", raw)
	}

	static, err := fs.ReadFile(Assets, "config.json")
	if err != nil {
		t.Fatalf("read static config: %v", err)
	}
	if strings.Contains(string(static), "BH_test_key") {
		t.Fatalf("static embedded config must stay untouched: %s", static)
	}
	if WithVAPIDPublicKey(Assets, "  ") != fs.FS(Assets) {
		t.Fatal("an empty key must return the static fallback FS")
	}
}

func TestHandlerRejectsNonGet(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}
