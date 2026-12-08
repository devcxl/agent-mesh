// Package web embeds the dependency-free Agent Mesh PWA light client.
//
// The embedded filesystem intentionally keeps the client self-contained so
// `go build ./cmd/agent-hub` can ship the web UI without an npm/build step.
package web

import (
	"embed"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

// Assets is the embedded PWA bundle.
//
// Files are listed explicitly (instead of `all:*`) so Go sources and tests in
// this package are never embedded: the gateway mounts Assets directly on the
// public plane and any embedded file is reachable by URL.
//
//go:embed index.html app.js api.js board.js deeplink.js dom.js inbox.js pwa.js session.js sse.js styles.css sw.js manifest.webmanifest icon.svg config.json
var Assets embed.FS

func init() {
	// Go's mime table does not know .webmanifest on every platform.
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json; charset=utf-8")
	_ = mime.AddExtensionType(".svg", "image/svg+xml")
	_ = mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
}

// Handler serves the embedded app shell with a single-page-app fallback.
//
// Any non-file path is answered with index.html so deep links such as
// /workspace/<id>/task/<id> keep working after a hard refresh. Source files
// that happen to be embedded by the all:* pattern are never served.
func Handler() http.Handler {
	assets := publicFS{FS: Assets}
	fileServer := http.FileServer(http.FS(assets))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; manifest-src 'self'; worker-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleanPath == "" || cleanPath == "." {
			cleanPath = "index.html"
		}

		if isPublicAsset(cleanPath) {
			if f, err := assets.Open(cleanPath); err == nil {
				_ = f.Close()
				if strings.EqualFold(cleanPath, "index.html") ||
					strings.EqualFold(cleanPath, "sw.js") ||
					strings.EqualFold(cleanPath, "config.json") {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		serveIndex(w, r, assets)
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request, assets fs.FS) {
	f, err := assets.Open("index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil || stat.IsDir() {
		http.NotFound(w, r)
		return
	}

	rs, ok := f.(io.ReadSeeker)
	if !ok {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", stat.ModTime(), rs)
}

// publicFS hides implementation files (Go sources, dotfiles) from the file
// server while leaving the exported Assets filesystem untouched.
type publicFS struct {
	fs.FS
}

func (p publicFS) Open(name string) (fs.File, error) {
	if !isPublicAsset(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return p.FS.Open(name)
}

func isPublicAsset(name string) bool {
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "" || clean == "." {
		return true // let FileServer resolve the root to index.html
	}
	if strings.Contains(clean, "/") {
		// The app bundle is flat; nested paths are SPA routes, not assets.
		return false
	}
	base := path.Base(clean)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".go") {
		return false
	}
	return true
}
