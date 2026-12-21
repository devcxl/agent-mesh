package hubclient

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDecodeTaskGraphBoardEventDependenciesChanged(t *testing.T) {
	payload := json.RawMessage(`{
		"type":"task_dependencies_changed",
		"data":{
			"workspace_id":"ws-1",
			"task_id":"t-2",
			"change":"added",
			"added_dependencies":[{"task_id":"t-1","title":"Prepare","column_id":"c-1","column_category":"ready"}],
			"dependencies":[{"task_id":"t-1","title":"Prepare","column_id":"c-1","column_category":"ready"}],
			"edge_count":1,
			"graph_version":"abc123",
			"actor":{"actor_type":"ACTOR_TYPE_USER","user_id":"u-1"},
			"created_at":"2026-12-09T01:02:03.000000004Z"
		}
	}`)
	event, snap, err := decodeBoardDelta(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap != nil {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if event.Kind != BoardKindDependenciesChanged {
		t.Fatalf("kind = %q", event.Kind)
	}
	deps := event.Deps
	if deps == nil {
		t.Fatal("nil deps payload")
	}
	if deps.TaskID != "t-2" || deps.Change != "added" || deps.EdgeCount != 1 || deps.GraphVersion != "abc123" {
		t.Fatalf("deps = %+v", deps)
	}
	if len(deps.Added) != 1 || deps.Added[0].TaskID != "t-1" || deps.Added[0].Title != "Prepare" {
		t.Fatalf("added = %+v", deps.Added)
	}
	if deps.Actor.UserID != "u-1" || deps.CreatedAt.IsZero() {
		t.Fatalf("actor/created_at = %+v %v", deps.Actor, deps.CreatedAt)
	}
	if !deps.Affects("t-2") || !deps.Affects("t-1") || deps.Affects("t-9") {
		t.Fatalf("Affects predicate wrong for %+v", deps)
	}
}

func TestDecodeTaskGraphBoardEventReviewRejected(t *testing.T) {
	payload := json.RawMessage(`{"type":"task_review_rejected","data":{
		"workspace_id":"ws-1","task_id":"t-2","parent_task_id":"t-1",
		"review_note":"add tests","actor":{"actor_type":"ACTOR_TYPE_AGENT","device_id":"d-1"},
		"created_at":"2026-12-09T01:02:03Z"}}`)
	event, _, err := decodeBoardDelta(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if event.Kind != BoardKindReviewRejected || event.Deps == nil {
		t.Fatalf("event = %+v", event)
	}
	if event.Deps.ReviewNote != "add tests" || event.Deps.ParentTaskID != "t-1" {
		t.Fatalf("deps = %+v", event.Deps)
	}
	if !event.Deps.Affects("t-1") {
		t.Fatal("parent should be affected")
	}
	if !event.Deps.CreatedAt.Equal(time.Date(2026, 12, 9, 1, 2, 3, 0, time.UTC)) {
		t.Fatalf("created_at = %v", event.Deps.CreatedAt)
	}
}

func TestDecodeTaskGraphBoardEventIgnoresUnknownKind(t *testing.T) {
	payload := json.RawMessage(`{"type":"task_something_else","data":{"task_id":"t-1"}}`)
	event, _, err := decodeBoardDelta(payload)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if event.Deps != nil {
		t.Fatalf("unknown kind decoded deps: %+v", event.Deps)
	}
}
