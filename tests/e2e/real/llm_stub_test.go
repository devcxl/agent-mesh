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
	// realE2EApprovalRestartPrompt asks for an edit_file call whose repeated
	// execution would visibly grow the counter file (A -> AB -> ABB ...), so a
	// restarted-node test can prove exactly-once side effects.
	realE2EApprovalRestartPrompt = "REAL-E2E-APPROVAL-RESTART-PROMPT: request the edit that needs approval after restart."
	realE2EApprovalRestartPath   = "approval-restart-counter.txt"
	realE2EApprovalRestartBefore = "A"
	realE2EApprovalRestartAfter  = "AB"
	// realE2EFollowPrompt is the public-plane follow-up appended after turn 1 in
	// follow mode; it proves the second turn reads the appended user message.
	realE2EFollowPrompt = "REAL-E2E-FOLLOW-PROMPT: reply to the follow-up."
	realE2EFollowReply  = "REAL-E2E-FOLLOW-OK: deterministic follow-up reply"
	// realE2EAttachmentFollowPrompt is appended together with a verified PNG so
	// the model request carries an OpenAI image_url part.
	realE2EAttachmentFollowPrompt = "REAL-E2E-ATTACHMENT-PROMPT: reply after reading the attached image."
	realE2EAttachmentFollowReply  = "REAL-E2E-ATTACHMENT-OK: deterministic attachment reply"
	// realE2EApprovalPath is written by the real Node only after the approval is
	// resolved through the real ApprovalService.
	realE2EApprovalPath    = "approval-marker.txt"
	realE2EApprovalContent = "approved by real e2e\n"
	// realE2EModifiedApprovalPrompt asks for a write_file call whose approval
	// will be resolved MODIFIED_APPROVED with different path/content.
	realE2EModifiedApprovalPrompt       = "REAL-E2E-MODIFIED-APPROVAL-PROMPT: request the write whose arguments the human will modify."
	realE2EModifiedApprovalOriginalPath = "approval-modified-original.txt"
	realE2EModifiedApprovalPath         = "approval-modified-result.txt"
	realE2EModifiedApprovalContent      = "modified approved by real e2e\n"

	// Built-in control-plane prompt prefixes. The task session description
	// carries the task id after the prefix so the stub can emit a deterministic
	// task_update call targeting a real task row.
	realE2EBuiltinAuthPromptPrefix     = "REAL-E2E-BUILTIN-AUTH-PROMPT:"
	realE2EBuiltinDeniedPromptPrefix   = "REAL-E2E-BUILTIN-DENIED-PROMPT:"
	realE2EBuiltinApprovalPromptPrefix = "REAL-E2E-BUILTIN-APPROVAL-PROMPT:"
	realE2EBuiltinLocalPrompt          = "REAL-E2E-BUILTIN-LOCAL-PROMPT: read README.md"

	builtinModeAuth     = "builtin_auth"
	builtinModeDenied   = "builtin_denied"
	builtinModeApproval = "builtin_approval"
	builtinModeLocal    = "builtin_local"
)

func builtinUpdatedTitle(taskID string) string {
	return "REAL-E2E-BUILTIN-UPDATED-" + taskID
}

const (
	stubKindText                     = "text"
	stubKindToolCall                 = "tool_call"
	stubKindModifiedApprovalToolCall = "modified_approval_tool_call"
	stubKindApprovalRestartToolCall  = "approval_restart_tool_call"
	stubKindPostToolText             = "post_tool_text"
	stubKindClassifier               = "classifier"
	stubKindImage                    = "image"
	stubKindBuiltinToolCall          = "builtin_tool_call"
	stubKindBuiltinDeniedToolCall    = "builtin_denied_tool_call"
	stubKindBuiltinApprovalToolCall  = "builtin_approval_tool_call"
	stubKindBuiltinLocalToolCall     = "builtin_local_tool_call"
)

// stubMessageContent decodes an OpenAI message content field that may be a plain
// string or a multimodal array of text/image_url parts (follow-up attachments).
type stubMessageContent struct {
	Text     string
	HasImage bool
}

func (c *stubMessageContent) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		c.Text = text
		return nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	var b strings.Builder
	for _, part := range parts {
		switch part.Type {
		case "text":
			b.WriteString(part.Text)
		case "image_url":
			if len(part.ImageURL) > 0 && string(part.ImageURL) != "null" {
				c.HasImage = true
			}
		}
	}
	c.Text = b.String()
	return nil
}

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
		Role    string             `json:"role"`
		Content stubMessageContent `json:"content"`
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
			subject = msg.Content.Text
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
	var builtinMode, builtinTaskID string
	hasToolResult := false
	hasImage := false
	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			hasToolResult = true
		}
		if msg.Role != "user" {
			continue
		}
		if msg.Content.HasImage {
			hasImage = true
		}
		text := msg.Content.Text
		if mode, taskID, ok := detectBuiltinPrompt(text); ok {
			builtinMode = mode
			builtinTaskID = taskID
			prompt = mode
			continue
		}
		switch {
		case strings.Contains(text, realE2EAttachmentFollowPrompt):
			prompt = realE2EAttachmentFollowPrompt
		case strings.Contains(text, realE2EFollowPrompt):
			prompt = realE2EFollowPrompt
		case strings.Contains(text, realE2EApprovalRestartPrompt):
			prompt = realE2EApprovalRestartPrompt
		case strings.Contains(text, realE2EModifiedApprovalPrompt):
			prompt = realE2EModifiedApprovalPrompt
		case strings.Contains(text, realE2EApprovalPrompt):
			prompt = realE2EApprovalPrompt
		case strings.Contains(text, realE2EPrompt):
			prompt = realE2EPrompt
		}
	}
	if prompt == "" {
		s.setError("expected user prompt missing from model request")
		http.Error(w, "expected user prompt missing", http.StatusBadRequest)
		return
	}
	if hasImage {
		s.record(stubKindImage)
	}
	toolNames := stubToolNames(req.Tools)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	switch {
	case hasToolResult:
		s.record(stubKindPostToolText)
		s.writeTextStream(w, realE2EReply)
	case builtinMode != "":
		s.handleBuiltinPrompt(w, builtinMode, builtinTaskID, toolNames)
	case prompt == realE2EApprovalRestartPrompt:
		s.record(stubKindApprovalRestartToolCall)
		s.writeToolCallStreamFor(w, "edit_file", map[string]string{
			"path":       realE2EApprovalRestartPath,
			"old_string": realE2EApprovalRestartBefore,
			"new_string": realE2EApprovalRestartAfter,
		})
	case prompt == realE2EModifiedApprovalPrompt:
		s.record(stubKindModifiedApprovalToolCall)
		s.writeToolCallStreamFor(w, "write_file", map[string]string{
			"path":    realE2EModifiedApprovalOriginalPath,
			"content": "original unmodified content\n",
		})
	case prompt == realE2EApprovalPrompt:
		s.record(stubKindToolCall)
		s.writeToolCallStream(w)
	case prompt == realE2EFollowPrompt:
		s.record(stubKindText)
		s.writeTextStream(w, realE2EFollowReply)
	case prompt == realE2EAttachmentFollowPrompt:
		s.record(stubKindText)
		s.writeTextStream(w, realE2EAttachmentFollowReply)
	default:
		s.record(stubKindText)
		s.writeTextStream(w, realE2EReply)
	}
}

func detectBuiltinPrompt(text string) (mode, taskID string, ok bool) {
	prefixes := []struct {
		mode   string
		prefix string
	}{
		{builtinModeAuth, realE2EBuiltinAuthPromptPrefix},
		{builtinModeDenied, realE2EBuiltinDeniedPromptPrefix},
		{builtinModeApproval, realE2EBuiltinApprovalPromptPrefix},
		{builtinModeLocal, realE2EBuiltinLocalPrompt},
	}
	for _, p := range prefixes {
		idx := strings.Index(text, p.prefix)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(text[idx+len(p.prefix):])
		if fields := strings.Fields(rest); len(fields) > 0 {
			taskID = fields[0]
		}
		return p.mode, taskID, true
	}
	return "", "", false
}

func stubToolNames(rawTools []json.RawMessage) map[string]bool {
	names := make(map[string]bool, len(rawTools))
	for _, raw := range rawTools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && tool.Function.Name != "" {
			names[tool.Function.Name] = true
		}
	}
	return names
}

func (s *modelStub) handleBuiltinPrompt(w http.ResponseWriter, mode, taskID string, tools map[string]bool) {
	fail := func(msg string) {
		s.setError(msg)
		http.Error(w, msg, http.StatusBadRequest)
	}
	switch mode {
	case builtinModeAuth:
		if !tools["task_update"] || !tools["read_file"] {
			fail("authorized agent request missing task_update or local read_file tool")
			return
		}
		s.record(stubKindBuiltinToolCall)
		s.writeToolCallStreamFor(w, "task_update", map[string]string{
			"task_id": taskID,
			"title":   builtinUpdatedTitle(taskID),
		})
	case builtinModeDenied:
		if tools["task_update"] {
			fail("denied agent catalog unexpectedly exposed task_update")
			return
		}
		if !tools["read_file"] {
			fail("denied agent request missing local read_file tool")
			return
		}
		s.record(stubKindBuiltinDeniedToolCall)
		s.writeToolCallStreamFor(w, "task_update", map[string]string{
			"task_id": taskID,
			"title":   builtinUpdatedTitle(taskID),
		})
	case builtinModeApproval:
		if !tools["task_update"] {
			fail("approval agent request missing task_update tool")
			return
		}
		s.record(stubKindBuiltinApprovalToolCall)
		s.writeToolCallStreamFor(w, "task_update", map[string]string{
			"task_id": taskID,
			"title":   builtinUpdatedTitle(taskID),
		})
	case builtinModeLocal:
		if !tools["read_file"] || !tools["task_update"] {
			fail("local-tool request missing read_file or merged task_update tool")
			return
		}
		s.record(stubKindBuiltinLocalToolCall)
		s.writeToolCallStreamFor(w, "read_file", map[string]string{"path": "README.md"})
	default:
		fail("unknown builtin prompt mode " + mode)
	}
}

func (s *modelStub) writeTextStream(w http.ResponseWriter, reply string) {
	chunks := []string{
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{"role":"assistant","content":"` + reply + `"},"finish_reason":null}]}`,
		`{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":8}}`,
	}
	writeSSE(w, chunks)
}

func (s *modelStub) writeToolCallStream(w http.ResponseWriter) {
	s.writeToolCallStreamFor(w, "write_file", map[string]string{
		"path":    realE2EApprovalPath,
		"content": realE2EApprovalContent,
	})
}

func (s *modelStub) writeToolCallStreamFor(w http.ResponseWriter, toolName string, argsMap map[string]string) {
	args, _ := json.Marshal(argsMap)
	callChunk := `{"id":"chatcmpl-real-e2e","object":"chat.completion.chunk","created":0,"model":"real-e2e","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_real_e2e_1","type":"function","function":{"name":` + jsonQuote(toolName) + `,"arguments":` + jsonQuote(string(args)) + `}}]},"finish_reason":null}]}`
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
