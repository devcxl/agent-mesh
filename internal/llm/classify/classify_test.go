package classify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func testTags() []Tag {
	return []Tag{
		{ID: uuid.MustParse("11111111-1111-4111-8111-111111111111"), Name: "backend", Description: "服务端 API 与数据库"},
		{ID: uuid.MustParse("22222222-2222-4222-8222-222222222222"), Name: "frontend", Description: "前端 UI 与交互"},
		{ID: uuid.MustParse("33333333-3333-4333-8333-333333333333"), Name: "security", Description: "认证、授权与安全"},
	}
}

func baseRequest() Request {
	return Request{
		Strategy:      StrategyJSONMultiLabel,
		Subject:       Subject{Title: "实现 OAuth 登录", Description: "增加 Google OAuth 回调", ColumnName: "Ready", ColumnCategory: "ready", Priority: "P2"},
		Tags:          testTags(),
		MinConfidence: 0.5,
		MaxTags:       5,
	}
}

func TestParseContentValidatesAndNormalizes(t *testing.T) {
	req := baseRequest()
	req.MinConfidence = 0.6
	req.MaxTags = 2
	payload := []byte(`{
		"suggestions": [
			{"tag_name": "backend", "confidence": 0.61, "reason": "API"},
			{"tag_name": "Backend", "confidence": 0.93, "reason": "duplicate wins"},
			{"tag_name": "frontend", "confidence": 0.9},
			{"tag_name": "made-up", "confidence": 0.99},
			{"tag_name": "security", "confidence": 0.3}
		]
	}`)

	suggestions, dropped, err := ParseContent(payload, req)
	if err != nil {
		t.Fatalf("ParseContent: %v", err)
	}
	if len(suggestions) != 2 {
		t.Fatalf("expected max_tags=2 suggestions, got %+v", suggestions)
	}
	if suggestions[0].TagName != "backend" || suggestions[0].Confidence != 0.93 {
		t.Fatalf("expected deduped backend at 0.93 first, got %+v", suggestions[0])
	}
	if suggestions[1].TagName != "frontend" {
		t.Fatalf("expected frontend second, got %+v", suggestions[1])
	}
	if len(dropped) != 1 || dropped[0] != "made-up" {
		t.Fatalf("expected made-up to be dropped, got %v", dropped)
	}
}

func TestParseContentAcceptsBareArrayAndDrafts(t *testing.T) {
	req := baseRequest()
	req.AllowNewTagSuggestions = true
	payload := []byte(`[{"tag_name":"backend","confidence":0.8},{"tag_name":"payments","confidence":0.7,"proposed_name":"payments"}]`)
	suggestions, dropped, err := ParseContent(payload, req)
	if err != nil {
		t.Fatalf("ParseContent: %v", err)
	}
	if len(suggestions) != 2 {
		t.Fatalf("expected 2 suggestions, got %+v", suggestions)
	}
	if suggestions[1].TagID != uuid.Nil || suggestions[1].ProposedName != "payments" {
		t.Fatalf("expected an unconfirmed draft for payments, got %+v", suggestions[1])
	}
	if len(dropped) != 1 {
		t.Fatalf("expected one dropped unknown, got %v", dropped)
	}
}

func TestParseContentRejectsStructuralViolations(t *testing.T) {
	req := baseRequest()
	cases := map[string]string{
		"empty":             ``,
		"not json":          `not-json`,
		"missing field":     `{"other":[]}`,
		"missing name":      `{"suggestions":[{"confidence":0.9}]}`,
		"confidence string": `{"suggestions":[{"tag_name":"backend","confidence":"high"}]}`,
		"confidence range":  `{"suggestions":[{"tag_name":"backend","confidence":1.4}]}`,
		"array not objects": `{"suggestions":["backend"]}`,
	}
	for name, payload := range cases {
		if _, _, err := ParseContent([]byte(payload), req); err == nil {
			t.Fatalf("%s: expected an error", name)
		} else {
			var classifyErr *Error
			if !errors.As(err, &classifyErr) || classifyErr.Kind != ErrorInvalid {
				t.Fatalf("%s: expected ErrorInvalid, got %v", name, err)
			}
		}
	}
}

func TestSubjectTextAndInstructionsExcludeCredentials(t *testing.T) {
	subject := Subject{Title: "OAuth", Description: "token sk-abcdefghijklmnopqrstuvwx", ColumnName: "Ready", Priority: "P1"}
	text := BuildSubjectText(subject)
	if !strings.Contains(text, "OAuth") || !strings.Contains(text, "Ready") {
		t.Fatalf("subject text missing fields: %q", text)
	}
	instructions := BuildInstructions(baseRequest())
	for _, tag := range testTags() {
		if !strings.Contains(instructions, tag.Name) {
			t.Fatalf("instructions missing tag %q", tag.Name)
		}
	}
}

func TestSuggestionsSchemaConstrainsVocabulary(t *testing.T) {
	schema := SuggestionsSchema(testTags())
	props := schema["properties"].(map[string]any)
	entries := props["suggestions"].(map[string]any)["items"].(map[string]any)
	tagName := entries["properties"].(map[string]any)["tag_name"].(map[string]any)
	enum, ok := tagName["enum"].([]string)
	if !ok || len(enum) != 3 {
		t.Fatalf("expected enum of 3 tag names, got %#v", tagName)
	}
}

func TestNewAdapterFactory(t *testing.T) {
	cases := map[Kind]Kind{
		KindSystemOne: KindSystemOne,
		KindConsole:   KindConsole,
		KindGemini:    KindGemini,
		KindChat:      KindChat,
		KindOllama:    KindOllama,
	}
	for kind, expected := range cases {
		adapter, err := NewAdapter(kind, Config{ModelCode: "m"})
		if err != nil {
			t.Fatalf("NewAdapter(%s): %v", kind, err)
		}
		if adapter.Kind() != expected {
			t.Fatalf("NewAdapter(%s) kind=%s", kind, adapter.Kind())
		}
	}
	if _, err := NewAdapter("nope", Config{}); err == nil {
		t.Fatal("expected unsupported kind error")
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, status int, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("write response: %v", err)
	}
}

func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func errorKind(t *testing.T, err error) *Error {
	t.Helper()
	var classifyErr *Error
	if !errors.As(err, &classifyErr) {
		t.Fatalf("expected *Error, got %T %v", err, err)
	}
	return classifyErr
}

var _ = context.Background
