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
func NewWebHandler(webFS fs.FS) http.Handler {
	if webFS == nil {
		webFS = emptyWebFS
	}
	fileServer := http.FileServer(http.FS(webFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					http.ServeContent(w, r, "index.html", stat.ModTime(), rs)
					return
				}
			}
		}

		http.NotFound(w, r)
	})
}
