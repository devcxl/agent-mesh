package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	toolv1 "github.com/devcxl/agent-mesh/gen/proto/tool/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/orchestrator"
)

type taskChangeRecorder struct {
	mu     sync.Mutex
	events []recordedTaskChange
}

type recordedTaskChange struct {
	workspaceID uuid.UUID
	taskID      uuid.UUID
	trigger     string
}

func (r *taskChangeRecorder) TaskChanged(_ context.Context, workspaceID, taskID uuid.UUID, trigger string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedTaskChange{workspaceID: workspaceID, taskID: taskID, trigger: trigger})
}

func (r *taskChangeRecorder) snapshot() []recordedTaskChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedTaskChange(nil), r.events...)
}

func TestBuiltinTaskHooksEnqueueOnceIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedBuiltinFixture(t, sysPool)

	toolIDs := make(map[string]uuid.UUID, 2)
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		for _, key := range []string{"task_create", "task_update"} {
			if _, err := tx.Exec(ctx, `
				INSERT INTO tools (workspace_id, name, description, tool_type, risk_level, execution_target, builtin_key)
				VALUES (NULL, $1, $2, 'builtin', 'moderate', 'hub', $1)
				ON CONFLICT (builtin_key) WHERE builtin_key IS NOT NULL DO NOTHING`, key, key+" hook test"); err != nil {
				return err
			}
			var id uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT id FROM tools WHERE builtin_key = $1`, key).Scan(&id); err != nil {
				return err
			}
			toolIDs[key] = id
			if _, err := tx.Exec(ctx, `
				INSERT INTO agent_tools (agent_id, tool_id, approval_policy)
				VALUES ($1, $2, 'auto')
				ON CONFLICT (agent_id, tool_id) DO UPDATE SET approval_policy = 'auto'`,
				f.agentID, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed task tools: %v", err)
	}

	board, err := orchestrator.NewBoardService(appPool)
	if err != nil {
		t.Fatalf("new board: %v", err)
	}
	recorder := &taskChangeRecorder{}
	exec, err := NewExecutor(appPool, board, WithTaskChangeHook(recorder))
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	ctx := f.scopeCtx()

	createReq := connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId:      f.sessionID.String(),
		BuiltinKey:     "task_create",
		ArgumentsJson:  `{"title":"hook create","priority":"P1"}`,
		IdempotencyKey: "hook-create-1",
		FencingToken:   7,
	})
	created, err := exec.ExecuteBuiltin(ctx, createReq)
	if err != nil {
		t.Fatalf("task_create: %v", err)
	}
	events := recorder.snapshot()
	if len(events) != 1 {
		t.Fatalf("create hook events = %d, want 1", len(events))
	}
	if events[0].workspaceID != f.wsID || events[0].trigger != TaskChangeTriggerCreated {
		t.Fatalf("create hook event = %+v", events[0])
	}
	var createdTaskID string
	if err := extractJSONField(created.Msg.GetResultJson(), "task", "id", &createdTaskID); err != nil {
		t.Fatalf("decode created task: %v (body=%s)", err, created.Msg.GetResultJson())
	}
	if createdTaskID != events[0].taskID.String() {
		t.Fatalf("hook task %s != created %s", events[0].taskID, createdTaskID)
	}

	// Idempotent replay must not execute the handler again or fire the hook.
	replay, err := exec.ExecuteBuiltin(ctx, createReq)
	if err != nil {
		t.Fatalf("task_create replay: %v", err)
	}
	if !replay.Msg.GetDeduplicated() {
		t.Fatal("expected deduplicated create replay")
	}
	if len(recorder.snapshot()) != 1 {
		t.Fatalf("create replay fired hook: %+v", recorder.snapshot())
	}

	updateReq := connect.NewRequest(&toolv1.ExecuteBuiltinRequest{
		SessionId:      f.sessionID.String(),
		BuiltinKey:     "task_update",
		ArgumentsJson:  fmt.Sprintf(`{"task_id":%q,"title":"hook updated"}`, createdTaskID),
		IdempotencyKey: "hook-update-1",
		FencingToken:   7,
	})
	if _, err := exec.ExecuteBuiltin(ctx, updateReq); err != nil {
		t.Fatalf("task_update: %v", err)
	}
	events = recorder.snapshot()
	if len(events) != 2 {
		t.Fatalf("update hook events = %d, want 2", len(events))
	}
	if events[1].trigger != TaskChangeTriggerUpdated || events[1].taskID.String() != createdTaskID {
		t.Fatalf("update hook event = %+v", events[1])
	}
	if _, err := exec.ExecuteBuiltin(ctx, updateReq); err != nil {
		t.Fatalf("task_update replay: %v", err)
	}
	if len(recorder.snapshot()) != 2 {
		t.Fatalf("update replay fired hook: %+v", recorder.snapshot())
	}
}

func extractJSONField(raw, object, field string, out *string) error {
	var payload map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return err
	}
	inner, ok := payload[object]
	if !ok {
		return fmt.Errorf("missing %s", object)
	}
	value, ok := inner[field]
	if !ok {
		return fmt.Errorf("missing %s.%s", object, field)
	}
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("%s.%s is not a string", object, field)
	}
	*out = text
	return nil
}
