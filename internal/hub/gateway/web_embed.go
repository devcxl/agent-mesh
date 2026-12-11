package gateway

import (
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// emptyWebFS is the safe empty embedded filesystem fallback used when the hub
// is built without wiring an asset bundle (deps.WebFS == nil).
var emptyWebFS embed.FS

// NewWebHandler returns an HTTP handler serving static PWA assets from webFS
// (or a safe empty fallback embed.FS returning 404 when webFS is nil).
// For single-page application routes without an explicit file match, it falls back
// to index.html if present in webFS.
//
// Security and cache headers live here (not only in web.Handler) because the Hub
// passes web.Assets straight to this handler; without them the production PWA
// would be served with no CSP/X-Frame-Options and stale service-worker caches.
func NewWebHandler(webFS fs.FS) http.Handler {
	if webFS == nil {
		webFS = emptyWebFS
	}
	fileServer := http.FileServer(http.FS(webFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setWebSecurityHeaders(w)
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleanPath == "" || cleanPath == "." {
			cleanPath = "index.html"
		}

		if f, err := webFS.Open(cleanPath); err == nil {
			_ = f.Close()
			if isNoCacheWebAsset(cleanPath) {
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// SPA fallback to index.html only if it exists in the embedded FS.
		if f, err := webFS.Open("index.html"); err == nil {
			defer f.Close()
			stat, statErr := f.Stat()
			if statErr == nil && !stat.IsDir() {
				if rs, ok := f.(io.ReadSeeker); ok {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.Header().Set("Cache-Control", "no-cache")
					http.ServeContent(w, r, "index.html", stat.ModTime(), rs)
					return
				}
			}
		}

		http.NotFound(w, r)
	})
}

const webContentSecurityPolicy = "default-src 'self'; img-src 'self' data: blob:; style-src 'self'; script-src 'self'; connect-src 'self'; font-src 'self'; frame-src 'self' blob:; manifest-src 'self'; worker-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

func setWebSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", webContentSecurityPolicy)
}

func isNoCacheWebAsset(name string) bool {
	switch strings.ToLower(name) {
	case "index.html", "sw.js", "config.json":
		return true
	default:
		return false
	}
}
