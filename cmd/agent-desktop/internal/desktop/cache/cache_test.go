package cache

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func testBoard() hubclient.BoardSnapshot {
	return hubclient.BoardSnapshot{
		WorkspaceID: "ws-1",
		BoardID:     "b1",
		BoardName:   "Board",
		Columns: []hubclient.BoardColumn{
			{ID: "c1", Name: "Ready", Category: "COLUMN_CATEGORY_READY"},
			{ID: "c2", Name: "Done", Category: "COLUMN_CATEGORY_DONE"},
		},
		Tasks: []hubclient.BoardTask{
			{ID: "t1", ColumnID: "c1", Title: "Fix login", Priority: "TASK_PRIORITY_P1"},
			{ID: "t2", ColumnID: "c2", Title: "Ship", Priority: "TASK_PRIORITY_P2"},
		},
	}
}

func TestSaveLoadBoardAndVersion(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.db")
	store, err := Open(path, Options{Now: func() time.Time { return time.Unix(100, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if v, err := store.SchemaVersion(ctx); err != nil || v != SchemaVersion {
		t.Fatalf("schema = %d, %v", v, err)
	}
	if err := store.SaveBoard(ctx, testBoard()); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadBoard(ctx, "ws-1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, testBoard()) {
		t.Fatalf("board mismatch:\n got %+v\nwant %+v", got, testBoard())
	}
	ids, err := store.ListWorkspaceIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "ws-1" {
		t.Fatalf("workspace ids = %+v, %v", ids, err)
	}
	tasks, err := store.ListTasks(ctx, "ws-1")
	if err != nil || len(tasks) != 2 || tasks[0].ID != "t1" {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
	if _, err := store.LoadBoard(ctx, "missing"); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("missing board error = %v", err)
	}
}

func TestApprovalsAndSessionCursor(t *testing.T) {
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "cache.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	items := []hubclient.Approval{{
		ID: "a1", WorkspaceID: "ws-1", SessionID: "s1", ToolName: "git push",
		Status: "APPROVAL_STATUS_PENDING", RiskReason: "push",
	}}
	if err := store.SaveApprovals(ctx, "ws-1", items); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadApprovals(ctx, "ws-1")
	if err != nil || len(got) != 1 || got[0].ToolName != "git push" {
		t.Fatalf("approvals = %+v, %v", got, err)
	}
	if err := store.SaveSessionCursor(ctx, "s1", "9:abc"); err != nil {
		t.Fatal(err)
	}
	cursor, err := store.LoadSessionCursor(ctx, "s1")
	if err != nil || cursor != "9:abc" {
		t.Fatalf("cursor = %q, %v", cursor, err)
	}
	if _, err := store.LoadSessionCursor(ctx, "none"); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("missing cursor error = %v", err)
	}
}

func TestReadOnlyRejectsWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.db")
	store, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveBoard(ctx, testBoard()); err != nil {
		t.Fatal(err)
	}
	store.Close()

	ro, err := Open(path, Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if !ro.ReadOnly() {
		t.Fatal("store should be read-only")
	}
	if _, err := ro.LoadBoard(ctx, "ws-1"); err != nil {
		t.Fatalf("read-only load: %v", err)
	}
	if err := ro.SaveBoard(ctx, testBoard()); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("write error = %v, want ErrReadOnly", err)
	}
	if err := ro.SaveSessionCursor(ctx, "s1", "1:a"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("cursor write error = %v", err)
	}
}

func TestSchemaTooNew(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cache.db")
	store, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if _, err := Open(path, Options{}); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("error = %v, want ErrSchemaTooNew", err)
	}
}

func TestClearRemovesAllCachedData(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDefault(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.SaveBoard(ctx, hubclient.BoardSnapshot{WorkspaceID: "ws-1", BoardID: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveApprovals(ctx, "ws-1", []hubclient.Approval{{ID: "a1"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSessionCursor(ctx, "s1", "2:x"); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.ListWorkspaceIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("boards = %v err %v", ids, err)
	}
	if items, err := store.LoadApprovals(ctx, "ws-1"); err != nil || len(items) != 0 {
		t.Fatalf("approvals = %+v err %v", items, err)
	}
	if cursor, err := store.LoadSessionCursor(ctx, "s1"); err == nil || cursor != "" {
		t.Fatalf("cursor = %q err %v", cursor, err)
	}
}
