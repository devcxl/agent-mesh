package chat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func collectEvents(t *testing.T, ch <-chan chat.StreamEvent) []chat.StreamEvent {
	t.Helper()
	var out []chat.StreamEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

func TestAnthropicStreamPromptCacheAndThinkingSignature(t *testing.T) {
	var capturedHeaders http.Header
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		capturedHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		frames := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120,\"cache_read_input_tokens\":80,\"cache_creation_input_tokens\":40,\"output_tokens\":1}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"Let me reason...\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_ant_xyz_123\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read_file\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"main.go\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"text\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done.\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":55}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{
		ProviderType: "anthropic",
		BaseURL:      srv.URL,
		APIKey:       "sk-ant-test-key",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	req := chat.ChatRequest{
		ModelCode:            "claude-sonnet-4-5",
		SystemPrompt:         "Be concise.",
		EnablePromptCache:    true,
		EnableThinking:       true,
		ThinkingBudgetTokens: 1024,
		Tools: []chat.ToolDefinition{{
			Name:            "read_file",
			Description:     "Read a file",
			InputSchemaJSON: []byte(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []chat.ChatMessage{
			{
				Role: "assistant",
				Blocks: []chat.ChatBlock{
					{Type: protocol.BlockTypeThinking, Thinking: "prior thought", Signature: "sig_prev_turn"},
					{Type: protocol.BlockTypeText, Text: "prior reply"},
				},
			},
			{
				Role:   "user",
				Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "inspect main.go"}},
			},
		},
	}

	ch, err := prov.StreamChat(context.Background(), req)
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	if capturedHeaders.Get("x-api-key") != "sk-ant-test-key" {
		t.Fatalf("x-api-key = %q", capturedHeaders.Get("x-api-key"))
	}
	if !strings.Contains(capturedHeaders.Get("anthropic-beta"), "prompt-caching") {
		t.Fatalf("missing prompt-caching beta header: %q", capturedHeaders.Get("anthropic-beta"))
	}

	// Verify cache_control blocks on system, last tool, and last message block.
	sysList, ok := capturedBody["system"].([]any)
	if !ok || len(sysList) != 1 {
		t.Fatalf("expected system block array for prompt cache, got %#v", capturedBody["system"])
	}
	if sysList[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected cache_control on system block")
	}

	toolsList := capturedBody["tools"].([]any)
	if toolsList[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected cache_control on last tool block")
	}

	msgsList := capturedBody["messages"].([]any)
	firstAssistantContent := msgsList[0].(map[string]any)["content"].([]any)
	if firstAssistantContent[0].(map[string]any)["signature"] != "sig_prev_turn" {
		t.Fatalf("expected preserved thinking signature in replay, got %#v", firstAssistantContent[0])
	}
	lastMsgContent := msgsList[len(msgsList)-1].(map[string]any)["content"].([]any)
	if lastMsgContent[len(lastMsgContent)-1].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected cache_control on last message content block")
	}

	// Verify parsed stream events.
	var thinking, sig, text, toolArgs string
	var toolComplete bool
	var usage *chat.TokenUsage
	var stopReason string
	for _, ev := range events {
		switch ev.Type {
		case chat.EventThinkingDelta:
			thinking += ev.Thinking
			if ev.Signature != "" {
				sig = ev.Signature
			}
		case chat.EventTextDelta:
			text += ev.Text
		case chat.EventToolUseDelta:
			toolArgs += ev.ArgumentsJSONDelta
			if ev.ToolCallComplete {
				toolComplete = true
			}
		case chat.EventUsage:
			usage = ev.Usage
		case chat.EventCompleted:
			stopReason = ev.StopReason
		case chat.EventError:
			t.Fatalf("unexpected stream error: %v", ev.Error)
		}
	}

	if thinking != "Let me reason..." || sig != "sig_ant_xyz_123" {
		t.Fatalf("thinking=%q sig=%q", thinking, sig)
	}
	if toolArgs != `{"path":"main.go"}` || !toolComplete {
		t.Fatalf("toolArgs=%q complete=%v", toolArgs, toolComplete)
	}
	if text != "Done." || stopReason != "tool_use" {
		t.Fatalf("text=%q stopReason=%q", text, stopReason)
	}
	if usage == nil || usage.InputTokens != 120 || usage.OutputTokens != 55 || usage.CacheReadTokens != 80 || usage.CacheWriteTokens != 40 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestOpenAICompatibleStreamAndToolCalls(t *testing.T) {
	var capturedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		capturedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`data: {"choices":[{"delta":{"reasoning_content":"step 1 "}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"Hello "}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_oai_1","function":{"name":"bash","arguments":"{\"cmd\":"}}]}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n",
			`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":20}}}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
		}
	}))
	defer srv.Close()

	for _, pt := range []string{"openai_compatible", "typesafe", "opencode"} {
		t.Run(pt, func(t *testing.T) {
			prov, err := chat.NewProvider(chat.ProviderConfig{
				ProviderType: pt,
				BaseURL:      srv.URL,
				APIKey:       "sk-openai-test",
			})
			if err != nil {
				t.Fatalf("NewProvider(%s): %v", pt, err)
			}
			ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{
				ModelCode:    "gpt-4o",
				SystemPrompt: "sys",
				Messages: []chat.ChatMessage{
					{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "hi"}}},
				},
			})
			if err != nil {
				t.Fatalf("StreamChat: %v", err)
			}
			events := collectEvents(t, ch)
			if capturedAuth != "Bearer sk-openai-test" {
				t.Fatalf("Authorization = %q", capturedAuth)
			}
			var text, thinking, args, callID, toolName, stop string
			var completedTool bool
			var usage *chat.TokenUsage
			for _, ev := range events {
				switch ev.Type {
				case chat.EventThinkingDelta:
					thinking += ev.Thinking
				case chat.EventTextDelta:
					text += ev.Text
				case chat.EventToolUseDelta:
					if ev.ToolCallID != "" {
						callID = ev.ToolCallID
					}
					if ev.ToolName != "" {
						toolName = ev.ToolName
					}
					args += ev.ArgumentsJSONDelta
					if ev.ToolCallComplete {
						completedTool = true
					}
				case chat.EventUsage:
					usage = ev.Usage
				case chat.EventCompleted:
					stop = ev.StopReason
				case chat.EventError:
					t.Fatalf("unexpected error: %v", ev.Error)
				}
			}
			if thinking != "step 1 " || text != "Hello " {
				t.Fatalf("thinking=%q text=%q", thinking, text)
			}
			if callID != "call_oai_1" || toolName != "bash" || args != `{"cmd":"ls"}` || !completedTool {
				t.Fatalf("tool call mismatch: id=%q name=%q args=%q complete=%v", callID, toolName, args, completedTool)
			}
			if usage == nil || usage.InputTokens != 80 || usage.OutputTokens != 25 || usage.CacheReadTokens != 20 {
				t.Fatalf("unexpected usage: %+v", usage)
			}
			if stop != "tool_calls" {
				t.Fatalf("stopReason = %q", stop)
			}
		})
	}
}

func TestGeminiStreamAndThoughtSignatureReplay(t *testing.T) {
	var capturedPath string
	var capturedQuery string
	var capturedKey string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedQuery = r.URL.RawQuery
		capturedKey = r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"analyzing...","thoughtSignature":"gem_sig_1"}]}}]}` + "\n\n",
			`data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"grep","args":{"pattern":"TODO"}},"thoughtSignature":"gem_sig_call"}]}}]}` + "\n\n",
			`data: {"candidates":[{"content":{"parts":[{"text":"Found match."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":150,"candidatesTokenCount":30,"thoughtsTokenCount":12,"cachedContentTokenCount":50}}` + "\n\n",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
		}
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{
		ProviderType: "google",
		BaseURL:      srv.URL,
		APIKey:       "AIzaTestKey1234567890",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode:            "gemini-2.5-pro",
		SystemPrompt:         "System rule",
		EnableThinking:       true,
		ThinkingBudgetTokens: 2048,
		Messages: []chat.ChatMessage{
			{
				Role: "assistant",
				Blocks: []chat.ChatBlock{
					{Type: protocol.BlockTypeThinking, Thinking: "old thought", ThoughtSignature: "prev_gem_sig"},
					{Type: protocol.BlockTypeToolUse, ToolCallID: "c1", ToolName: "read_file", ArgumentsJSON: `{"path":"a.go"}`, ThoughtSignature: "prev_fc_sig"},
				},
			},
			{
				Role:   "user",
				Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "next"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	if capturedPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || !strings.Contains(capturedQuery, "alt=sse") {
		t.Fatalf("unexpected gemini URL: %s?%s", capturedPath, capturedQuery)
	}
	if capturedKey != "AIzaTestKey1234567890" {
		t.Fatalf("x-goog-api-key = %q", capturedKey)
	}

	contents := capturedBody["contents"].([]any)
	modelParts := contents[0].(map[string]any)["parts"].([]any)
	if modelParts[0].(map[string]any)["thoughtSignature"] != "prev_gem_sig" {
		t.Fatalf("expected preserved thoughtSignature on thinking part: %#v", modelParts[0])
	}
	if modelParts[1].(map[string]any)["thoughtSignature"] != "prev_fc_sig" {
		t.Fatalf("expected preserved thoughtSignature on functionCall part: %#v", modelParts[1])
	}

	var sigs []string
	var text, toolName, toolArgs, toolSig string
	var usage *chat.TokenUsage
	for _, ev := range events {
		switch ev.Type {
		case chat.EventThinkingDelta:
			if ev.ThoughtSignature != "" {
				sigs = append(sigs, ev.ThoughtSignature)
			}
		case chat.EventTextDelta:
			text += ev.Text
		case chat.EventToolUseDelta:
			toolName = ev.ToolName
			toolArgs = ev.ArgumentsJSONDelta
			toolSig = ev.ThoughtSignature
		case chat.EventUsage:
			usage = ev.Usage
		case chat.EventError:
			t.Fatalf("unexpected error: %v", ev.Error)
		}
	}
	// The standalone thought part keeps its signature; the functionCall signature
	// must stay attached to the tool-use event so replay can associate it with the
	// call instead of a separate thinking block.
	if len(sigs) != 1 || sigs[0] != "gem_sig_1" {
		t.Fatalf("unexpected thinking signatures: %v", sigs)
	}
	if toolSig != "gem_sig_call" {
		t.Fatalf("tool use thought_signature = %q, want gem_sig_call", toolSig)
	}
	if text != "Found match." || toolName != "grep" || toolArgs != `{"pattern":"TODO"}` {
		t.Fatalf("text=%q tool=%q args=%q", text, toolName, toolArgs)
	}
	if usage == nil || usage.InputTokens != 100 || usage.OutputTokens != 42 || usage.CacheReadTokens != 50 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
}

func TestOllamaNDJSONStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		lines := []string{
			`{"message":{"role":"assistant","thinking":"checking..."},"done":false}`,
			`{"message":{"role":"assistant","content":"Local reply"},"done":false}`,
			`{"message":{"role":"assistant","tool_calls":[{"function":{"name":"glob","arguments":{"pattern":"*.go"}}}]},"done":false}`,
			`{"done":true,"done_reason":"stop","prompt_eval_count":64,"eval_count":18}`,
		}
		for _, l := range lines {
			_, _ = fmt.Fprintln(w, l)
		}
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{
		ProviderType: "ollama",
		BaseURL:      srv.URL,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode:      "qwen3:32b",
		EnableThinking: true,
		Messages:       []chat.ChatMessage{{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "list go files"}}}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	var thinking, text, toolName, toolArgs, stop string
	var usage *chat.TokenUsage
	for _, ev := range events {
		switch ev.Type {
		case chat.EventThinkingDelta:
			thinking += ev.Thinking
		case chat.EventTextDelta:
			text += ev.Text
		case chat.EventToolUseDelta:
			toolName = ev.ToolName
			toolArgs = ev.ArgumentsJSONDelta
		case chat.EventUsage:
			usage = ev.Usage
		case chat.EventCompleted:
			stop = ev.StopReason
		case chat.EventError:
			t.Fatalf("unexpected error: %v", ev.Error)
		}
	}
	if thinking != "checking..." || text != "Local reply" {
		t.Fatalf("thinking=%q text=%q", thinking, text)
	}
	if toolName != "glob" || toolArgs != `{"pattern":"*.go"}` {
		t.Fatalf("tool=%q args=%q", toolName, toolArgs)
	}
	if usage == nil || usage.InputTokens != 64 || usage.OutputTokens != 18 || stop != "stop" {
		t.Fatalf("usage=%+v stop=%q", usage, stop)
	}
}

func TestHTTPErrorRetryabilityAndContextCancel(t *testing.T) {
	t.Run("429 Retry-After is retryable, 400 is not", func(t *testing.T) {
		status := http.StatusTooManyRequests
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "3")
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
		}))
		defer srv.Close()

		prov, _ := chat.NewProvider(chat.ProviderConfig{
			ProviderType: "anthropic",
			BaseURL:      srv.URL,
		})
		_, err := prov.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "claude-sonnet-4-5"})
		if !chat.IsRetryable(err) {
			t.Fatalf("expected 429 to be retryable, got %v", err)
		}
		if d := chat.RetryAfterDelay(err); d != 3*time.Second {
			t.Fatalf("RetryAfterDelay = %v, want 3s", d)
		}

		status = http.StatusBadRequest
		_, err = prov.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "claude-sonnet-4-5"})
		var pe *chat.ProviderError
		if !errors.As(err, &pe) || pe.Retryable {
			t.Fatalf("expected non-retryable ProviderError on 400, got %v", err)
		}
	})

	t.Run("context cancel stops streaming goroutine cleanly", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"part1\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			close(started)
			<-r.Context().Done()
		}))
		defer srv.Close()

		prov, _ := chat.NewProvider(chat.ProviderConfig{
			ProviderType: "openai_compatible",
			BaseURL:      srv.URL,
		})
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := prov.StreamChat(ctx, chat.ChatRequest{ModelCode: "gpt-4o"})
		if err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
		<-started
		ev := <-ch
		if ev.Type != chat.EventTextDelta || ev.Text != "part1" {
			t.Fatalf("unexpected first event: %+v", ev)
		}
		cancel()
		for range ch {
		}
	})
}

func TestGeminiFunctionCallThoughtSignatureRetainedForReplay(t *testing.T) {
	var replayBody map[string]any
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if call == 1 {
			frames := []string{
				"data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"read_file\",\"args\":{\"path\":\"main.go\"}},\"thoughtSignature\":\"sig_call_123\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			}
			for _, f := range frames {
				_, _ = w.Write([]byte(f))
			}
			return
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			replayBody = decoded
		}
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "google", BaseURL: srv.URL, APIKey: "test"})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode: "gemini-3-pro",
		Messages:  []chat.ChatMessage{{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "inspect"}}}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	var toolEv *chat.StreamEvent
	for i := range events {
		ev := events[i]
		if ev.Type == chat.EventToolUseDelta {
			toolEv = &events[i]
		}
		if ev.Type == chat.EventThinkingDelta && ev.ThoughtSignature == "sig_call_123" {
			t.Fatalf("functionCall signature was split into a standalone thinking delta: %+v", ev)
		}
	}
	if toolEv == nil {
		t.Fatalf("no tool use event emitted: %+v", events)
	}
	if toolEv.ThoughtSignature != "sig_call_123" {
		t.Fatalf("tool use thought_signature = %q, want sig_call_123", toolEv.ThoughtSignature)
	}

	// Replay the captured call in history and assert the signature travels with
	// the functionCall part, which is what Gemini 3 validates.
	replay, err := prov.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode: "gemini-3-pro",
		Messages: []chat.ChatMessage{
			{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "inspect"}}},
			{Role: "assistant", Blocks: []chat.ChatBlock{{
				Type:             protocol.BlockTypeToolUse,
				ToolCallID:       toolEv.ToolCallID,
				ToolName:         toolEv.ToolName,
				ArgumentsJSON:    toolEv.ArgumentsJSONDelta,
				ThoughtSignature: toolEv.ThoughtSignature,
			}}},
			{Role: "tool", Blocks: []chat.ChatBlock{{
				Type:       protocol.BlockTypeToolResult,
				ToolCallID: toolEv.ToolCallID,
				ToolName:   toolEv.ToolName,
				ResultJSON: `{"ok":true}`,
				IsError:    false,
			}}},
		},
	})
	if err != nil {
		t.Fatalf("replay StreamChat: %v", err)
	}
	collectEvents(t, replay)

	contents, ok := replayBody["contents"].([]any)
	if !ok || len(contents) < 2 {
		t.Fatalf("replay contents = %#v", replayBody["contents"])
	}
	assistantParts, ok := contents[1].(map[string]any)["parts"].([]any)
	if !ok || len(assistantParts) == 0 {
		t.Fatalf("replay assistant parts = %#v", contents[1])
	}
	part, ok := assistantParts[0].(map[string]any)
	if !ok {
		t.Fatalf("replay assistant part = %#v", assistantParts[0])
	}
	if part["thoughtSignature"] != "sig_call_123" {
		t.Fatalf("replay functionCall thoughtSignature = %v, want sig_call_123", part["thoughtSignature"])
	}
	if _, ok := part["functionCall"].(map[string]any); !ok {
		t.Fatalf("replay part is not a functionCall: %#v", part)
	}
}

func TestOpenAIStreamEOFWithoutDoneIsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial code\"}}]}\n\n"))
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "openai_compatible", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "gpt-4o"})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	sawCompleted := false
	var streamErr error
	for _, ev := range events {
		switch ev.Type {
		case chat.EventCompleted:
			sawCompleted = true
		case chat.EventError:
			streamErr = ev.Error
		}
	}
	if sawCompleted {
		t.Fatalf("truncated stream reported EventCompleted: %+v", events)
	}
	if !errors.Is(streamErr, chat.ErrStreamUnexpectedEOF) {
		t.Fatalf("stream error = %v, want ErrStreamUnexpectedEOF", streamErr)
	}
}

func TestGeminiStreamEOFWithoutFinishReasonIsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial code\"}]}}]}\n\n"))
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "google", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "gemini-3-pro"})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)

	sawCompleted := false
	var streamErr error
	for _, ev := range events {
		switch ev.Type {
		case chat.EventCompleted:
			sawCompleted = true
		case chat.EventError:
			streamErr = ev.Error
		}
	}
	if sawCompleted {
		t.Fatalf("truncated stream reported EventCompleted: %+v", events)
	}
	if !errors.Is(streamErr, chat.ErrStreamUnexpectedEOF) {
		t.Fatalf("stream error = %v, want ErrStreamUnexpectedEOF", streamErr)
	}
}

func TestOpenAIStreamFinishReasonWithoutDoneCompletes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n"))
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "openai_compatible", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ch, err := prov.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "gpt-4o"})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	events := collectEvents(t, ch)
	sawCompleted := false
	for _, ev := range events {
		if ev.Type == chat.EventError {
			t.Fatalf("unexpected stream error: %v", ev.Error)
		}
		if ev.Type == chat.EventCompleted {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatalf("finish_reason without [DONE] did not complete: %+v", events)
	}
}

func TestAttachmentBlocksFailClearly(t *testing.T) {
	providers := []struct {
		name string
		cfg  chat.ProviderConfig
	}{
		{"anthropic", chat.ProviderConfig{ProviderType: "anthropic", BaseURL: "http://127.0.0.1:9"}},
		{"openai_compatible", chat.ProviderConfig{ProviderType: "openai_compatible", BaseURL: "http://127.0.0.1:9"}},
		{"google", chat.ProviderConfig{ProviderType: "google", BaseURL: "http://127.0.0.1:9"}},
		{"ollama", chat.ProviderConfig{ProviderType: "ollama", BaseURL: "http://127.0.0.1:9"}},
	}
	for _, tc := range providers {
		t.Run(tc.name, func(t *testing.T) {
			prov, err := chat.NewProvider(tc.cfg)
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}
			_, err = prov.StreamChat(context.Background(), chat.ChatRequest{
				ModelCode: "m",
				Messages: []chat.ChatMessage{{
					Role: "user",
					Blocks: []chat.ChatBlock{
						{Type: protocol.BlockTypeText, Text: "describe this"},
						{Type: protocol.BlockTypeAttachment, AttachmentID: "11111111-1111-1111-1111-111111111111"},
					},
				}},
			})
			if !errors.Is(err, chat.ErrUnsupportedAttachment) {
				t.Fatalf("StreamChat error = %v, want ErrUnsupportedAttachment", err)
			}
			if !strings.Contains(err.Error(), "11111111-1111-1111-1111-111111111111") {
				t.Fatalf("error should name the rejected attachment: %v", err)
			}

			_, err = prov.StreamChat(context.Background(), chat.ChatRequest{
				ModelCode: "m",
				Messages: []chat.ChatMessage{{
					Role:   "user",
					Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeAttachment}},
				}},
			})
			if !errors.Is(err, chat.ErrInvalidRequest) {
				t.Fatalf("missing attachment id error = %v, want ErrInvalidRequest", err)
			}
		})
	}
}
