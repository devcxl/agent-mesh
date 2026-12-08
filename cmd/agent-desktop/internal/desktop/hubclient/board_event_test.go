package hubclient

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

func TestDecodeBoardDeltaUpsertTyped(t *testing.T) {
	payload, err := protojson.Marshal(&taskv1.SubscribeBoardEventsResponse{
		EventId: "1:a",
		Payload: &taskv1.SubscribeBoardEventsResponse_TaskUpserted{
			TaskUpserted: &taskv1.TaskUpsertedEvent{Task: &taskv1.Task{Id: "t1", ColumnId: "c1", Title: "Fix"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ev, snap, err := decodeBoardDelta(payload)
	if err != nil || snap != nil {
		t.Fatalf("decode = %v, snap=%v", err, snap)
	}
	if ev.Kind != "task.upserted" || ev.Task == nil || ev.Task.GetId() != "t1" || ev.EventID != "1:a" {
		t.Fatalf("event = %+v", ev)
	}
}

func TestDecodeBoardDeltaMovedLegacyShape(t *testing.T) {
	// The gateway has shipped both dotted type wrappers and snake_case type
	// names; task_moved must decode without relying on the oneof envelope.
	payload := []byte(`{"type":"task_moved","data":{"task_id":"t1","from_column_id":"c1","to_column_id":"c2","position":"1500.0000000000"}}`)
	ev, _, err := decodeBoardDelta(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != "task.moved" || ev.Move == nil {
		t.Fatalf("event = %+v", ev)
	}
	if ev.Move.TaskID != "t1" || ev.Move.FromColumnID != "c1" || ev.Move.ToColumnID != "c2" || ev.Move.Position != "1500.0000000000" {
		t.Fatalf("move = %+v", ev.Move)
	}
}

func TestDecodeBoardDeltaUpsertLegacyShape(t *testing.T) {
	payload := []byte(`{"type":"task.upserted","data":{"task":{"id":"t2","column_id":"c1","title":"Ship"}}}`)
	ev, _, err := decodeBoardDelta(payload)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Task == nil || ev.Task.GetId() != "t2" {
		t.Fatalf("event = %+v", ev)
	}
}
