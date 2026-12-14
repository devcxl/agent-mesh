package worktreerestore

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// MaxRestoreBodyBytes bounds local-service JSON request bodies strictly.
	MaxRestoreBodyBytes int64 = 64 << 10
	// RestoreHTTPTimeout bounds one restore Git operation server-side.
	RestoreHTTPTimeout = 2 * time.Minute
	completeTimeout    = 15 * time.Second
	statusTimeout      = 10 * time.Second
)

// RegisterHandlers mounts the authenticated local-restore HTTP endpoints on
// mux. The caller remains responsible for /healthz and /v1/status.
func RegisterHandlers(mux *http.ServeMux, token string, service *Service) {
	h := &httpHandlers{token: token, service: service}
	mux.HandleFunc("/v1/worktree/restore", h.restore)
	mux.HandleFunc("/v1/worktree/restore/complete", h.complete)
}

// NewHandler returns an http.Handler serving only the restore endpoints.
func NewHandler(token string, service *Service) http.Handler {
	mux := http.NewServeMux()
	RegisterHandlers(mux, token, service)
	return mux
}

type httpHandlers struct {
	token   string
	service *Service
}

func (h *httpHandlers) authorized(r *http.Request) bool {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) <= len(prefix) || header[:len(prefix)] != prefix {
		return false
	}
	got := header[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

func (h *httpHandlers) restore(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeRestoreError(w, http.StatusUnauthorized, ErrorBody{Code: CodeInvalidRequest, Message: "unauthorized"})
		return
	}
	if h.service == nil {
		writeRestoreError(w, http.StatusServiceUnavailable, ErrorBody{Code: CodeRestoreFailed, Message: "worktree restore is not configured on this node"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		key := strings.TrimSpace(r.URL.Query().Get("idempotency_key"))
		if key == "" {
			key = strings.TrimSpace(r.URL.Query().Get("key"))
		}
		ctx, cancel := context.WithTimeout(r.Context(), statusTimeout)
		defer cancel()
		res, status, errBody := h.service.StatusContext(ctx, key)
		if errBody != nil {
			writeRestoreError(w, status, *errBody)
			return
		}
		writeJSON(w, http.StatusOK, res)
	case http.MethodPost:
		ctx, cancel := context.WithTimeout(r.Context(), RestoreHTTPTimeout)
		defer cancel()
		var req Request
		if err := decodeSingleJSON(w, r, &req); err != nil {
			writeDecodeError(w, err)
			return
		}
		res, status, errBody := h.service.Restore(ctx, req)
		if errBody != nil {
			writeRestoreError(w, status, *errBody)
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeRestoreError(w, http.StatusMethodNotAllowed, ErrorBody{
			Code: CodeInvalidRequest, Message: "method not allowed",
		})
	}
}

func (h *httpHandlers) complete(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		writeRestoreError(w, http.StatusUnauthorized, ErrorBody{Code: CodeInvalidRequest, Message: "unauthorized"})
		return
	}
	if r.Method != http.MethodPost {
		writeRestoreError(w, http.StatusMethodNotAllowed, ErrorBody{Code: CodeInvalidRequest, Message: "method not allowed"})
		return
	}
	if h.service == nil {
		writeRestoreError(w, http.StatusServiceUnavailable, ErrorBody{Code: CodeRestoreFailed, Message: "worktree restore is not configured on this node"})
		return
	}
	var body struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := decodeSingleJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), completeTimeout)
	defer cancel()
	res, status, errBody := h.service.CompleteContext(ctx, body.IdempotencyKey)
	if errBody != nil {
		writeRestoreError(w, status, *errBody)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

var (
	errTrailingJSON = errors.New("request body must contain exactly one JSON document")
	errBodyTooLarge = errors.New("request body exceeds limit")
)

func decodeSingleJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRestoreBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errBodyTooLarge
		}
		if errors.Is(err, io.EOF) {
			return errors.New("request body is required")
		}
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errBodyTooLarge
		}
		if err == nil {
			return errTrailingJSON
		}
		return errTrailingJSON
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	code := CodeInvalidRequest
	if errors.Is(err, errBodyTooLarge) {
		status = http.StatusRequestEntityTooLarge
		code = CodePayloadTooLarge
	}
	writeRestoreError(w, status, ErrorBody{Code: code, Message: "decode request: " + err.Error()})
}

func writeRestoreError(w http.ResponseWriter, status int, body ErrorBody) {
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
