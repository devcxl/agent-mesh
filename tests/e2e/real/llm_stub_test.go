package real_e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	// realE2EPrompt is sent through the real Hub as a user message. The stub
	// rejects requests that do not carry it, so the test proves the prompt
	// travelled Node -> Hub -> model rather than the model being called blindly.
	realE2EPrompt = "REAL-E2E-USER-PROMPT: reply with the deterministic smoke-test text."
	// realE2EReply is the exact assistant text asserted in message_blocks.
	realE2EReply = "REAL-E2E-OK: deterministic assistant reply"
)

// modelStub is a local OpenAI-compatible streaming endpoint. It is the only
// in-process component; every Agent-Mesh component runs as a real binary.
type modelStub struct {
	server   *httptest.Server
	requests atomic.Int64
	mu       sync.Mutex
	lastErr  string
}

func newModelStub(t *testing.T) *modelStub {
	t.Helper()
	stub := &modelStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", stub.handleChat)
	stub.server = httptest.NewServer(mux)
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *modelStub) URL() string { return s.server.URL }

func (s *modelStub) RequestCount() int64 { return s.requests.Load() }

func (s *modelStub) LastError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func (s *modelStub) setError(msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
}

func (s *modelStub) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.setError("decode request: " + err.Error())
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if !req.Stream {
		s.setError("request did not ask for streaming")
		http.Error(w, "stream is required", http.StatusBadRequest)
		return
	}
	foundPrompt := false
	for _, msg := range req.Messages {
		if msg.Role == "user" && msg.Content == realE2EPrompt {
			foundPrompt = true
			break
		}
	}
	if !foundPrompt {
		s.setError("user prompt missing from model request")
		http.Error(w, "expected user prompt missing", http.StatusBadRequest)
		return
	}
	s.requests.Add(1)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	chunks := []string{
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{"role":"assistant","content":"` + realE2EReply + `"},"finish_reason":null}]}`,
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":8}}`,
	}
	for _, chunk := range chunks {
		if _, err := w.Write([]byte("data: " + chunk + "\n\n")); err != nil {
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
