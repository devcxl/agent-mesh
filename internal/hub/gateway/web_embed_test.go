package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestNewWebHandlerSetsSecurityAndCacheHeaders(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<title>Agent Mesh</title>")},
		"sw.js":      &fstest.MapFile{Data: []byte("self.addEventListener('install',()=>{})")},
		"app.js":     &fstest.MapFile{Data: []byte("export {};")},
	}
	handler := NewWebHandler(fsys)

	cases := []struct {
		path        string
		wantNoCache bool
	}{
		{"/", true},
		{"/deep/link/route", true},
		{"/sw.js", true},
		{"/app.js", false},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", tc.path, rec.Code)
		}
		h := rec.Header()
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing nosniff", tc.path)
		}
		if h.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s: missing X-Frame-Options", tc.path)
		}
		if h.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s: missing Referrer-Policy", tc.path)
		}
		if !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Fatalf("%s: missing CSP", tc.path)
		}
		if tc.wantNoCache && h.Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s: Cache-Control = %q, want no-cache", tc.path, h.Get("Cache-Control"))
		}
	}
}
