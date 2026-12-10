package hubclient

import (
	"testing"
	"time"
)

func TestMergeBoardSnapshotKeepsRichFields(t *testing.T) {
	updated := time.Unix(1700000000, 0)
	prev := BoardSnapshot{
		WorkspaceID: "ws-1",
		BoardID:     "b1",
		BoardName:   "Delivery",
		Columns:     []BoardColumn{{ID: "c1", Name: "Ready", WIPLimit: 2, WIPCount: 1}},
		Tasks: []BoardTask{{
			ID: "t1", ColumnID: "c1", Title: "Fix", Priority: "TASK_PRIORITY_P1",
			Position: "1000.0000000000", Description: "details",
			ActiveSessionID: "s-old", ReviewNote: "needs tests",
			AssigneeAgentID: "agent-1", WorktreeID: "wt-1", ParentTaskID: "p1",
			PreferredDeviceID: "dev-1", Tags: []TaskTag{{ID: "tag-1", Name: "bug"}},
			UpdatedAt: updated,
		}},
		Tags: []TaskTag{{ID: "tag-1", Name: "bug"}},
	}
	next := BoardSnapshot{
		Sparse:      true,
		WorkspaceID: "ws-1",
		Columns:     []BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:       []BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix v2", Priority: "TASK_PRIORITY_P0"}},
	}
	out := MergeBoardSnapshot(prev, next)
	if out.Sparse {
		t.Fatal("merged snapshot must be treated as rich")
	}
	if out.BoardID != "b1" || out.BoardName != "Delivery" {
		t.Fatalf("board metadata lost: %+v", out)
	}
	if len(out.Columns) != 1 || out.Columns[0].WIPLimit != 2 || out.Columns[0].WIPCount != 1 {
		t.Fatalf("WIP lost: %+v", out.Columns)
	}
	if len(out.Tags) != 1 || out.Tags[0].ID != "tag-1" {
		t.Fatalf("tag vocabulary lost: %+v", out.Tags)
	}
	task := out.Tasks[0]
	if task.Title != "Fix v2" || task.Priority != "TASK_PRIORITY_P0" {
		t.Fatalf("snapshot-authoritative fields not applied: %+v", task)
	}
	if task.Position != "1000.0000000000" || task.Description != "details" ||
		task.AssigneeAgentID != "agent-1" || task.WorktreeID != "wt-1" ||
		task.ParentTaskID != "p1" || task.PreferredDeviceID != "dev-1" ||
		len(task.Tags) != 1 || !task.UpdatedAt.Equal(updated) {
		t.Fatalf("rich fields lost: %+v", task)
	}
	if task.ActiveSessionID != "" || task.ReviewNote != "" {
		t.Fatalf("cleared authoritative fields resurrected: %+v", task)
	}
}

func TestMergeBoardSnapshotRichReplaces(t *testing.T) {
	prev := BoardSnapshot{Columns: []BoardColumn{{ID: "c1", WIPLimit: 3}}}
	next := BoardSnapshot{Columns: []BoardColumn{{ID: "c1"}}}
	out := MergeBoardSnapshot(prev, next)
	if out.Columns[0].WIPLimit != 0 {
		t.Fatalf("rich snapshot must replace, got %+v", out.Columns[0])
	}
}
