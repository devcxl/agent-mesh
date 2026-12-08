package tagging

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

func TestTaggingCircuitBreakerPersistsAndDefers(t *testing.T) {
	h := newTaggingHarness(t)
	f := seedTaggingFixtures(t, h.sysPool)
	h.exec(t, `UPDATE tag_classification_policies
		SET requests_per_minute=10,
		    metadata='{"retry_attempts":1,"circuit_failure_threshold":2,"circuit_open_seconds":30}'
		WHERE id=$1`, f.policyID)
	h.service.adapters = adapterFactory(&fakeAdapter{kind: classify.KindOllama, err: &classify.Error{
		Kind: classify.ErrorUpstream, StatusCode: 503, Message: "provider down", Retryable: true,
	}})

	run1 := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	time.Sleep(2 * time.Millisecond)
	run2 := h.enqueue(t, f.task2ID, TriggerTaskCreated)
	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	// Retryable provider errors requeue the run, so both count as deferred
	// (not terminal failures).
	if stats.Claimed != 2 || stats.Deferred != 2 || stats.Failed != 0 {
		t.Fatalf("expected two requeued dispatches, got %+v", stats)
	}
	row1 := h.run(t, run1.RunID)
	row2 := h.run(t, run2.RunID)
	if row1.Status != "queued" || row2.Status != "queued" {
		t.Fatalf("retryable provider errors should requeue, got %s/%s", row1.Status, row2.Status)
	}
	if row1.ErrorCode == nil || *row1.ErrorCode != "provider_unavailable" {
		t.Fatalf("unexpected error code %v", row1.ErrorCode)
	}
	failures := h.count(t, `SELECT consecutive_failures FROM tag_classification_policies WHERE id=$1`, f.policyID)
	if failures < 2 {
		t.Fatalf("expected persisted consecutive failures >= 2, got %d", failures)
	}
	open := h.count(t, `SELECT count(*) FROM tag_classification_policies
		WHERE id=$1 AND circuit_open_until IS NOT NULL AND circuit_open_until > clock_timestamp()`, f.policyID)
	if open != 1 {
		t.Fatalf("expected the circuit to be open in the database")
	}

	// Backpressure is deferred, not failed: the claim increment is rolled back.
	run3 := h.enqueue(t, f.task3ID, TriggerTaskCreated)
	stats, err = h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Deferred < 1 || stats.Succeeded != 0 {
		t.Fatalf("expected deferrals while the circuit is open, got %+v", stats)
	}
	row3 := h.run(t, run3.RunID)
	if row3.Status != "queued" || row3.ErrorCode == nil || *row3.ErrorCode != "dispatch_deferred" {
		t.Fatalf("expected deferred queued run, got status=%s code=%v", row3.Status, row3.ErrorCode)
	}
	if row3.AttemptCount != 0 {
		t.Fatalf("deferral must not consume the attempt budget, got %d", row3.AttemptCount)
	}
}

func TestTaggingRateLimitIsPersisted(t *testing.T) {
	h := newTaggingHarness(t)
	f := seedTaggingFixtures(t, h.sysPool)
	h.exec(t, `UPDATE tag_classification_policies SET requests_per_minute=1 WHERE id=$1`, f.policyID)
	h.service.adapters = adapterFactory(&fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: f.tagBackend, TagName: "backend", Confidence: 0.9}},
	}})

	first := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	time.Sleep(2 * time.Millisecond)
	second := h.enqueue(t, f.task2ID, TriggerTaskCreated)
	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 2 || stats.Succeeded != 1 || stats.Deferred != 1 {
		t.Fatalf("unexpected stats %+v", stats)
	}
	dispatched := h.run(t, first.RunID)
	deferred := h.run(t, second.RunID)
	if dispatched.Status != "succeeded" || dispatched.LastHeartbeatAt.Valid == false {
		t.Fatalf("expected a dispatched run, got %s", dispatched.Status)
	}
	if deferred.Status != "queued" || deferred.AttemptCount != 0 {
		t.Fatalf("expected a deferred run, got %s attempt=%d", deferred.Status, deferred.AttemptCount)
	}

	// The window lives in the database: a fresh worker observes the same budget.
	freshStore := NewStore(h.appPool)
	freshService, err := NewService(ServiceConfig{
		Store: freshStore,
		Adapters: adapterFactory(&fakeAdapter{kind: classify.KindOllama, result: classify.Result{
			Suggestions: []classify.Suggestion{{TagID: f.tagBackend, TagName: "backend", Confidence: 0.9}},
		}}),
		LeaseSeconds: DefaultLeaseSeconds,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	freshWorker, err := NewWorker(WorkerConfig{Service: freshService, WorkerID: "tagging-it-fresh", Lease: time.Minute, BatchSize: 5})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	stats, err = freshWorker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("fresh ProcessOnce: %v", err)
	}
	if stats.Deferred != 1 || stats.Succeeded != 0 {
		t.Fatalf("fresh worker must honour the persisted rate limit, got %+v", stats)
	}
}

func TestTaggingReaperAndAttemptBudget(t *testing.T) {
	h := newTaggingHarness(t)
	f := seedTaggingFixtures(t, h.sysPool)
	h.service.adapters = adapterFactory(&fakeAdapter{kind: classify.KindOllama})
	run := h.enqueue(t, f.task1ID, TriggerTaskCreated)

	for attempt := 1; attempt <= 3; attempt++ {
		claimed, err := h.store.ClaimRuns(context.Background(), "tagging-reap-it", 1, DefaultLeaseSeconds)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim %d: n=%d err=%v", attempt, len(claimed), err)
		}
		if attempt == 1 {
			renewed, hbErr := h.store.Heartbeat(context.Background(), run.RunID, claimed[0].ClaimToken, DefaultLeaseSeconds)
			if hbErr != nil || !renewed {
				t.Fatalf("heartbeat: renewed=%v err=%v", renewed, hbErr)
			}
			forged, hbErr := h.store.Heartbeat(context.Background(), run.RunID, uuid.New(), DefaultLeaseSeconds)
			if hbErr != nil || forged {
				t.Fatalf("forged heartbeat must be rejected: renewed=%v err=%v", forged, hbErr)
			}
		}
		h.exec(t, `UPDATE tag_classification_runs
			SET claimed_at = clock_timestamp() - interval '2 minutes',
			    claim_expires_at = clock_timestamp() - interval '1 minute'
			WHERE id=$1`, run.RunID)
		if err := h.worker.Reap(context.Background()); err != nil {
			t.Fatalf("reap %d: %v", attempt, err)
		}
		row := h.run(t, run.RunID)
		if attempt < 3 {
			if row.Status != "queued" || row.AttemptCount != int32(attempt) {
				t.Fatalf("attempt %d: expected queued with attempt=%d, got %s attempt=%d",
					attempt, attempt, row.Status, row.AttemptCount)
			}
		} else if row.Status != "failed" || row.ErrorCode == nil || *row.ErrorCode != "max_attempts_exhausted" {
			t.Fatalf("expected max_attempts_exhausted, got status=%s code=%v", row.Status, row.ErrorCode)
		}
	}

	again := h.enqueue(t, f.task1ID, TriggerTaskUpdated)
	if again.Enqueued && again.RunID != run.RunID {
		t.Fatalf("failed v1 input must not create a new run, got %+v", again)
	}
	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 0 {
		t.Fatalf("terminal failed run must not be reclaimed, got %+v", stats)
	}
}

func TestTaggingStaleInputIsSkipped(t *testing.T) {
	h := newTaggingHarness(t)
	f := seedTaggingFixtures(t, h.sysPool)
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: f.tagBackend, TagName: "backend", Confidence: 0.9}},
	}}
	adapter.hook = func(classify.Request) error {
		// Simulate a concurrent edit between claim and completion.
		h.exec(t, `UPDATE tasks SET description=$2 WHERE id=$1`, f.task1ID, "edited while classifying")
		return nil
	}
	h.service.adapters = adapterFactory(adapter)

	run := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Skipped != 1 {
		t.Fatalf("expected one skipped run, got %+v", stats)
	}
	row := h.run(t, run.RunID)
	if row.Status != "skipped" || row.ErrorCode == nil || *row.ErrorCode != "stale_input" {
		t.Fatalf("expected skipped(stale_input), got %s %v", row.Status, row.ErrorCode)
	}
	if links := h.count(t, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.task1ID); links != 0 {
		t.Fatalf("stale result must not write links, got %d", links)
	}
	if events := h.count(t, `SELECT count(*) FROM task_events WHERE task_id=$1`, f.task1ID); events != 0 {
		t.Fatalf("stale result must not write events, got %d", events)
	}
}

func TestTaggingVocabularyChangeDoesNotAutoEnqueue(t *testing.T) {
	h := newTaggingHarness(t, &fakeAdapter{kind: classify.KindOllama})
	f := seedTaggingFixtures(t, h.sysPool)
	before := h.count(t, `SELECT count(*) FROM tag_classification_runs WHERE workspace_id=$1`, f.workspaceID)
	versionBefore := h.count(t, `SELECT tag_vocab_version FROM workspaces WHERE id=$1`, f.workspaceID)

	h.exec(t, `INSERT INTO task_tags (workspace_id, name, description) VALUES ($1, 'infra', '基础设施')`, f.workspaceID)

	versionAfter := h.count(t, `SELECT tag_vocab_version FROM workspaces WHERE id=$1`, f.workspaceID)
	if versionAfter <= versionBefore {
		t.Fatalf("expected tag_vocab_version to increase, %d -> %d", versionBefore, versionAfter)
	}
	if after := h.count(t, `SELECT count(*) FROM tag_classification_runs WHERE workspace_id=$1`, f.workspaceID); after != before {
		t.Fatalf("vocabulary change must not auto-enqueue runs, %d -> %d", before, after)
	}
	stats, err := h.worker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if stats.Claimed != 0 {
		t.Fatalf("vocabulary change must not create claimable work, got %+v", stats)
	}

	// A new event still enqueues against the new vocabulary hash.
	run := h.enqueue(t, f.task1ID, TriggerTaskCreated)
	if !run.Enqueued {
		t.Fatalf("expected a new event to enqueue after vocabulary change")
	}
}

func TestTaggingEnqueueGuards(t *testing.T) {
	h := newTaggingHarness(t, &fakeAdapter{kind: classify.KindOllama})
	f := seedTaggingFixtures(t, h.sysPool)

	if _, err := h.service.Enqueue(context.Background(), uuid.Nil, TriggerTaskCreated); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected nil task rejection, got %v", err)
	}
	h.exec(t, `UPDATE tasks SET archived_at = now() WHERE id=$1`, f.task1ID)
	if result := h.enqueue(t, f.task1ID, TriggerTaskCreated); result.Enqueued {
		t.Fatalf("archived task must not enqueue")
	}
	h.exec(t, `UPDATE tag_classification_policies SET is_enabled=false WHERE id=$1`, f.policyID)
	if result := h.enqueue(t, f.task2ID, TriggerTaskCreated); result.Enqueued {
		t.Fatalf("disabled policy must not enqueue")
	}
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
