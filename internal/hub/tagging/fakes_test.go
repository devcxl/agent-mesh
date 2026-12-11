package tagging

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/llm/classify"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// fakeStore is an in-memory Store for unit tests. It records transition calls so
// assertions can verify the worker never calls a provider after a lost lease.
type fakeTaggingMetrics struct {
	mu      sync.Mutex
	backlog []int64
	runs    []string
	costs   []float64
}

func (m *fakeTaggingMetrics) RecordQueueBacklog(_ context.Context, _, _ string, size int64) {
	m.mu.Lock()
	m.backlog = append(m.backlog, size)
	m.mu.Unlock()
}

func (m *fakeTaggingMetrics) RecordClassificationRun(_ context.Context, model, outcome string) {
	m.mu.Lock()
	m.runs = append(m.runs, model+"/"+outcome)
	m.mu.Unlock()
}

func (m *fakeTaggingMetrics) RecordClassificationCost(_ context.Context, model, outcome string, usd float64) {
	m.mu.Lock()
	m.costs = append(m.costs, usd)
	m.mu.Unlock()
}

func (m *fakeTaggingMetrics) snapshot() (backlog []int64, runs []string, costs []float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int64(nil), m.backlog...), append([]string(nil), m.runs...), append([]float64(nil), m.costs...)
}

type fakeStore struct {
	mu sync.Mutex

	enqueueRunID    uuid.UUID
	enqueueErr      error
	enqueuedTask    uuid.UUID
	enqueuedTrigger string
	enqueuedForce   bool
	enqueueResults  map[string]uuid.UUID

	reconcileCandidates []uuid.UUID
	reconcileErr        error
	reapCalls           int

	claimRuns    []RunView
	claimErr     error
	heartbeatOK  bool
	heartbeatErr error

	policy         *Policy
	policyErr      error
	models         []ModelConfig
	modelsErr      error
	vocab          []classify.Tag
	vocabErr       error
	dismissed      map[uuid.UUID]struct{}
	dismissedNames map[string]struct{}
	dismissErr     error

	admission    Admission
	admissionErr error

	failStatus     string
	failErr        error
	failCalls      []FailParams
	completeResult *CompleteResult
	completeErr    error
	completeCalls  []CompleteParams
	deferCalls     []DeferParams
	deferOK        bool
	deferErr       error
	failureCalls   int
	successCalls   int
}

func (f *fakeStore) EnqueueRun(_ context.Context, taskID uuid.UUID, trigger string, _ int, force bool) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueuedTask = taskID
	f.enqueuedTrigger = trigger
	f.enqueuedForce = force
	if f.enqueueResults != nil {
		if id, ok := f.enqueueResults[trigger]; ok {
			return id, f.enqueueErr
		}
		return uuid.Nil, f.enqueueErr
	}
	return f.enqueueRunID, f.enqueueErr
}

func (f *fakeStore) ReconcileCandidates(context.Context, time.Time, int) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.reconcileCandidates...), f.reconcileErr
}

func (f *fakeStore) ReapClaims(context.Context, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reapCalls++
	return nil
}

func (f *fakeStore) ClaimRuns(context.Context, string, int, int) ([]RunView, error) {
	return f.claimRuns, f.claimErr
}

func (f *fakeStore) Heartbeat(context.Context, uuid.UUID, uuid.UUID, int) (bool, error) {
	return f.heartbeatOK, f.heartbeatErr
}

func (f *fakeStore) Fail(_ context.Context, params FailParams) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCalls = append(f.failCalls, params)
	return f.failStatus, f.failErr
}

func (f *fakeStore) Defer(_ context.Context, params DeferParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deferCalls = append(f.deferCalls, params)
	return f.deferOK, f.deferErr
}

func (f *fakeStore) Complete(_ context.Context, params CompleteParams) (*CompleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls = append(f.completeCalls, params)
	if f.completeErr != nil {
		return nil, f.completeErr
	}
	return f.completeResult, nil
}

func (f *fakeStore) Policy(context.Context, uuid.UUID) (*Policy, error) {
	return f.policy, f.policyErr
}

func (f *fakeStore) PolicyByWorkspace(context.Context, uuid.UUID) (*Policy, error) {
	return f.policy, f.policyErr
}

func (f *fakeStore) Models(context.Context, []uuid.UUID) ([]ModelConfig, error) {
	return f.models, f.modelsErr
}

func (f *fakeStore) Vocabulary(context.Context, uuid.UUID) ([]classify.Tag, error) {
	return f.vocab, f.vocabErr
}

func (f *fakeStore) DismissedTagIDs(context.Context, uuid.UUID, uuid.UUID) (map[uuid.UUID]struct{}, error) {
	if f.dismissed == nil {
		return map[uuid.UUID]struct{}{}, f.dismissErr
	}
	return f.dismissed, f.dismissErr
}

func (f *fakeStore) DismissedTagNames(context.Context, uuid.UUID, uuid.UUID) (map[string]struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dismissedNames == nil {
		return map[string]struct{}{}, nil
	}
	out := make(map[string]struct{}, len(f.dismissedNames))
	for name := range f.dismissedNames {
		out[name] = struct{}{}
	}
	return out, nil
}

func (f *fakeStore) AdmitDispatch(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int) (Admission, error) {
	return f.admission, f.admissionErr
}

func (f *fakeStore) RecordPolicyFailure(context.Context, uuid.UUID, int, time.Duration) (PolicyFailureState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failureCalls++
	return PolicyFailureState{}, nil
}

func (f *fakeStore) RecordPolicySuccess(context.Context, uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.successCalls++
	return nil
}

func (f *fakeStore) ResolveDeviceEndpoint(context.Context, uuid.UUID) (string, *uuid.UUID, error) {
	return "", nil, nil
}

// capturePublisher records the SSE events a service/API would broadcast.
type capturePublisher struct {
	mu     sync.Mutex
	events []protocol.SSEEvent
}

func (p *capturePublisher) Publish(_ context.Context, event protocol.SSEEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
	return nil
}

func (p *capturePublisher) snapshot() []protocol.SSEEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.SSEEvent(nil), p.events...)
}

// fakeAdapter is a scripted classify.Adapter.
type fakeAdapter struct {
	kind   classify.Kind
	result classify.Result
	err    error
	hook   func(classify.Request) error
	calls  int
	last   classify.Request
}

func (a *fakeAdapter) Kind() classify.Kind { return a.kind }

func (a *fakeAdapter) Classify(_ context.Context, req classify.Request) (classify.Result, error) {
	a.calls++
	a.last = req
	if a.hook != nil {
		if err := a.hook(req); err != nil {
			return classify.Result{}, err
		}
	}
	if a.err != nil {
		return classify.Result{}, a.err
	}
	return a.result, nil
}

func adapterFactory(adapters ...classify.Adapter) AdapterFactory {
	var index int
	return func(classify.Kind, classify.Config) (classify.Adapter, error) {
		if index >= len(adapters) {
			return adapters[len(adapters)-1], nil
		}
		adapter := adapters[index]
		index++
		return adapter, nil
	}
}

func snapshotFor(t *testing.T, taskID, policyID, modelID uuid.UUID, mutate func(*InputSnapshot)) []byte {
	t.Helper()
	snapshot := InputSnapshot{
		Schema: snapshotSchemaV1,
		Task: SnapshotTask{
			ID:          taskID.String(),
			WorkspaceID: workspaceA.String(),
			Title:       "实现 OAuth 登录",
			Description: "为 Web 端增加 Google OAuth 回调",
			Column:      SnapshotColumn{ID: uuid.NewString(), Name: "Ready", Category: "ready"},
			Priority:    "P2",
		},
		Policy: SnapshotPolicy{
			ID:                     policyID.String(),
			Hash:                   "deadbeef",
			ClassifierKind:         "llm_structured",
			Strategy:               string(classify.StrategyJSONMultiLabel),
			ModelID:                stringPtr(modelID.String()),
			MinConfidence:          0.6,
			MaxTags:                5,
			AutoApply:              true,
			AllowNewTagSuggestions: false,
		},
		VocabularyHash: "cafebabe",
	}
	if mutate != nil {
		mutate(&snapshot)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return raw
}

var (
	workspaceA = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	taskA      = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	policyA    = uuid.MustParse("cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	modelA     = uuid.MustParse("dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	modelB     = uuid.MustParse("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")
	tagBackend = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	tagFront   = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	tagPayment = uuid.MustParse("33333333-3333-4333-8333-333333333333")
)

func testPolicy() *Policy {
	return &Policy{
		ID:                     policyA,
		WorkspaceID:            workspaceA,
		Enabled:                true,
		ClassifierKind:         "llm_structured",
		Strategy:               string(classify.StrategyJSONMultiLabel),
		ModelID:                &modelA,
		TriggerEvents:          []string{"task.created", "task.updated"},
		MinConfidence:          0.6,
		MaxTags:                5,
		AutoApply:              true,
		AllowNewTagSuggestions: false,
		Metadata:               []byte(`{"timeout_seconds":2,"retry_attempts":1}`),
		RequestsPerMinute:      30,
	}
}

func testModels() []ModelConfig {
	baseURL := "http://127.0.0.1:1"
	return []ModelConfig{{
		ModelID:         modelA,
		ProviderID:      uuid.New(),
		ModelCode:       "llama3:8b",
		ProviderType:    "ollama",
		BaseURL:         &baseURL,
		ModelEnabled:    true,
		ProviderEnabled: true,
	}}
}

func testVocabulary() []classify.Tag {
	return []classify.Tag{
		{ID: tagBackend, Name: "backend", Description: "服务端 API 与数据库"},
		{ID: tagFront, Name: "frontend", Description: "前端 UI 与交互"},
		{ID: tagPayment, Name: "payments", Description: "支付"},
	}
}

func testRun(snapshot []byte) RunView {
	return RunView{
		ID:            uuid.New(),
		PolicyID:      policyA,
		TaskID:        taskA,
		WorkspaceID:   workspaceA,
		ClaimToken:    uuid.New(),
		AttemptCount:  1,
		MaxAttempts:   DefaultMaxAttempts,
		InputSnapshot: snapshot,
	}
}

func stringPtr(value string) *string { return &value }
