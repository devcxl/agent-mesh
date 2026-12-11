package chat_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func writeOpenAIStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"))
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

func writeAnthropicStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	frames := []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	for _, f := range frames {
		_, _ = w.Write([]byte(f))
	}
}

func writeGeminiStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
}

func drainForCompletion(t *testing.T, prov chat.Provider, req chat.ChatRequest) error {
	t.Helper()
	ch, err := prov.StreamChat(context.Background(), req)
	if err != nil {
		return err
	}
	var sawCompleted bool
	for ev := range ch {
		if ev.Type == chat.EventError {
			t.Fatalf("unexpected stream error: %v", ev.Error)
		}
		if ev.Type == chat.EventCompleted {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatal("stream did not complete")
	}
	return nil
}

func TestOpenAIForwardsImageAndPDFPayloads(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeOpenAIStream(w)
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "openai_compatible", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	imageBytes := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff}
	req := chat.ChatRequest{
		ModelCode: "gpt-4o",
		Messages: []chat.ChatMessage{{
			Role: "user",
			Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeText, Text: "describe this"},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "11111111-1111-1111-1111-111111111111",
					AttachmentMIMEType: "image/png",
					AttachmentFilename: "diagram.png",
					AttachmentData:     imageBytes,
				},
			},
		}},
	}
	if err := drainForCompletion(t, prov, req); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	mu.Lock()
	imageBody := bodies[0]
	mu.Unlock()
	messages, _ := imageBody["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %#v", imageBody["messages"])
	}
	msg := messages[0].(map[string]any)
	parts, ok := msg["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v, want two parts", msg["content"])
	}
	textPart := parts[0].(map[string]any)
	if textPart["type"] != "text" || textPart["text"] != "describe this" {
		t.Fatalf("text part = %#v", textPart)
	}
	imagePart := parts[1].(map[string]any)
	if imagePart["type"] != "image_url" {
		t.Fatalf("image part type = %v", imagePart["type"])
	}
	imageURL := imagePart["image_url"].(map[string]any)["url"].(string)
	wantImageURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageBytes)
	if imageURL != wantImageURL {
		t.Fatalf("image url = %q, want %q", imageURL, wantImageURL)
	}
	if _, ok := imageBody["stream_options"]; ok {
		t.Fatalf("stream_options must be opt-in: %#v", imageBody["stream_options"])
	}
	if _, ok := imageBody["max_tokens"]; ok {
		t.Fatalf("max_tokens must be omitted when unset: %#v", imageBody["max_tokens"])
	}

	pdfProv, err := chat.NewProvider(chat.ProviderConfig{
		ProviderType: "openai_compatible",
		BaseURL:      srv.URL,
		OpenAIOptions: chat.OpenAIOptions{
			FileInput:           true,
			StreamUsage:         true,
			MaxCompletionTokens: true,
		},
	})
	if err != nil {
		t.Fatalf("NewProvider PDF: %v", err)
	}
	pdfBytes := []byte("%PDF-1.7 fake")
	pdfReq := chat.ChatRequest{
		ModelCode:       "o3",
		MaxOutputTokens: 321,
		Messages: []chat.ChatMessage{{
			Role: "user",
			Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeText, Text: "summarize"},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "22222222-2222-2222-2222-222222222222",
					AttachmentMIMEType: "application/pdf",
					AttachmentFilename: "report.pdf",
					AttachmentData:     pdfBytes,
				},
			},
		}},
	}
	if err := drainForCompletion(t, pdfProv, pdfReq); err != nil {
		t.Fatalf("StreamChat PDF: %v", err)
	}
	mu.Lock()
	pdfBody := bodies[1]
	mu.Unlock()
	pdfMessages := pdfBody["messages"].([]any)
	pdfParts := pdfMessages[0].(map[string]any)["content"].([]any)
	filePart := pdfParts[1].(map[string]any)
	if filePart["type"] != "file" {
		t.Fatalf("pdf part type = %v", filePart["type"])
	}
	file := filePart["file"].(map[string]any)
	if file["filename"] != "report.pdf" {
		t.Fatalf("file filename = %v", file["filename"])
	}
	wantFileData := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(pdfBytes)
	if file["file_data"] != wantFileData {
		t.Fatalf("file_data = %v", file["file_data"])
	}
	if pdfBody["max_completion_tokens"] != float64(321) {
		t.Fatalf("max_completion_tokens = %v", pdfBody["max_completion_tokens"])
	}
	if _, ok := pdfBody["max_tokens"]; ok {
		t.Fatalf("max_tokens must not be sent with max_completion_tokens enabled")
	}
	streamOptions, ok := pdfBody["stream_options"].(map[string]any)
	if !ok || streamOptions["include_usage"] != true {
		t.Fatalf("stream_options = %#v", pdfBody["stream_options"])
	}

	// Legacy max_tokens is still emitted only when a limit is explicitly set.
	legacyReq := chat.ChatRequest{
		ModelCode:       "gpt-4o",
		MaxOutputTokens: 77,
		Messages:        []chat.ChatMessage{{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "hi"}}}},
	}
	if err := drainForCompletion(t, prov, legacyReq); err != nil {
		t.Fatalf("StreamChat legacy: %v", err)
	}
	mu.Lock()
	legacyBody := bodies[len(bodies)-1]
	mu.Unlock()
	if legacyBody["max_tokens"] != float64(77) {
		t.Fatalf("max_tokens = %v, want 77", legacyBody["max_tokens"])
	}
	if _, ok := legacyBody["max_completion_tokens"]; ok {
		t.Fatalf("max_completion_tokens must be opt-in")
	}

	// PDFs remain an explicit error when the capability is not enabled.
	_, err = prov.StreamChat(context.Background(), pdfReq)
	if !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("PDF without file_input = %v, want ErrUnsupportedAttachment", err)
	}
}

func TestAnthropicForwardsImageAndPDFPayloads(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeAnthropicStream(w)
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "anthropic", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	imageBytes := []byte{1, 2, 3, 4}
	pdfBytes := []byte("%PDF-1.7")
	req := chat.ChatRequest{
		ModelCode: "claude-sonnet-4-5",
		Messages: []chat.ChatMessage{{
			Role: "user",
			Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeText, Text: "compare"},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "33333333-3333-3333-3333-333333333333",
					AttachmentMIMEType: "image/jpeg",
					AttachmentFilename: "photo.jpg",
					AttachmentData:     imageBytes,
				},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "44444444-4444-4444-4444-444444444444",
					AttachmentMIMEType: "application/pdf",
					AttachmentFilename: "doc.pdf",
					AttachmentData:     pdfBytes,
				},
			},
		}},
	}
	if err := drainForCompletion(t, prov, req); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	mu.Lock()
	body := bodies[0]
	mu.Unlock()
	messages := body["messages"].([]any)
	blocks := messages[0].(map[string]any)["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("content blocks = %#v", blocks)
	}
	if blocks[1].(map[string]any)["type"] != "image" {
		t.Fatalf("image block = %#v", blocks[1])
	}
	imageSource := blocks[1].(map[string]any)["source"].(map[string]any)
	if imageSource["type"] != "base64" || imageSource["media_type"] != "image/jpeg" {
		t.Fatalf("image source = %#v", imageSource)
	}
	if imageSource["data"] != base64.StdEncoding.EncodeToString(imageBytes) {
		t.Fatalf("image data mismatch")
	}
	if blocks[2].(map[string]any)["type"] != "document" {
		t.Fatalf("document block = %#v", blocks[2])
	}
	documentSource := blocks[2].(map[string]any)["source"].(map[string]any)
	if documentSource["media_type"] != "application/pdf" || documentSource["data"] != base64.StdEncoding.EncodeToString(pdfBytes) {
		t.Fatalf("document source = %#v", documentSource)
	}

	// cache_control must never land on a trailing thinking block.
	cacheReq := chat.ChatRequest{
		ModelCode:         "claude-sonnet-4-5",
		EnablePromptCache: true,
		EnableThinking:    true,
		Messages: []chat.ChatMessage{
			{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "hi"}}},
			{Role: "assistant", Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeThinking, Thinking: "reasoning", Signature: "sig"},
				{Type: protocol.BlockTypeText, Text: "answer"},
			}},
		},
	}
	if err := drainForCompletion(t, prov, cacheReq); err != nil {
		t.Fatalf("StreamChat cache: %v", err)
	}
	mu.Lock()
	cacheBody := bodies[1]
	mu.Unlock()
	cacheMessages := cacheBody["messages"].([]any)
	lastBlocks := cacheMessages[len(cacheMessages)-1].(map[string]any)["content"].([]any)
	thinkingBlock := lastBlocks[0].(map[string]any)
	if _, ok := thinkingBlock["cache_control"]; ok {
		t.Fatalf("thinking block must not carry cache_control: %#v", thinkingBlock)
	}
	textBlock := lastBlocks[1].(map[string]any)
	if _, ok := textBlock["cache_control"]; !ok {
		t.Fatalf("trailing text block should carry cache_control: %#v", textBlock)
	}

	// A message whose only trailing block is thinking gets no marker at all.
	thinkingOnlyReq := chat.ChatRequest{
		ModelCode:         "claude-sonnet-4-5",
		EnablePromptCache: true,
		Messages: []chat.ChatMessage{
			{Role: "user", Blocks: []chat.ChatBlock{{Type: protocol.BlockTypeText, Text: "hi"}}},
			{Role: "assistant", Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeThinking, Thinking: "reasoning", Signature: "sig"},
			}},
		},
	}
	if err := drainForCompletion(t, prov, thinkingOnlyReq); err != nil {
		t.Fatalf("StreamChat thinking-only cache: %v", err)
	}
	mu.Lock()
	thinkingBody := bodies[len(bodies)-1]
	mu.Unlock()
	thinkingMessages := thinkingBody["messages"].([]any)
	thinkingBlocks := thinkingMessages[len(thinkingMessages)-1].(map[string]any)["content"].([]any)
	if _, ok := thinkingBlocks[0].(map[string]any)["cache_control"]; ok {
		t.Fatalf("trailing thinking block must never carry cache_control: %#v", thinkingBlocks[0])
	}
}

func TestGeminiForwardsInlineData(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		defer mu.Unlock()
		writeGeminiStream(w)
	}))
	defer srv.Close()

	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "google", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	imageBytes := []byte{9, 8, 7}
	pdfBytes := []byte("%PDF-1.4")
	req := chat.ChatRequest{
		ModelCode: "gemini-2.5-pro",
		Messages: []chat.ChatMessage{{
			Role: "user",
			Blocks: []chat.ChatBlock{
				{Type: protocol.BlockTypeText, Text: "read"},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "55555555-5555-5555-5555-555555555555",
					AttachmentMIMEType: "image/webp",
					AttachmentData:     imageBytes,
				},
				{
					Type:               protocol.BlockTypeAttachment,
					AttachmentID:       "66666666-6666-6666-6666-666666666666",
					AttachmentMIMEType: "application/pdf",
					AttachmentData:     pdfBytes,
				},
			},
		}},
	}
	if err := drainForCompletion(t, prov, req); err != nil {
		t.Fatalf("StreamChat: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	contents := body["contents"].([]any)
	parts := contents[0].(map[string]any)["parts"].([]any)
	if len(parts) != 3 {
		t.Fatalf("parts = %#v", parts)
	}
	imageInline := parts[1].(map[string]any)["inlineData"].(map[string]any)
	if imageInline["mimeType"] != "image/webp" || imageInline["data"] != base64.StdEncoding.EncodeToString(imageBytes) {
		t.Fatalf("image inlineData = %#v", imageInline)
	}
	pdfInline := parts[2].(map[string]any)["inlineData"].(map[string]any)
	if pdfInline["mimeType"] != "application/pdf" || pdfInline["data"] != base64.StdEncoding.EncodeToString(pdfBytes) {
		t.Fatalf("pdf inlineData = %#v", pdfInline)
	}
}

func TestAttachmentValidationCapsMIMEAndProviderRestrictions(t *testing.T) {
	block := func(id, mime string, data []byte) chat.ChatBlock {
		return chat.ChatBlock{
			Type:               protocol.BlockTypeAttachment,
			AttachmentID:       id,
			AttachmentMIMEType: mime,
			AttachmentData:     data,
		}
	}
	messages := func(blocks ...chat.ChatBlock) []chat.ChatMessage {
		return []chat.ChatMessage{{Role: "user", Blocks: blocks}}
	}
	small := chat.AttachmentLimits{MaxAttachmentBytes: 10, MaxTotalBytes: 15}

	if err := chat.ValidateAttachmentMessages(messages(block("", "", nil)), small); !errors.Is(err, chat.ErrInvalidRequest) {
		t.Fatalf("missing id/data error = %v, want ErrInvalidRequest", err)
	}
	if err := chat.ValidateAttachmentMessages(messages(block("id-1", "image/png", nil)), small); !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("empty bytes error = %v, want ErrUnsupportedAttachment", err)
	}
	if err := chat.ValidateAttachmentMessages(messages(block("id-1", "text/plain", []byte("hi"))), small); !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("unsupported MIME error = %v, want ErrUnsupportedAttachment", err)
	}
	if err := chat.ValidateAttachmentMessages(messages(block("id-1", "image/png", make([]byte, 11))), small); !errors.Is(err, chat.ErrAttachmentTooLarge) {
		t.Fatalf("per-attachment cap error = %v, want ErrAttachmentTooLarge", err)
	}
	two := messages(
		block("id-1", "image/png", make([]byte, 8)),
		block("id-2", "image/jpeg", make([]byte, 8)),
	)
	if err := chat.ValidateAttachmentMessages(two, small); !errors.Is(err, chat.ErrAttachmentTooLarge) {
		t.Fatalf("total cap error = %v, want ErrAttachmentTooLarge", err)
	}
	badName := block("id-1", "image/png", []byte{1})
	badName.AttachmentFilename = "../escape.png"
	if err := chat.ValidateAttachmentMessages(messages(badName), small); !errors.Is(err, chat.ErrAttachmentInvalid) {
		t.Fatalf("bad filename error = %v, want ErrAttachmentInvalid", err)
	}

	// Adapters enforce the default 20 MiB per-attachment cap.
	oversized := block("id-1", "image/png", make([]byte, chat.DefaultMaxAttachmentBytes+1))
	openAI, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "openai_compatible", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := openAI.StreamChat(context.Background(), chat.ChatRequest{ModelCode: "m", Messages: messages(oversized)}); !errors.Is(err, chat.ErrAttachmentTooLarge) {
		t.Fatalf("adapter oversized error = %v, want ErrAttachmentTooLarge", err)
	}

	anthropic, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "anthropic", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatalf("NewProvider anthropic: %v", err)
	}
	if _, err := anthropic.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode: "m",
		Messages: []chat.ChatMessage{{
			Role:   "assistant",
			Blocks: []chat.ChatBlock{block("id-1", "image/png", []byte{1})},
		}},
	}); !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("assistant attachment error = %v, want ErrUnsupportedAttachment", err)
	}

	ollama, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "ollama", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatalf("NewProvider ollama: %v", err)
	}
	if _, err := ollama.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode: "m",
		Messages:  messages(block("id-1", "image/png", []byte{1})),
	}); !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("ollama attachment error = %v, want ErrUnsupportedAttachment", err)
	}
}

func TestAttachmentErrorDoesNotLeakPayload(t *testing.T) {
	payload := []byte("SUPER-SECRET-PAYLOAD-BYTES")
	prov, err := chat.NewProvider(chat.ProviderConfig{ProviderType: "ollama", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	_, err = prov.StreamChat(context.Background(), chat.ChatRequest{
		ModelCode: "m",
		Messages: []chat.ChatMessage{{
			Role: "user",
			Blocks: []chat.ChatBlock{{
				Type:               protocol.BlockTypeAttachment,
				AttachmentID:       "id-1",
				AttachmentMIMEType: "image/png",
				AttachmentData:     payload,
			}},
		}},
	})
	if !errors.Is(err, chat.ErrUnsupportedAttachment) {
		t.Fatalf("error = %v, want ErrUnsupportedAttachment", err)
	}
	if strings.Contains(err.Error(), string(payload)) {
		t.Fatalf("error leaked payload bytes: %v", err)
	}
}
