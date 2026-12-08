package web

import (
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

func TestHandlerRejectsNonGet(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}
