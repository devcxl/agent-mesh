// Package web embeds the dependency-free Agent Mesh PWA light client.
//
// The embedded filesystem intentionally keeps the client self-contained so
// `go build ./cmd/agent-hub` can ship the web UI without an npm/build step.
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

// Assets is the embedded PWA bundle.
//
// Files are listed explicitly (instead of `all:*`) so Go sources and tests in
// this package are never embedded: the gateway mounts Assets directly on the
// public plane and any embedded file is reachable by URL.
//
//go:embed index.html app.js api.js admin.js admin-api.js admin-dialogs.js admin-render.js admin-agents.js admin-agents-dialogs.js admin-catalog.js admin-catalog-api.js admin-catalog-render.js admin-catalog-dialogs.js admin-kit.js admin-usage.js admin-memory.js admin-a2a.js admin-audit.js admin-delivery.js board.js board-drag.js board-render.js chrome.js commands.js deeplink.js dialog-kit.js dom.js inbox.js mesh.js palette.js pwa.js session.js session-api.js session-composer.js session-format.js session-history.js sessions.js settings.js sse.js tag-manager.js task-actions.js task-api.js task-deps.js task-dialogs.js task-inspector.js task-tags.js theme-init.js theme.js views.js styles.css sw.js manifest.webmanifest icon.svg config.json i18n/index.js i18n/en.js i18n/zh-CN.js checkpoints.js file-dialogs.js file-transfer.js file-upload.js files.js passkey.js fonts/archivo-latin-var.woff2 fonts/ibm-plex-mono-latin-400.woff2 fonts/ibm-plex-mono-latin-500.woff2 fonts/OFL-Archivo.txt fonts/OFL-IBMPlexMono.txt
var Assets embed.FS

func init() {
	// Go's mime table does not know .webmanifest on every platform.
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json; charset=utf-8")
	_ = mime.AddExtensionType(".svg", "image/svg+xml")
	_ = mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
}

// WithVAPIDPublicKey overlays a runtime config.json on base so the PWA can read
// the Hub-managed Web Push public key. An empty key returns base unchanged,
// keeping the static config.json fallback for deployments without Web Push.
func WithVAPIDPublicKey(base fs.FS, publicKey string) fs.FS {
	key := strings.TrimSpace(publicKey)
	if key == "" || base == nil {
		return base
	}
	cfg := map[string]any{}
	if raw, err := fs.ReadFile(base, "config.json"); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	cfg["vapidPublicKey"] = key
	delete(cfg, "vapid_public_key")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return base
	}
	return configOverlayFS{base: base, data: append(data, '\n')}
}

type configOverlayFS struct {
	base fs.FS
	data []byte
}

func (f configOverlayFS) Open(name string) (fs.File, error) {
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "config.json" {
		return &configFile{
			name: "config.json",
			data: f.data,
			mod:  time.Now(),
		}, nil
	}
	return f.base.Open(name)
}

type configFile struct {
	name string
	data []byte
	read *bytes.Reader
	mod  time.Time
}

func (f *configFile) reader() *bytes.Reader {
	if f.read == nil {
		f.read = bytes.NewReader(f.data)
	}
	return f.read
}

func (f *configFile) Read(p []byte) (int, error) { return f.reader().Read(p) }

func (f *configFile) ReadAt(p []byte, off int64) (int, error) { return f.reader().ReadAt(p, off) }

func (f *configFile) Seek(offset int64, whence int) (int64, error) {
	return f.reader().Seek(offset, whence)
}

func (f *configFile) Close() error { return nil }

func (f *configFile) Stat() (fs.FileInfo, error) {
	return configFileInfo{name: f.name, size: int64(len(f.data)), mod: f.mod}, nil
}

type configFileInfo struct {
	name string
	size int64
	mod  time.Time
}

func (i configFileInfo) Name() string       { return i.name }
func (i configFileInfo) Size() int64        { return i.size }
func (i configFileInfo) Mode() fs.FileMode  { return 0o644 }
func (i configFileInfo) ModTime() time.Time { return i.mod }
func (i configFileInfo) IsDir() bool        { return false }
func (i configFileInfo) Sys() any           { return nil }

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
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self'; script-src 'self'; connect-src 'self'; font-src 'self'; frame-src 'self' blob:; manifest-src 'self'; worker-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")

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
		// The app bundle is flat except for i18n catalogs and self-hosted fonts:
		// nested paths are SPA routes, and only those asset directories are public.
		dir, file := path.Split(clean)
		if strings.HasPrefix(file, ".") {
			return false
		}
		if dir == "i18n/" && strings.HasSuffix(file, ".js") {
			return true
		}
		if dir == "fonts/" && (strings.HasSuffix(file, ".woff2") || strings.HasSuffix(file, ".txt")) {
			return true
		}
		return false
	}
	base := path.Base(clean)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".go") {
		return false
	}
	return true
}
