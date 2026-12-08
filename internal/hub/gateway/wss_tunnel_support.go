package gateway

import (
	"bytes"
	"net/http"
	"strings"
)

func validHeader(key string, values []string) bool {
	if key == "" || strings.ContainsAny(key, " \t\r\n:") {
		return false
	}
	for _, value := range values {
		if strings.ContainsAny(value, "\r\n") {
			return false
		}
	}
	return true
}

func isStreamingContentType(contentType string) bool {
	lower := strings.ToLower(strings.TrimSpace(contentType))
	return strings.HasPrefix(lower, "application/connect+") || strings.HasPrefix(lower, "text/event-stream")
}

// tunnelResponseRecorder buffers a backend response inside the frame size cap.
type tunnelResponseRecorder struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	limit    int64
	overflow bool
}

func newTunnelResponseRecorder(limit int64) *tunnelResponseRecorder {
	return &tunnelResponseRecorder{header: http.Header{}, limit: limit}
}

func (r *tunnelResponseRecorder) Header() http.Header { return r.header }

func (r *tunnelResponseRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *tunnelResponseRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if int64(r.body.Len()+len(p)) > r.limit {
		r.overflow = true
		remaining := r.limit - int64(r.body.Len())
		if remaining > 0 {
			_, _ = r.body.Write(p[:remaining])
		}
		return len(p), nil
	}
	return r.body.Write(p)
}

func (r *tunnelResponseRecorder) reset(status int) {
	r.header = http.Header{}
	r.body.Reset()
	r.status = status
	r.overflow = false
}

// hopByHopHeaders must not cross the tunnel in either direction.
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Proxy-Connection":    {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func filterTunnelHeaders(header http.Header) map[string][]string {
	if len(header) == 0 {
		return nil
	}
	out := make(map[string][]string, len(header))
	for key, values := range header {
		if _, skip := hopByHopHeaders[http.CanonicalHeaderKey(key)]; skip {
			continue
		}
		out[key] = append([]string(nil), values...)
	}
	return out
}
