// Package tagging implements the Hub-side tag auto-classification worker
// (Issue #20 / T5.1).
//
// The worker is a durable, lease-based queue consumer around the 00007/00008
// PostgreSQL state machine:
//
//	enqueue_tag_classification_run -> claim_tag_classification_runs
//	-> (classify with redaction) -> complete_tag_classification_run
//	-> fail_tag_classification_run / reaper
//
// Everything that must survive a Hub restart lives in PostgreSQL: the run
// itself, the lease, the per-policy circuit breaker and the sliding-window rate
// limit. No classification state is kept in process memory only.
//
// Public entry points for the consolidation layer:
//
//	Service.Enqueue(ctx, taskID, trigger)  // task.created / task.updated hook
//	Worker.Run(ctx)                        // background drain loop
//	Worker.ProcessOnce(ctx)                // one bounded drain iteration
//
// The desktop review UI (pending suggestions, manual confirm/dismiss) is
// intentionally out of scope here; dismissal rows written by that UI are
// honoured by this worker and by complete_tag_classification_run.
package tagging

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/hub/catalog"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

// Queue and runtime limits mirrored from 00007/00008 SQL functions.
const (
	DefaultLeaseSeconds   = 300
	MinLeaseSeconds       = 1
	MaxLeaseSeconds       = 86400
	DefaultBatchSize      = 5
	MaxBatchSize          = 100
	DefaultMaxAttempts    = 3
	MaxAttemptsCeiling    = 20
	MaxWorkerIDLen        = 128
	DefaultReapLimit      = 100
	DefaultWorkerInterval = 30 * time.Second
)

// Classifier runtime defaults (overridable via policy.metadata).
const (
	DefaultTimeoutSeconds          = 8
	DefaultRetryAttempts           = 3
	DefaultRetryBaseDelay          = 200 * time.Millisecond
	DefaultRetryMaxDelay           = 2 * time.Second
	DefaultCircuitFailureThreshold = 5
	DefaultCircuitOpenSeconds      = 300
	DefaultMaxQuestionsPerRequest  = 64
	DefaultMaxInputRunes           = 8000
)

// Trigger is a task lifecycle event accepted by enqueue_tag_classification_run.
type Trigger string

const (
	// TriggerTaskCreated is emitted when a task is created.
	TriggerTaskCreated Trigger = "task.created"
	// TriggerTaskUpdated is emitted when task content changes.
	TriggerTaskUpdated Trigger = "task.updated"
	// TriggerManual is an operator-requested re-classification.
	TriggerManual Trigger = "manual"
)

// Validate enforces a non-empty, bounded trigger event name.
func (t Trigger) Validate() error {
	if len(t) == 0 {
		return fmt.Errorf("%w: trigger must not be empty", ErrInvalidInput)
	}
	if len(t) > 64 {
		return fmt.Errorf("%w: trigger must be at most 64 bytes", ErrInvalidInput)
	}
	return nil
}

var (
	// ErrInvalidInput reports a caller/configuration validation failure.
	ErrInvalidInput = errors.New("tagging: invalid input")
	// ErrNilStore reports a Service/Worker without a store.
	ErrNilStore = errors.New("tagging: store is required")
	// ErrMissingDecryptor reports a Service that cannot decrypt provider secrets.
	ErrMissingDecryptor = errors.New("tagging: vault secret decryptor is required")
	// ErrRunLeaseLost reports that the CAS token/lease no longer matches.
	ErrRunLeaseLost = errors.New("tagging: run lease or claim token is no longer valid")
	// ErrPolicyNotFound reports a run referencing a deleted policy.
	ErrPolicyNotFound = errors.New("tagging: classification policy not found")
	// ErrUnsupportedClassifier reports an unknown classifier/strategy/provider combination.
	ErrUnsupportedClassifier = errors.New("tagging: unsupported classifier kind/strategy/provider")
	// ErrInvalidSnapshot reports a malformed or unsupported frozen input snapshot.
	ErrInvalidSnapshot = errors.New("tagging: invalid input snapshot")
)

// Policy is the live tag_classification_policies row needed at dispatch time.
// Thresholds used for completion come from the frozen snapshot, not from here.
type Policy struct {
	ID                     uuid.UUID
	WorkspaceID            uuid.UUID
	Enabled                bool
	ClassifierKind         string
	Strategy               string
	ModelID                *uuid.UUID
	ModelProviderID        *uuid.UUID
	TriggerEvents          []string
	MinConfidence          float64
	MaxTags                int
	AutoApply              bool
	AllowNewTagSuggestions bool
	CustomInstructions     string
	Metadata               []byte
	Version                int32
	RequestsPerMinute      int32
	ConsecutiveFailures    int16
	CircuitOpenUntil       *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// ModelConfig resolves a models row joined with its model_providers row. It
// never contains secret plaintext.
type ModelConfig struct {
	ModelID          uuid.UUID
	ProviderID       uuid.UUID
	ModelCode        string
	Capabilities     []byte
	Pricing          catalog.ModelPricingMicros
	ProviderType     string
	BaseURL          *string
	SecretID         *uuid.UUID
	DeviceEndpointID *uuid.UUID
	ExtraHeaders     []byte
	ModelEnabled     bool
	ProviderEnabled  bool
}

// Metrics receives tagging queue and classification signals. Implementations
// must be cheap and non-blocking; nil disables recording.
type Metrics interface {
	RecordQueueBacklog(ctx context.Context, queue, state string, size int64)
	RecordClassificationRun(ctx context.Context, model, outcome string)
	RecordClassificationCost(ctx context.Context, model, outcome string, usd float64)
}

// RuntimeConfig is the typed view of policy.metadata (classification knobs).
type RuntimeConfig struct {
	FallbackModelIDs        []uuid.UUID
	MaxQuestionsPerRequest  int
	Timeout                 time.Duration
	RetryAttempts           int
	RetryBaseDelay          time.Duration
	RetryMaxDelay           time.Duration
	CircuitFailureThreshold int
	CircuitOpenDuration     time.Duration
	MaxInputRunes           int
}

// RunView is the subset of tag_classification_runs the worker needs.
type RunView struct {
	ID            uuid.UUID
	PolicyID      uuid.UUID
	TaskID        uuid.UUID
	WorkspaceID   uuid.UUID
	ClaimToken    uuid.UUID
	AttemptCount  int32
	MaxAttempts   int16
	CreatedAt     time.Time
	InputSnapshot []byte
}

// EnqueueResult reports the durable queue outcome of an event. Enqueued is true
// when a v1 run row exists for the task/input pair (newly inserted or reused);
// the value does not imply the run is still queued.
type EnqueueResult struct {
	RunID    uuid.UUID
	Enqueued bool
}

// Admission is the persisted dispatch decision for one policy.
type Admission struct {
	Allowed           bool
	Reason            string
	RecentDispatches  int32
	RequestsPerMinute int32
	CircuitOpenUntil  *time.Time
}

// PolicyFailureState is the persisted circuit-breaker state after a failure.
type PolicyFailureState struct {
	ConsecutiveFailures int16
	CircuitOpenUntil    *time.Time
}

// FailParams records a terminal/retryable classification failure.
type FailParams struct {
	RunID      uuid.UUID
	ClaimToken uuid.UUID
	ErrorCode  string
	Error      string
	Retry      bool
}

// CompleteParams settles a run through complete_tag_classification_run.
type CompleteParams struct {
	RunID          uuid.UUID
	ClaimToken     uuid.UUID
	Suggestions    []byte
	AppliedTagIDs  []uuid.UUID
	ModelID        *uuid.UUID
	LatencyMS      *int32
	TokenUsageJSON []byte
}

// CompleteResult is the CAS settlement outcome.
type CompleteResult struct {
	Completed     bool
	AppliedTagIDs []uuid.UUID
	TaskEventID   *uuid.UUID
}

// DeferParams returns a claim to the queue without consuming an attempt.
type DeferParams struct {
	RunID      uuid.UUID
	ClaimToken uuid.UUID
	ErrorCode  string
	Error      string
	RetryAfter time.Duration
}

// SecretDecryptor decrypts provider credentials inside the Hub.
type SecretDecryptor interface {
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// AdapterFactory builds a classifier adapter; tests override it.
type AdapterFactory func(kind classify.Kind, cfg classify.Config) (classify.Adapter, error)

// Store is the persistence boundary for the tagging worker. The production
// implementation runs every call in db.WithSystemTx.
type Store interface {
	ReconcileCandidates(ctx context.Context, since time.Time, limit int) ([]uuid.UUID, error)
	// EnqueueRun inserts/reuses the immutable v1 run. force bypasses only the
	// policy trigger_events allow-list.
	EnqueueRun(ctx context.Context, taskID uuid.UUID, trigger string, maxAttempts int, force bool) (uuid.UUID, error)
	ReapClaims(ctx context.Context, limit int) error
	ClaimRuns(ctx context.Context, workerID string, batchSize, leaseSeconds int) ([]RunView, error)
	Heartbeat(ctx context.Context, runID, claimToken uuid.UUID, leaseSeconds int) (bool, error)
	Fail(ctx context.Context, params FailParams) (string, error)
	Defer(ctx context.Context, params DeferParams) (bool, error)
	Complete(ctx context.Context, params CompleteParams) (*CompleteResult, error)
	Policy(ctx context.Context, policyID uuid.UUID) (*Policy, error)
	// PolicyByWorkspace loads the workspace's single policy row; the worker
	// uses it behind a short-lived version-aware cache.
	PolicyByWorkspace(ctx context.Context, workspaceID uuid.UUID) (*Policy, error)
	Models(ctx context.Context, modelIDs []uuid.UUID) ([]ModelConfig, error)
	Vocabulary(ctx context.Context, workspaceID uuid.UUID) ([]classify.Tag, error)
	DismissedTagIDs(ctx context.Context, workspaceID, taskID uuid.UUID) (map[uuid.UUID]struct{}, error)
	// DismissedTagNames returns the normalized proposed_name targets from
	// task_tag_dismissals (migration 00010). The worker must suppress drafts the
	// user already rejected even though they have no tag_id yet.
	DismissedTagNames(ctx context.Context, workspaceID, taskID uuid.UUID) (map[string]struct{}, error)
	AdmitDispatch(ctx context.Context, policyID, runID, claimToken uuid.UUID, leaseSeconds int) (Admission, error)
	RecordPolicyFailure(ctx context.Context, policyID uuid.UUID, threshold int, openFor time.Duration) (PolicyFailureState, error)
	RecordPolicySuccess(ctx context.Context, policyID uuid.UUID) error
	ResolveDeviceEndpoint(ctx context.Context, endpointID uuid.UUID) (string, *uuid.UUID, error)
}

// Outcome classifies one processed run for worker statistics.
type Outcome string

const (
	OutcomeSucceeded Outcome = "succeeded"
	OutcomeSkipped   Outcome = "skipped"
	OutcomeFailed    Outcome = "failed"
	OutcomeDeferred  Outcome = "deferred"
	OutcomeLeaseLost Outcome = "lease_lost"
)
