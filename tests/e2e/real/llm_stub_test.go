package real_e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	// realE2EPrompt is sent through the real Hub as a user message. The stub
	// rejects requests that do not carry it, so the test proves the prompt
	// travelled Node -> Hub -> model rather than the model being called blindly.
	realE2EPrompt = "REAL-E2E-USER-PROMPT: reply with the deterministic smoke-test text."
	// realE2EReply is the exact assistant text asserted in message_blocks.
	realE2EReply = "REAL-E2E-OK: deterministic assistant reply"
	// realE2EApprovalPrompt starts a turn whose first model response asks for a
	// write_file tool call. rule_based policy requires approval for that write.
	realE2EApprovalPrompt = "REAL-E2E-APPROVAL-PROMPT: request the write that needs approval."
	// realE2EApprovalPath is written by the real Node only after the approval is
	// resolved through the real ApprovalService.
	realE2EApprovalPath    = "approval-marker.txt"
	realE2EApprovalContent = "approved by real e2e\n"
)

const (
	stubKindText         = "text"
	stubKindToolCall     = "tool_call"
	stubKindPostToolText = "post_tool_text"
	stubKindClassifier   = "classifier"
)

// modelStub is a local OpenAI-compatible endpoint. It is the only in-process
// component; every Agent-Mesh component runs as a real binary.
//
// Modes are selected from the request content so one stub can serve the no-tool
// turn, the approval tool loop, and the tagging classifier:
//   - chat streaming with the base prompt -> deterministic text;
//   - chat streaming with the approval prompt -> write_file tool call;
//   - chat streaming that already carries a tool result -> final text;
//   - non-streaming json_schema classification -> structured suggestions.
type modelStub struct {
	server  *httptest.Server
	mu      sync.Mutex
	lastErr string
	counts  map[string]int64
}

func newModelStub(t *testing.T) *modelStub {
	t.Helper()
	stub := &modelStub{counts: make(map[string]int64)}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", stub.handleChat)
	stub.server = httptest.NewServer(mux)
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *modelStub) URL() string { return s.server.URL }

// RequestCount is the total number of accepted model requests.
func (s *modelStub) RequestCount() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, n := range s.counts {
		total += n
	}
	return total
}

// Count returns how many requests of one stub kind were served.
func (s *modelStub) Count(kind string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[kind]
}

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

func (s *modelStub) record(kind string) {
	s.mu.Lock()
	s.counts[kind]++
	s.mu.Unlock()
}

type stubRequest struct {
	Stream   bool   `json:"stream"`
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Tools          []json.RawMessage `json:"tools"`
	ResponseFormat *struct {
		Type string `json:"type"`
	} `json:"response_format"`
}

func (s *modelStub) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req stubRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.setError("decode request: " + err.Error())
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	if req.ResponseFormat != nil && req.ResponseFormat.Type != "" && !req.Stream {
		s.handleClassification(w, req)
		return
	}
	s.handleStreaming(w, req)
}

func (s *modelStub) handleClassification(w http.ResponseWriter, req stubRequest) {
	var subject string
	for _, msg := range req.Messages {
		if msg.Role == "user" {
			subject = msg.Content
			break
		}
	}
	if !strings.Contains(subject, taggingFixtureTitle) {
		s.setError("task snapshot missing from classifier request")
		http.Error(w, "expected task snapshot missing", http.StatusBadRequest)
		return
	}
	s.record(stubKindClassifier)

	payload := map[string]any{
		"suggestions": []map[string]any{{
			"tag_name":      taggingFixtureTagName,
			"confidence":    0.9,
			"reason":        "the task describes a reproducible defect",
			"proposed_name": "",
		}},
	}
	content, err := json.Marshal(payload)
	if err != nil {
		s.setError("marshal classifier payload: " + err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp := map[string]any{
		"id":    "chatcmpl-real-e2e-classifier",
		"model": req.Model,
		"choices": []map[string]any{{
			"message":       map[string]any{"role": "assistant", "content": string(content)},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 32, "completion_tokens": 16},
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.setError("encode classifier response: " + err.Error())
	}
}

func (s *modelStub) handleStreaming(w http.ResponseWriter, req stubRequest) {
	if !req.Stream {
		s.setError("request did not ask for streaming")
		http.Error(w, "stream is required", http.StatusBadRequest)
		return
	}

	var prompt string
	hasToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			hasToolResult = true
		}
		if msg.Role == "user" && (msg.Content == realE2EPrompt || msg.Content == realE2EApprovalPrompt) {
			prompt = msg.Content
		}
	}
	if prompt == "" {
		s.setError("expected user prompt missing from model request")
		http.Error(w, "expected user prompt missing", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	switch {
	case hasToolResult:
		s.record(stubKindPostToolText)
		s.writeTextStream(w)
	case prompt == realE2EApprovalPrompt:
		s.record(stubKindToolCall)
		s.writeToolCallStream(w)
	default:
		s.record(stubKindText)
		s.writeTextStream(w)
	}
}

func (s *modelStub) writeTextStream(w http.ResponseWriter) {
	chunks := []string{
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{"role":"assistant","content":"` + realE2EReply + `"},"finish_reason":null}]}`,
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":8}}`,
	}
	writeSSE(w, chunks)
}

func (s *modelStub) writeToolCallStream(w http.ResponseWriter) {
	args, _ := json.Marshal(map[string]string{
		"path":    realE2EApprovalPath,
		"content": realE2EApprovalContent,
	})
	callChunk := `{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_real_e2e_1","type":"function","function":{"name":"write_file","arguments":` + jsonQuote(string(args)) + `}}]},"finish_reason":null}]}`
	finishChunk := `{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":16,"completion_tokens":8}}`
	writeSSE(w, []string{callChunk, finishChunk})
}

func jsonQuote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func writeSSE(w http.ResponseWriter, chunks []string) {
	flusher, _ := w.(http.Flusher)
	for _, chunk := range chunks {
		if _, err := w.Write([]byte("data: " + chunk + "\n\n")); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}
