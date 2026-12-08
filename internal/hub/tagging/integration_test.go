package tagging

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

type taggingFixture struct {
	userID      uuid.UUID
	workspaceID uuid.UUID
	boardID     uuid.UUID
	columnAID   uuid.UUID
	columnBID   uuid.UUID
	task1ID     uuid.UUID
	task2ID     uuid.UUID
	task3ID     uuid.UUID
	task4ID     uuid.UUID
	task5ID     uuid.UUID
	policyID    uuid.UUID
	providerID  uuid.UUID
	modelID     uuid.UUID
	tagBackend  uuid.UUID
	tagFront    uuid.UUID
	tagPayment  uuid.UUID
}

func seedTaggingFixtures(t *testing.T, sysPool *pgxpool.Pool) *taggingFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	token := uuid.NewString()
	f := &taggingFixture{
		userID:      uuid.New(),
		workspaceID: uuid.New(),
		boardID:     uuid.New(),
		columnAID:   uuid.New(),
		columnBID:   uuid.New(),
		task1ID:     uuid.New(),
		task2ID:     uuid.New(),
		task3ID:     uuid.New(),
		task4ID:     uuid.New(),
		task5ID:     uuid.New(),
		policyID:    uuid.New(),
		providerID:  uuid.New(),
		modelID:     uuid.New(),
		tagBackend:  uuid.New(),
		tagFront:    uuid.New(),
		tagPayment:  uuid.New(),
	}

	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Tagging User')`,
			f.userID, "tagging-"+token+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO workspaces (id, name, owner_user_id) VALUES ($1, $2, $3)`,
			f.workspaceID, "tagging-ws-"+token, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO task_boards (id, workspace_id, name) VALUES ($1, $2, $3)`,
			f.boardID, f.workspaceID, "board-"+token); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO task_columns (id, board_id, name, category, position, is_default) VALUES
				($1, $3, 'Ready', 'ready', 1, true),
				($2, $3, 'Done', 'done', 2, false)`,
			f.columnAID, f.columnBID, f.boardID); err != nil {
			return err
		}
		for i, taskID := range []uuid.UUID{f.task1ID, f.task2ID, f.task3ID, f.task4ID, f.task5ID} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO tasks (id, board_id, column_id, title, description, priority, position)
				 VALUES ($1, $2, $3, $4, $5, 'P2', $6)`,
				taskID, f.boardID, f.columnAID,
				fmt.Sprintf("Task %d %s", i+1, token[:8]),
				"Implement OAuth callback for the web client", i+1); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO task_tags (id, workspace_id, name, description) VALUES
				($1, $4, 'backend', '服务端 API 与数据库'),
				($2, $4, 'frontend', '前端 UI 与交互'),
				($3, $4, 'payments', '支付与结算')`,
			f.tagBackend, f.tagFront, f.tagPayment, f.workspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO model_providers (id, name, provider_type, base_url, is_enabled)
			 VALUES ($1, $2, 'ollama', 'http://127.0.0.1:1', true)`,
			f.providerID, "tagging-provider-"+token); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO models (id, provider_id, model_code, display_name, context_window, max_output_tokens)
			 VALUES ($1, $2, $3, 'Tagging Test Model', 8192, 256)`,
			f.modelID, f.providerID, "tagging-model-"+token); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO tag_classification_policies (
				id, workspace_id, is_enabled, classifier_kind, strategy, model_id,
				trigger_events, min_confidence, max_tags, auto_apply,
				allow_new_tag_suggestions, metadata
			) VALUES (
				$1, $2, true, 'llm_structured', 'json_multi_label', $3,
				'{task.created,task.updated}', 0.600, 5, true, false, '{}'
			)`,
			f.policyID, f.workspaceID, f.modelID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed tagging fixtures: %v", err)
	}
	// Claim is global (SKIP LOCKED across workspaces); every test must remove
	// its queue rows so a later test never drains an earlier fixture.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		if err := db.WithSystemTx(cleanupCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id=$1`, f.workspaceID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM users WHERE id=$1`, f.userID)
			return err
		}); err != nil {
			t.Logf("cleanup tagging fixtures: %v", err)
		}
	})
	return f
}

type taggingHarness struct {
	sysPool *pgxpool.Pool
	appPool *pgxpool.Pool
	store   Store
	service *Service
	worker  *Worker
}

func newTaggingHarness(t *testing.T, adapters ...classify.Adapter) *taggingHarness {
	t.Helper()
	sysPool, appPool := db.OpenTestPools(t)
	// The claim function is global across workspaces, and this disposable
	// database may hold rows from earlier package runs. Purge the queue first so
	// each test only ever sees its own fixture. No other package writes these
	// tables.
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM tag_classification_runs`)
		return err
	}); err != nil {
		t.Fatalf("purge tagging queue: %v", err)
	}
	store := NewStore(appPool)
	service, err := NewService(ServiceConfig{
		Store:        store,
		Adapters:     adapterFactory(adapters...),
		LeaseSeconds: DefaultLeaseSeconds,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	worker, err := NewWorker(WorkerConfig{
		Service:   service,
		WorkerID:  "tagging-it-" + uuid.NewString()[:8],
		Lease:     time.Minute,
		BatchSize: 10,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	return &taggingHarness{sysPool: sysPool, appPool: appPool, store: store, service: service, worker: worker}
}

func (h *taggingHarness) run(t *testing.T, runID uuid.UUID) db.TagClassificationRun {
	t.Helper()
	var run db.TagClassificationRun
	err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		row, err := db.New(tx).TaggingRunByID(ctx, uuidToPG(runID))
		if err != nil {
			return err
		}
		run = row
		return nil
	})
	if err != nil {
		t.Fatalf("load run %s: %v", runID, err)
	}
	return run
}

func (h *taggingHarness) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var value int64
	err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&value)
	})
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	return value
}

func (h *taggingHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	err := db.WithSystemTx(context.Background(), h.sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	})
	if err != nil {
		t.Fatalf("exec query: %v", err)
	}
}

func (h *taggingHarness) enqueue(t *testing.T, taskID uuid.UUID, trigger Trigger) EnqueueResult {
	t.Helper()
	result, err := h.service.Enqueue(context.Background(), taskID, trigger)
	if err != nil {
		t.Fatalf("Enqueue(%s): %v", trigger, err)
	}
	return result
}

func suggestionsHaveTag(t *testing.T, raw []byte, tagName string) bool {
	t.Helper()
	var entries []struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("decode suggestions: %v", err)
	}
	for _, entry := range entries {
		if entry.TagName == tagName {
			return true
		}
	}
	return false
}

func TestTaggingEndToEndQueueAndCompletion(t *testing.T) {
	adapter := &fakeAdapter{kind: classify.KindOllama}
	h := newTaggingHarness(t, adapter)
	f := seedTaggingFixtures(t, h.sysPool)
	adapter.result = classify.Result{
		Suggestions: []classify.Suggestion{
			{TagID: f.tagBackend, TagName: "backend", Confidence: 0.93, Reason: "API"},
			{TagID: f.tagFront, TagName: "frontend", Confidence: 0.71, Reason: "UI"},
		},
		TokenUsage: classify.TokenUsage{InputTokens: 40, OutputTokens: 5},
		Latency:    15 * time.Millisecond,
	}

	first := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	if !first.Enqueued || first.RunID == uuid.Nil {
		t.Fatalf("expected enqueue, got %+v", first)
	}
	repeat := h.enqueue(t, f.task1ID, TriggerTaskUpdated)
	if !repeat.Enqueued || repeat.RunID != first.RunID {
		t.Fatalf("expected idempotent enqueue returning %s, got %+v", first.RunID, repeat)
	}
	manual := h.enqueue(t, f.task1ID, TriggerManual)
	if manual.Enqueued {
		t.Fatalf("trigger not in trigger_events must not enqueue")
	}

	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 1 || stats.Succeeded != 1 {
		t.Fatalf("unexpected stats %+v", stats)
	}

	run := h.run(t, first.RunID)
	if run.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %s (%s)", run.Status, derefString(run.Error))
	}
	if len(run.AppliedTagIds) != 2 {
		t.Fatalf("expected 2 applied tags, got %d", len(run.AppliedTagIds))
	}
	if run.ModelID.Valid == false || uuid.UUID(run.ModelID.Bytes) != f.modelID {
		t.Fatalf("expected model id persisted")
	}
	if !suggestionsHaveTag(t, run.Suggestions, "backend") || !suggestionsHaveTag(t, run.Suggestions, "frontend") {
		t.Fatalf("suggestions missing tags: %s", string(run.Suggestions))
	}
	if links := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1 AND source='classifier'`, f.task1ID); links != 2 {
		t.Fatalf("expected 2 classifier links, got %d", links)
	}
	if events := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='classification_applied'`, f.task1ID); events != 1 {
		t.Fatalf("expected classification_applied event, got %d", events)
	}
	if failures := h.count(t, `SELECT consecutive_failures FROM tag_classification_policies WHERE id=$1`, f.policyID); failures != 0 {
		t.Fatalf("expected circuit closed, got %d failures", failures)
	}

	// Terminal v1 input is never claimed again, even after a repeat event.
	stats, err = h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 0 {
		t.Fatalf("terminal run was reclaimed: %+v", stats)
	}

	// A real content change produces a new v1 input and a new run.
	h.exec(t, `UPDATE tasks SET title=$2 WHERE id=$1`, f.task1ID, "Task 1 edited: OAuth + MFA")
	changed := h.enqueue(t, f.task1ID, TriggerTaskUpdated)
	if !changed.Enqueued || changed.RunID == first.RunID {
		t.Fatalf("content change should create a new run, got %+v", changed)
	}
}

func TestTaggingDismissalsAndManualReview(t *testing.T) {
	h := newTaggingHarness(t)
	f := seedTaggingFixtures(t, h.sysPool)
	h.service.adapters = adapterFactory(&fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{
			{TagID: f.tagBackend, TagName: "backend", Confidence: 0.95},
			{TagID: f.tagFront, TagName: "frontend", Confidence: 0.8},
		},
	}})
	h.exec(t, `INSERT INTO task_tag_dismissals (workspace_id, task_id, tag_id) VALUES ($1, $2, $3)`,
		f.workspaceID, f.task1ID, f.tagBackend)

	run := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	if _, err := h.worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	row := h.run(t, run.RunID)
	if row.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %s", row.Status)
	}
	if suggestionsHaveTag(t, row.Suggestions, "backend") {
		t.Fatalf("dismissed tag must not be re-suggested: %s", string(row.Suggestions))
	}
	if !suggestionsHaveTag(t, row.Suggestions, "frontend") {
		t.Fatalf("expected frontend suggestion: %s", string(row.Suggestions))
	}
	if len(row.AppliedTagIds) != 1 || uuid.UUID(row.AppliedTagIds[0].Bytes) != f.tagFront {
		t.Fatalf("expected only frontend applied, got %v", row.AppliedTagIds)
	}

	// auto_apply=false keeps suggestions as review-only drafts.
	h.exec(t, `UPDATE tag_classification_policies SET auto_apply=false WHERE id=$1`, f.policyID)
	run2 := h.enqueue(t, f.task2ID, TriggerTaskCreated)
	if _, err := h.worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	row2 := h.run(t, run2.RunID)
	if row2.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %s", row2.Status)
	}
	if len(row2.AppliedTagIds) != 0 {
		t.Fatalf("auto_apply=false must not apply tags, got %v", row2.AppliedTagIds)
	}
	if links := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.task2ID); links != 0 {
		t.Fatalf("auto_apply=false must not write links, got %d", links)
	}
	if !suggestionsHaveTag(t, row2.Suggestions, "backend") {
		t.Fatalf("expected review suggestions to be persisted: %s", string(row2.Suggestions))
	}
}
