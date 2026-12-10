package tagging

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestWorkerReconcileFallsBackToCreatedTrigger covers the startup backfill for
// lost post-commit hooks. The default policy only lists task.created, so an
// updated-trigger enqueue that returns no run must fall through to the created
// trigger, and a nil run id must not be counted.
func TestWorkerReconcileFallsBackToCreatedTrigger(t *testing.T) {
	recoverable := uuid.New()
	notApplicable := uuid.New()
	runID := uuid.New()
	store := &fakeStore{
		reconcileCandidates: []uuid.UUID{recoverable, notApplicable},
		enqueueResults: map[string]uuid.UUID{
			string(TriggerTaskCreated): runID,
		},
	}
	worker, err := NewWorker(WorkerConfig{Service: &Service{store: store}, Store: store, WorkerID: "reconcile"})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	n, err := worker.Reconcile(context.Background(), time.Now().Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if n != 2 {
		t.Fatalf("enqueued = %d, want 2 (both candidates fall back to task.created)", n)
	}

	store.enqueueResults = nil
	store.enqueueRunID = uuid.Nil
	n, err = worker.Reconcile(context.Background(), time.Now().Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if n != 0 {
		t.Fatalf("enqueued = %d, want 0 when no run is returned", n)
	}
}
