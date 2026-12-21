package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

func newTestService(t *testing.T, store Store, adapters AdapterFactory) *Service {
	t.Helper()
	service, err := NewService(ServiceConfig{
		Store:        store,
		Adapters:     adapters,
		LeaseSeconds: DefaultLeaseSeconds,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return service
}

func allowedStore(t *testing.T) *fakeStore {
	t.Helper()
	store := &fakeStore{
		policy:         testPolicy(),
		models:         testModels(),
		vocab:          testVocabulary(),
		dismissed:      map[uuid.UUID]struct{}{},
		admission:      Admission{Allowed: true, RecentDispatches: 1, RequestsPerMinute: 30},
		completeResult: &CompleteResult{Completed: true, AppliedTagIDs: []uuid.UUID{tagBackend}},
	}
	return store
}

func TestEnqueueDelegatesToPermanentQueue(t *testing.T) {
	store := &fakeStore{enqueueRunID: uuid.New()}
	service := newTestService(t, store, adapterFactory(&fakeAdapter{kind: classify.KindOllama}))

	result, err := service.Enqueue(context.Background(), taskA, TriggerTaskCreated)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if !result.Enqueued || result.RunID != store.enqueueRunID {
		t.Fatalf("unexpected result %+v", result)
	}
	if store.enqueuedTask != taskA || store.enqueuedTrigger != string(TriggerTaskCreated) {
		t.Fatalf("unexpected enqueue args task=%s trigger=%s", store.enqueuedTask, store.enqueuedTrigger)
	}

	store.enqueueRunID = uuid.Nil
	skipped, err := service.Enqueue(context.Background(), taskA, TriggerTaskUpdated)
	if err != nil || skipped.Enqueued {
		t.Fatalf("expected not-applicable enqueue, got %+v err=%v", skipped, err)
	}

	if _, err := service.Enqueue(context.Background(), uuid.Nil, TriggerTaskCreated); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid input for nil task, got %v", err)
	}
	if _, err := service.Enqueue(context.Background(), taskA, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid input for empty trigger, got %v", err)
	}
}

func TestClassifyRunRecordsRunsAndCost(t *testing.T) {
	store := allowedStore(t)
	models := store.models
	models[0].Pricing = modelcatalog.ModelPricingMicros{InputUSD: 1_000_000, OutputUSD: 2_000_000}
	store.models = models
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: tagBackend, TagName: "backend", Confidence: 0.9}},
		TokenUsage:  classify.TokenUsage{InputTokens: 10, OutputTokens: 4},
	}}
	metrics := &fakeTaggingMetrics{}
	service, err := NewService(ServiceConfig{
		Store:        store,
		Adapters:     adapterFactory(adapter),
		LeaseSeconds: DefaultLeaseSeconds,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		Metrics:      metrics,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("ClassifyRun: outcome=%s err=%v", outcome, err)
	}

	_, runs, costs := metrics.snapshot()
	if len(runs) != 1 || runs[0] != "llama3:8b/succeeded" {
		t.Fatalf("runs = %v, want [llama3:8b/succeeded]", runs)
	}
	if len(costs) != 1 {
		t.Fatalf("costs = %v, want one cost sample", costs)
	}
	const wantCost = 0.000018 // 10*$1/M + 4*$2/M
	if diff := costs[0] - wantCost; diff < -1e-12 || diff > 1e-12 {
		t.Fatalf("cost = %v, want %v", costs[0], wantCost)
	}
}

func TestWorkerRunReapsPeriodically(t *testing.T) {
	store := allowedStore(t)
	worker, err := NewWorker(WorkerConfig{
		Service:      newTestService(t, store, adapterFactory(&fakeAdapter{kind: classify.KindOllama})),
		Interval:     10 * time.Millisecond,
		ReapInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_ = worker.Run(ctx)

	store.mu.Lock()
	reaps := store.reapCalls
	store.mu.Unlock()
	if reaps < 2 {
		t.Fatalf("Run must reap periodically, got %d reap calls", reaps)
	}
}

func TestWorkerRecordsClaimedBacklog(t *testing.T) {
	store := allowedStore(t)
	metrics := &fakeTaggingMetrics{}
	service := newTestService(t, store, adapterFactory(&fakeAdapter{kind: classify.KindOllama}))
	worker, err := NewWorker(WorkerConfig{Service: service, Store: store, Metrics: metrics})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if _, err := worker.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	backlog, _, _ := metrics.snapshot()
	if len(backlog) != 1 || backlog[0] != 0 {
		t.Fatalf("backlog samples = %v, want [0]", backlog)
	}
}

func TestClassifyRunRedactsPersistsAndAutoApplies(t *testing.T) {
	store := allowedStore(t)
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{
			{TagID: tagBackend, TagName: "backend", Confidence: 0.912, Reason: "API"},
			{TagID: tagFront, TagName: "frontend", Confidence: 0.5},
		},
		TokenUsage: classify.TokenUsage{InputTokens: 10, OutputTokens: 4},
		Latency:    120 * time.Millisecond,
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	snapshot := snapshotFor(t, taskA, policyA, modelA, func(s *InputSnapshot) {
		s.Task.Title = "OAuth with sk-abcdefghijklmnopqrstuvwx"
	})
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshot))
	if err != nil {
		t.Fatalf("ClassifyRun: %v", err)
	}
	if outcome != OutcomeSucceeded {
		t.Fatalf("expected succeeded, got %s", outcome)
	}
	if strings.Contains(adapter.last.Subject.Title, "sk-") {
		t.Fatalf("redaction exit failed: %q", adapter.last.Subject.Title)
	}
	if !strings.Contains(adapter.last.Subject.Title, "[REDACTED]") {
		t.Fatalf("expected redaction marker in title, got %q", adapter.last.Subject.Title)
	}
	if adapter.last.MinConfidence != 0.6 || adapter.last.MaxTags != 5 {
		t.Fatalf("expected frozen snapshot thresholds, got %+v", adapter.last)
	}
	if len(store.completeCalls) != 1 {
		t.Fatalf("expected one completion, got %d", len(store.completeCalls))
	}
	call := store.completeCalls[0]
	var persisted []persistedSuggestion
	if err := json.Unmarshal(call.Suggestions, &persisted); err != nil {
		t.Fatalf("decode suggestions: %v", err)
	}
	if len(persisted) != 2 {
		t.Fatalf("expected both suggestions persisted, got %+v", persisted)
	}
	if persisted[0].Confidence != 0.912 {
		t.Fatalf("expected confidence rounded to 3dp, got %v", persisted[0].Confidence)
	}
	if len(call.AppliedTagIDs) != 2 {
		t.Fatalf("expected both tags applied under auto_apply, got %v", call.AppliedTagIDs)
	}
	if call.ModelID == nil || *call.ModelID != modelA {
		t.Fatalf("expected model id persisted, got %v", call.ModelID)
	}
	if call.LatencyMS == nil || *call.LatencyMS != 120 {
		t.Fatalf("expected latency persisted, got %v", call.LatencyMS)
	}
	if store.successCalls != 1 {
		t.Fatalf("expected circuit reset on success, got %d", store.successCalls)
	}
}

func TestClassifyRunSkipsDismissedTags(t *testing.T) {
	store := allowedStore(t)
	store.dismissed = map[uuid.UUID]struct{}{tagBackend: {}}
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{
			{TagID: tagBackend, TagName: "backend", Confidence: 0.95},
			{TagID: tagFront, TagName: "frontend", Confidence: 0.8},
		},
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("ClassifyRun: outcome=%s err=%v", outcome, err)
	}
	if len(adapter.last.Tags) != 2 {
		t.Fatalf("dismissed tag must not be offered to the model, got %+v", adapter.last.Tags)
	}
	for _, tag := range adapter.last.Tags {
		if tag.ID == tagBackend {
			t.Fatalf("dismissed backend tag was offered")
		}
	}
	var persisted []persistedSuggestion
	if err := json.Unmarshal(store.completeCalls[0].Suggestions, &persisted); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(persisted) != 1 || persisted[0].TagName != "frontend" {
		t.Fatalf("dismissed tag must not be re-suggested, got %+v", persisted)
	}
	if len(store.completeCalls[0].AppliedTagIDs) != 1 || store.completeCalls[0].AppliedTagIDs[0] != tagFront {
		t.Fatalf("unexpected applied ids %v", store.completeCalls[0].AppliedTagIDs)
	}
}

func TestClassifyRunAutoApplyDisabledSendsNoAppliedIDs(t *testing.T) {
	store := allowedStore(t)
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: tagBackend, TagName: "backend", Confidence: 0.9}},
	}}
	service := newTestService(t, store, adapterFactory(adapter))
	snapshot := snapshotFor(t, taskA, policyA, modelA, func(s *InputSnapshot) {
		s.Policy.AutoApply = false
	})
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshot))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("ClassifyRun: outcome=%s err=%v", outcome, err)
	}
	if len(store.completeCalls[0].AppliedTagIDs) != 0 {
		t.Fatalf("auto_apply=false must not apply tags, got %v", store.completeCalls[0].AppliedTagIDs)
	}
}

func TestClassifyRunDeferredWhenAdmissionDenied(t *testing.T) {
	store := allowedStore(t)
	store.admission = Admission{Allowed: false, Reason: "rate_limited", RecentDispatches: 30, RequestsPerMinute: 30}
	store.deferOK = true
	adapter := &fakeAdapter{kind: classify.KindOllama}
	service := newTestService(t, store, adapterFactory(adapter))

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeDeferred {
		t.Fatalf("ClassifyRun: outcome=%s err=%v", outcome, err)
	}
	if adapter.calls != 0 {
		t.Fatalf("provider must not be called when admission is denied")
	}
	if len(store.deferCalls) != 1 || store.deferCalls[0].ErrorCode != "dispatch_deferred" {
		t.Fatalf("expected deferral, got %+v", store.deferCalls)
	}
	if len(store.completeCalls) != 0 || len(store.failCalls) != 0 {
		t.Fatalf("deferral must not complete/fail the run")
	}
}

func TestClassifyRunCircuitOpenDeferred(t *testing.T) {
	store := allowedStore(t)
	until := time.Now().Add(2 * time.Minute)
	store.admission = Admission{Allowed: false, Reason: "circuit_open", CircuitOpenUntil: &until}
	store.deferOK = true
	service := newTestService(t, store, adapterFactory(&fakeAdapter{kind: classify.KindOllama}))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeDeferred {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if len(store.deferCalls) != 1 || store.deferCalls[0].RetryAfter <= 0 {
		t.Fatalf("expected positive retry-after, got %+v", store.deferCalls)
	}
}

func TestClassifyRunFallsBackAndRecordsCircuitFailure(t *testing.T) {
	store := allowedStore(t)
	store.models = []ModelConfig{
		{ModelID: modelA, ProviderID: uuid.New(), ModelCode: "primary", ProviderType: "ollama", ModelEnabled: true, ProviderEnabled: true},
		{ModelID: modelB, ProviderID: uuid.New(), ModelCode: "fallback", ProviderType: "ollama", ModelEnabled: true, ProviderEnabled: true},
	}
	store.failStatus = "queued"
	primary := &fakeAdapter{kind: classify.KindOllama, err: &classify.Error{Kind: classify.ErrorUpstream, StatusCode: 503, Message: "down", Retryable: true}}
	fallback := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: tagBackend, TagName: "backend", Confidence: 0.9}},
	}}
	service := newTestService(t, store, adapterFactory(primary, fallback))

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("expected one attempt each, got primary=%d fallback=%d", primary.calls, fallback.calls)
	}
	if store.completeCalls[0].ModelID == nil || *store.completeCalls[0].ModelID != modelB {
		t.Fatalf("expected fallback model persisted, got %v", store.completeCalls[0].ModelID)
	}
	if store.failureCalls != 0 {
		t.Fatalf("a successful fallback must not record a policy failure")
	}
}

func TestClassifyRunProviderFailureRecordsCircuitAndRetries(t *testing.T) {
	store := allowedStore(t)
	store.failStatus = "queued"
	adapter := &fakeAdapter{kind: classify.KindOllama, err: &classify.Error{
		Kind: classify.ErrorRateLimit, StatusCode: 429, Message: "slow down", Retryable: true,
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeDeferred {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if store.failureCalls != 1 {
		t.Fatalf("expected consecutive failure recorded, got %d", store.failureCalls)
	}
	if len(store.failCalls) != 1 {
		t.Fatalf("expected fail transition, got %+v", store.failCalls)
	}
	fail := store.failCalls[0]
	if fail.ErrorCode != "provider_rate_limited" || !fail.Retry {
		t.Fatalf("unexpected failure transition %+v", fail)
	}
}

func TestClassifyRunNonRetryableFailure(t *testing.T) {
	store := allowedStore(t)
	store.failStatus = "failed"
	adapter := &fakeAdapter{kind: classify.KindOllama, err: &classify.Error{
		Kind: classify.ErrorInvalid, Message: "bad json",
	}}
	service := newTestService(t, store, adapterFactory(adapter))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeFailed {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if store.failCalls[0].Retry {
		t.Fatalf("invalid output must not retry")
	}
	if store.failCalls[0].ErrorCode != "invalid_model_output" {
		t.Fatalf("unexpected error code %q", store.failCalls[0].ErrorCode)
	}
}

func TestClassifyRunLeaseLostWritesNothing(t *testing.T) {
	store := allowedStore(t)
	store.failStatus = ""
	adapter := &fakeAdapter{kind: classify.KindOllama, err: &classify.Error{Kind: classify.ErrorTransport, Message: "reset", Retryable: false}}
	service := newTestService(t, store, adapterFactory(adapter))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeLeaseLost {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
}

func TestClassifyRunPerCallTimeoutIsRetryableFailure(t *testing.T) {
	store := allowedStore(t)
	store.failStatus = "queued"
	adapter := &fakeAdapter{kind: classify.KindOllama, err: &classify.Error{
		Kind: classify.ErrorTimeout, Message: "request timed out", Retryable: true,
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	// The parent ctx is alive: the 8s per-call deadline is a transient provider
	// failure, not a lost lease. It must count toward the circuit breaker.
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeDeferred {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if store.failureCalls != 1 {
		t.Fatalf("per-call timeout must record a policy failure, got %d", store.failureCalls)
	}
	if len(store.failCalls) != 1 {
		t.Fatalf("expected one fail transition, got %+v", store.failCalls)
	}
	if !store.failCalls[0].Retry || store.failCalls[0].ErrorCode != "model_timeout" {
		t.Fatalf("unexpected failure transition %+v", store.failCalls[0])
	}
}

func TestClassifyRunParentCancellationIsLeaseLost(t *testing.T) {
	store := allowedStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	adapter := &fakeAdapter{kind: classify.KindOllama, hook: func(classify.Request) error {
		// The worker heartbeat cancels the parent ctx when the lease is lost.
		cancel()
		return context.Canceled
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	outcome, err := service.ClassifyRun(ctx, testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeLeaseLost {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if store.failureCalls != 0 || len(store.failCalls) != 0 {
		t.Fatalf("lease loss must not count as a provider failure: failures=%d fail=%+v",
			store.failureCalls, store.failCalls)
	}
}

func TestClassifyRunSkipsDismissedProposedNames(t *testing.T) {
	store := allowedStore(t)
	store.dismissedNames = map[string]struct{}{"infra": {}}
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{
			{TagName: "Infra", ProposedName: "INFRA", Confidence: 0.91},
			{TagID: tagFront, TagName: "frontend", Confidence: 0.8},
		},
	}}
	service := newTestService(t, store, adapterFactory(adapter))

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	var persisted []persistedSuggestion
	if err := json.Unmarshal(store.completeCalls[0].Suggestions, &persisted); err != nil {
		t.Fatalf("decode suggestions: %v", err)
	}
	if len(persisted) != 1 || persisted[0].TagName != "frontend" {
		t.Fatalf("dismissed proposed name must stay suppressed, got %+v", persisted)
	}
}

func TestClassifyRunPublishesAutoAppliedBoardEvent(t *testing.T) {
	store := allowedStore(t)
	eventID := uuid.New()
	store.completeResult = &CompleteResult{
		Completed:     true,
		AppliedTagIDs: []uuid.UUID{tagBackend},
		TaskEventID:   &eventID,
	}
	publisher := &capturePublisher{}
	service, err := NewService(ServiceConfig{
		Store:        store,
		Adapters:     adapterFactory(&fakeAdapter{kind: classify.KindOllama, result: classify.Result{Suggestions: []classify.Suggestion{{TagID: tagBackend, TagName: "backend", Confidence: 0.9}}}}),
		LeaseSeconds: DefaultLeaseSeconds,
		Publisher:    publisher,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	events := publisher.snapshot()
	if len(events) != 1 {
		t.Fatalf("expected one board SSE event, got %d", len(events))
	}
	var payload taskv1.SubscribeBoardEventsResponse
	if err := protojson.Unmarshal(events[0].Payload, &payload); err != nil {
		t.Fatalf("decode board event: %v", err)
	}
	ev := payload.GetTaskEvent().GetEvent()
	if ev.GetEventType() != taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED {
		t.Fatalf("unexpected event type %s", ev.GetEventType())
	}
	if !strings.Contains(ev.GetPayloadJson(), `"tag_name":"backend"`) {
		t.Fatalf("tag name missing from payload: %s", ev.GetPayloadJson())
	}
	if !strings.Contains(ev.GetPayloadJson(), tagBackend.String()) {
		t.Fatalf("applied tag missing from payload: %s", ev.GetPayloadJson())
	}
}

func TestClassifyRunStaleCompletionIsSkipped(t *testing.T) {
	store := allowedStore(t)
	store.completeResult = &CompleteResult{Completed: false}
	adapter := &fakeAdapter{kind: classify.KindOllama, result: classify.Result{
		Suggestions: []classify.Suggestion{{TagID: tagBackend, TagName: "backend", Confidence: 0.9}},
	}}
	service := newTestService(t, store, adapterFactory(adapter))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSkipped {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if store.successCalls != 0 {
		t.Fatalf("stale completion must not reset the circuit")
	}
}

func TestClassifyRunDisabledPolicyCompletesWithoutModelCall(t *testing.T) {
	store := allowedStore(t)
	store.policy.Enabled = false
	adapter := &fakeAdapter{kind: classify.KindOllama}
	service := newTestService(t, store, adapterFactory(adapter))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if adapter.calls != 0 {
		t.Fatalf("disabled policy must not call a provider")
	}
	if len(store.completeCalls) != 1 || string(store.completeCalls[0].Suggestions) != "[]" {
		t.Fatalf("expected empty completion, got %+v", store.completeCalls)
	}
}

func TestClassifyRunEmptyVocabularyCompletesWithoutModelCall(t *testing.T) {
	store := allowedStore(t)
	store.vocab = nil
	adapter := &fakeAdapter{kind: classify.KindOllama}
	service := newTestService(t, store, adapterFactory(adapter))
	outcome, err := service.ClassifyRun(context.Background(), testRun(snapshotFor(t, taskA, policyA, modelA, nil)))
	if err != nil || outcome != OutcomeSucceeded {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if adapter.calls != 0 {
		t.Fatalf("empty vocabulary must not call a provider")
	}
}

func TestClassifyRunInvalidSnapshotFailsNonRetryably(t *testing.T) {
	store := allowedStore(t)
	store.failStatus = "failed"
	service := newTestService(t, store, adapterFactory(&fakeAdapter{kind: classify.KindOllama}))
	outcome, err := service.ClassifyRun(context.Background(), testRun([]byte(`{"schema":"other"}`)))
	if err != nil || outcome != OutcomeFailed {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if len(store.failCalls) != 1 || store.failCalls[0].ErrorCode != "invalid_input_snapshot" || store.failCalls[0].Retry {
		t.Fatalf("unexpected failure %+v", store.failCalls)
	}
}

func TestParseRuntimeConfig(t *testing.T) {
	defaults, err := ParseRuntimeConfig(nil)
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if defaults.Timeout != DefaultTimeoutSeconds*time.Second || defaults.RetryAttempts != DefaultRetryAttempts {
		t.Fatalf("unexpected defaults %+v", defaults)
	}

	cfg, err := ParseRuntimeConfig([]byte(`{
		"fallback_model_ids":["eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"],
		"max_questions_per_request":16,
		"timeout_seconds":4.5,
		"retry_attempts":2,
		"circuit_failure_threshold":3,
		"circuit_open_seconds":120
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfg.FallbackModelIDs) != 1 || cfg.FallbackModelIDs[0] != modelB {
		t.Fatalf("unexpected fallbacks %+v", cfg.FallbackModelIDs)
	}
	if cfg.Timeout != 4500*time.Millisecond || cfg.RetryAttempts != 2 {
		t.Fatalf("unexpected parsed config %+v", cfg)
	}

	invalid := []string{
		`{"timeout_seconds":0}`,
		`{"retry_attempts":9}`,
		`{"fallback_model_ids":["nope"]}`,
		`{"max_questions_per_request":0}`,
		`{"circuit_open_seconds":5}`,
		`not-json`,
	}
	for _, raw := range invalid {
		if _, err := ParseRuntimeConfig([]byte(raw)); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
}

func TestAdapterKindMatrix(t *testing.T) {
	cases := []struct {
		classifier, strategy, provider string
		expected                       classify.Kind
		ok                             bool
	}{
		{"typesafe_systemone", "per_tag_noul", "typesafe", classify.KindSystemOne, true},
		{"typesafe_systemone", "single_choice", "opencode", classify.KindConsole, true},
		{"llm_structured", "json_multi_label", "google", classify.KindGemini, true},
		{"llm_structured", "json_multi_label", "ollama", classify.KindOllama, true},
		{"llm_structured", "json_multi_label", "opencode", classify.KindChat, true},
		{"llm_structured", "json_multi_label", "anthropic", classify.KindAnthropic, true},
		{"typesafe_systemone", "json_multi_label", "typesafe", "", false},
		{"llm_structured", "per_tag_noul", "google", "", false},
	}
	for _, tc := range cases {
		kind, err := AdapterKind(tc.classifier, tc.strategy, tc.provider)
		if tc.ok {
			if err != nil || kind != tc.expected {
				t.Fatalf("%+v: kind=%s err=%v", tc, kind, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%+v: expected error, got %s", tc, kind)
		}
	}
}

func TestParseInputSnapshotValidation(t *testing.T) {
	valid := snapshotFor(t, taskA, policyA, modelA, nil)
	snapshot, err := ParseInputSnapshot(valid)
	if err != nil {
		t.Fatalf("ParseInputSnapshot: %v", err)
	}
	if snapshot.Task.ID != taskA.String() || snapshot.Subject().ColumnName != "Ready" {
		t.Fatalf("unexpected snapshot %+v", snapshot)
	}
	for _, payload := range []string{
		`{}`,
		`{"schema":"v2"}`,
		`{"schema":"tag-classification-input.v1","task":{"id":"not-a-uuid"},"policy":{"id":"` + policyA.String() + `","strategy":"json_multi_label"}}`,
		`{"schema":"tag-classification-input.v1","task":{"id":"` + taskA.String() + `"},"policy":{"id":"` + policyA.String() + `","strategy":"weird"}}`,
	} {
		if _, err := ParseInputSnapshot([]byte(payload)); !errors.Is(err, ErrInvalidSnapshot) {
			t.Fatalf("expected ErrInvalidSnapshot for %s, got %v", payload, err)
		}
	}
}
