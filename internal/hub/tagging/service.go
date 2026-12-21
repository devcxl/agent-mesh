package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/timestamppb"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ServiceConfig wires the classification service.
type ServiceConfig struct {
	Store      Store
	Secrets    SecretDecryptor
	Adapters   AdapterFactory
	Redactor   *protocol.Redactor
	HTTPClient *http.Client
	Publisher  EventPublisher
	Logger     *slog.Logger
	Metrics    Metrics
	Tracer     trace.Tracer
	// Policies is shared with the API so a policy upsert invalidates the
	// worker's cache immediately. Nil uses a private default cache.
	Policies *PolicyCache

	// LeaseSeconds must match the worker lease so admission extends the same
	// lease it was claimed with.
	LeaseSeconds int
	// Sleep is injectable for backoff tests.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Service exposes Enqueue (the consolidation hook) and ClassifyRun (one claimed
// run). It owns the redaction exit and the deterministic fallback chain.
type Service struct {
	store        Store
	secrets      SecretDecryptor
	adapters     AdapterFactory
	redactor     *protocol.Redactor
	httpClient   *http.Client
	publisher    EventPublisher
	logger       *slog.Logger
	metrics      Metrics
	tracer       trace.Tracer
	policies     *PolicyCache
	leaseSeconds int
	sleep        func(ctx context.Context, d time.Duration) error
}

// NewService validates cfg and applies safe defaults.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, ErrNilStore
	}
	adapters := cfg.Adapters
	if adapters == nil {
		adapters = classify.NewAdapter
	}
	redactor := cfg.Redactor
	if redactor == nil {
		redactor = protocol.DefaultRedactor
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	leaseSeconds := cfg.LeaseSeconds
	if leaseSeconds <= 0 {
		leaseSeconds = DefaultLeaseSeconds
	}
	if leaseSeconds < MinLeaseSeconds {
		leaseSeconds = MinLeaseSeconds
	}
	if leaseSeconds > MaxLeaseSeconds {
		leaseSeconds = MaxLeaseSeconds
	}
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	policies := cfg.Policies
	if policies == nil {
		policies = NewPolicyCache(PolicyCacheConfig{})
	}
	return &Service{
		store:        cfg.Store,
		secrets:      cfg.Secrets,
		adapters:     adapters,
		redactor:     redactor,
		httpClient:   cfg.HTTPClient,
		publisher:    cfg.Publisher,
		logger:       logger,
		metrics:      cfg.Metrics,
		tracer:       cfg.Tracer,
		policies:     policies,
		leaseSeconds: leaseSeconds,
		sleep:        sleep,
	}, nil
}

// Enqueue is the public integration hook for task.created / task.updated (and
// explicit operator re-classification). The SQL function enforces archived
// tasks, disabled policies and trigger_events; a nil run id means "not
// applicable". The permanent v1 key makes repeated events idempotent, so callers
// may invoke this on every update without dedup logic.
//
// Operator-driven re-classification should use TriggerManual and requires
// "manual" to be listed in the policy's trigger_events.
func (s *Service) Enqueue(ctx context.Context, taskID uuid.UUID, trigger Trigger) (EnqueueResult, error) {
	if taskID == uuid.Nil {
		return EnqueueResult{}, fmt.Errorf("%w: task_id must not be nil", ErrInvalidInput)
	}
	if err := trigger.Validate(); err != nil {
		return EnqueueResult{}, err
	}
	runID, err := s.store.EnqueueRun(ctx, taskID, string(trigger), DefaultMaxAttempts, false)
	if err != nil {
		return EnqueueResult{}, err
	}
	if runID == uuid.Nil {
		return EnqueueResult{}, nil
	}
	return EnqueueResult{RunID: runID, Enqueued: true}, nil
}

// ClassifyRun processes one claimed run end to end. A returned error only means
// the worker could not establish a durable terminal state (retry on next lease);
// provider/config failures are persisted as failed/queued before returning.
func (s *Service) ClassifyRun(ctx context.Context, run RunView) (outcome Outcome, err error) {
	if s.tracer != nil {
		var span trace.Span
		ctx, span = s.tracer.Start(ctx, "hub.tagging.classify",
			trace.WithAttributes(
				attribute.String("tagging.run_id", run.ID.String()),
				attribute.String("tagging.task_id", run.TaskID.String()),
				attribute.String("tagging.policy_id", run.PolicyID.String()),
			),
		)
		defer span.End()
	}
	modelCode := ""
	if s.metrics != nil {
		defer func() {
			s.metrics.RecordClassificationRun(ctx, modelCode, string(outcome))
		}()
	}
	if run.ID == uuid.Nil || run.ClaimToken == uuid.Nil {
		return OutcomeLeaseLost, nil
	}
	log := s.logger.With("run_id", run.ID.String(), "task_id", run.TaskID.String())

	snapshot, err := ParseInputSnapshot(run.InputSnapshot)
	if err != nil {
		return s.failRun(ctx, run, "invalid_input_snapshot", err, false, log)
	}
	policy, err := s.policies.Get(ctx, run.WorkspaceID, s.store.PolicyByWorkspace)
	if err != nil {
		if errors.Is(err, ErrPolicyNotFound) {
			return s.failRun(ctx, run, "policy_missing", err, false, log)
		}
		return OutcomeFailed, err
	}
	// A policy row is unique per workspace. A different id means the run was
	// built against a policy that no longer exists; settle it as stale instead
	// of classifying against the replacement policy.
	if policy.ID != run.PolicyID {
		return s.completeEmpty(ctx, run, log)
	}
	if err := policy.validate(); err != nil {
		return s.failRun(ctx, run, "classifier_config_invalid", err, false, log)
	}
	runtimeCfg, err := ParseRuntimeConfig(policy.Metadata)
	if err != nil {
		return s.failRun(ctx, run, "classifier_config_invalid", err, false, log)
	}

	// Archived task, disabled policy or a workspace mismatch: settle through the
	// CAS completion path so the row becomes skipped(stale_input) or succeeded
	// with no suggestions instead of burning attempts on a pointless model call.
	if snapshot.Task.Archived || !policy.Enabled || policy.WorkspaceID != run.WorkspaceID {
		return s.completeEmpty(ctx, run, log)
	}

	admission, err := s.store.AdmitDispatch(ctx, run.PolicyID, run.ID, run.ClaimToken, s.leaseSeconds)
	if err != nil {
		return OutcomeFailed, err
	}
	if !admission.Allowed {
		switch admission.Reason {
		case "lease_lost":
			return OutcomeLeaseLost, nil
		case "policy_disabled":
			return s.completeEmpty(ctx, run, log)
		default:
			return s.deferRun(ctx, run, admission, log)
		}
	}

	tags, err := s.store.Vocabulary(ctx, run.WorkspaceID)
	if err != nil {
		return OutcomeFailed, err
	}
	dismissedIDs, err := s.store.DismissedTagIDs(ctx, run.WorkspaceID, run.TaskID)
	if err != nil {
		return OutcomeFailed, err
	}
	dismissedNames, err := s.store.DismissedTagNames(ctx, run.WorkspaceID, run.TaskID)
	if err != nil {
		return OutcomeFailed, err
	}
	tags, idNames := filterDismissed(tags, dismissedIDs, dismissedNames)
	mergeNameSet(dismissedNames, idNames)
	if len(tags) == 0 {
		return s.completeEmpty(ctx, run, log)
	}

	request := s.buildRequest(snapshot, tags, runtimeCfg)
	modelIDs, err := s.modelChain(snapshot, policy)
	if err != nil {
		return s.failRun(ctx, run, "classifier_config_invalid", err, false, log)
	}
	models, err := s.store.Models(ctx, modelIDs)
	if err != nil {
		return OutcomeFailed, err
	}
	if len(models) == 0 {
		return s.failRun(ctx, run, "classifier_config_invalid",
			fmt.Errorf("%w: no enabled model rows for %v", ErrInvalidInput, modelIDs), false, log)
	}

	result, usedModel, lastErr := s.classifyChain(ctx, snapshot, models, request, runtimeCfg)
	if lastErr == nil {
		modelCode = usedModel.ModelCode
	}
	if lastErr != nil {
		// Distinguish a lost lease from a per-call timeout. The worker's
		// heartbeat cancels the parent ctx when the lease is lost; the 8s
		// per-attempt deadline only cancels the child call ctx, leaving the
		// parent live. Treating the latter as LeaseLost would skip both the
		// circuit-breaker failure counter and the retryable terminal failure.
		if ctx.Err() != nil {
			return OutcomeLeaseLost, nil
		}
		if _, recErr := s.store.RecordPolicyFailure(ctx, policy.ID, runtimeCfg.CircuitFailureThreshold, runtimeCfg.CircuitOpenDuration); recErr != nil {
			log.WarnContext(ctx, "record policy failure", "error", recErr)
		}
		code := classify.ErrorCode(lastErr)
		switch {
		case errors.Is(lastErr, ErrUnsupportedClassifier):
			code = "classifier_unsupported"
		case errors.Is(lastErr, ErrInvalidInput), errors.Is(lastErr, ErrMissingDecryptor):
			code = "classifier_config_invalid"
		case code == "":
			code = "classification_failed"
		}
		return s.failRun(ctx, run, code, lastErr, classify.IsRetryable(lastErr), log)
	}

	suggestions, applied := s.finalizeSuggestions(result.Suggestions, dismissedIDs, dismissedNames, snapshot)
	payload, err := json.Marshal(suggestions)
	if err != nil {
		return s.failRun(ctx, run, "serialize_suggestions_failed", err, false, log)
	}
	latencyMS := int32(0)
	if result.Latency > 0 {
		latencyMS = int32(result.Latency / time.Millisecond)
	}
	usage, err := json.Marshal(result.TokenUsage)
	if err != nil {
		return s.failRun(ctx, run, "serialize_usage_failed", err, false, log)
	}
	completion, err := s.store.Complete(ctx, CompleteParams{
		RunID:          run.ID,
		ClaimToken:     run.ClaimToken,
		Suggestions:    payload,
		AppliedTagIDs:  applied,
		ModelID:        &usedModel.ModelID,
		LatencyMS:      &latencyMS,
		TokenUsageJSON: usage,
	})
	if err != nil {
		return OutcomeFailed, err
	}
	if completion == nil || !completion.Completed {
		log.InfoContext(ctx, "classification discarding stale result")
		return OutcomeSkipped, nil
	}
	if s.metrics != nil {
		if usd, ok := classificationCostUSD(usedModel.Pricing, result.TokenUsage); ok {
			s.metrics.RecordClassificationCost(ctx, usedModel.ModelCode, string(OutcomeSucceeded), usd)
		}
	}
	if err := s.store.RecordPolicySuccess(ctx, policy.ID); err != nil {
		log.WarnContext(ctx, "reset policy circuit", "error", err)
	}
	s.publishAppliedTags(ctx, run, policy, usedModel, completion, result.Suggestions, log)
	log.InfoContext(ctx, "classification completed",
		"suggestion_count", len(suggestions),
		"applied_count", len(completion.AppliedTagIDs),
		"model_id", usedModel.ModelID.String())
	return OutcomeSucceeded, nil
}

// publishAppliedTags broadcasts one tag_added board event per auto-applied tag.
// Without it auto-applied tags only become visible on the next manual board
// refresh. The authoritative classification_applied row is still written by the
// SQL settlement; these events carry the same tag identity for live subscribers.
func (s *Service) publishAppliedTags(
	ctx context.Context,
	run RunView,
	policy *Policy,
	model ModelConfig,
	completion *CompleteResult,
	suggestions []classify.Suggestion,
	log *slog.Logger,
) {
	if s.publisher == nil || completion == nil || len(completion.AppliedTagIDs) == 0 {
		return
	}
	type tagMeta struct {
		name       string
		confidence float64
		reason     string
	}
	meta := make(map[uuid.UUID]tagMeta, len(suggestions))
	for _, suggestion := range suggestions {
		if suggestion.TagID != uuid.Nil {
			meta[suggestion.TagID] = tagMeta{
				name:       suggestion.TagName,
				confidence: suggestion.Confidence,
				reason:     suggestion.Reason,
			}
		}
	}
	now := time.Now().UTC()
	for _, tagID := range completion.AppliedTagIDs {
		info := meta[tagID]
		if info.name == "" {
			info.name = tagID.String()
		}
		payload, err := json.Marshal(map[string]any{
			"kind":              "tag_added",
			"task_id":           run.TaskID.String(),
			"tag_id":            tagID.String(),
			"tag_name":          info.name,
			"source":            "classifier",
			"classifier_run_id": run.ID.String(),
			"policy_id":         policy.ID.String(),
			"model_id":          model.ModelID.String(),
			"confidence":        roundConfidence(info.confidence),
			"reason":            info.reason,
		})
		if err != nil {
			log.WarnContext(ctx, "marshal auto-applied tag event", "error", err)
			continue
		}
		publishTaskEvent(ctx, s.publisher, run.WorkspaceID, &taskv1.TaskEvent{
			Id:          uuid.NewString(),
			WorkspaceId: run.WorkspaceID.String(),
			TaskId:      run.TaskID.String(),
			ActorType:   taskv1.ActorType_ACTOR_TYPE_SYSTEM,
			EventType:   taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED,
			PayloadJson: string(payload),
			CreatedAt:   timestamppb.New(now),
		})
	}
}

func (s *Service) buildRequest(snapshot *InputSnapshot, tags []classify.Tag, cfg RuntimeConfig) classify.Request {
	request := classify.Request{
		Strategy:               classify.Strategy(snapshot.Policy.Strategy),
		Subject:                snapshot.Subject(),
		Tags:                   tags,
		MinConfidence:          snapshot.Policy.MinConfidence,
		MaxTags:                snapshot.Policy.MaxTags,
		AllowNewTagSuggestions: snapshot.Policy.AllowNewTagSuggestions,
		MaxQuestionsPerRequest: cfg.MaxQuestionsPerRequest,
	}
	return s.redactRequest(request, cfg.MaxInputRunes)
}

// redactRequest is the mandatory pre-cloud redaction exit. It also bounds the
// prompt size so an oversized task description cannot become an unbounded spend.
func (s *Service) redactRequest(request classify.Request, maxRunes int) classify.Request {
	// Redact before truncating: cutting a credential first would leave a partial
	// token that the pattern rules no longer recognise.
	request.Subject.Title, _ = s.redactor.RedactText(request.Subject.Title)
	request.Subject.Description, _ = s.redactor.RedactText(request.Subject.Description)
	request.Subject.ColumnName, _ = s.redactor.RedactText(request.Subject.ColumnName)
	request.Subject.Title = truncate(request.Subject.Title, maxRunes)
	request.Subject.Description = truncate(request.Subject.Description, maxRunes)
	request.Subject.ColumnName = truncate(request.Subject.ColumnName, maxRunes)
	for i := range request.Tags {
		name, _ := s.redactor.RedactText(request.Tags[i].Name)
		desc, _ := s.redactor.RedactText(request.Tags[i].Description)
		request.Tags[i].Name = name
		request.Tags[i].Description = desc
	}
	return request
}

// finalizeSuggestions re-filters dismissals, drops drafts without confirmation
// and derives the applied set from the frozen auto_apply/min_confidence knobs.
func (s *Service) finalizeSuggestions(
	suggestions []classify.Suggestion,
	dismissedIDs map[uuid.UUID]struct{},
	dismissedNames map[string]struct{},
	snapshot *InputSnapshot,
) ([]persistedSuggestion, []uuid.UUID) {
	maxTags := snapshot.Policy.MaxTags
	if maxTags <= 0 {
		maxTags = 5
	}
	if maxTags > 20 {
		maxTags = 20
	}
	out := make([]persistedSuggestion, 0, len(suggestions))
	applied := make([]uuid.UUID, 0, len(suggestions))
	for _, suggestion := range suggestions {
		if suggestion.TagID != uuid.Nil {
			if _, dismissed := dismissedIDs[suggestion.TagID]; dismissed {
				continue
			}
		}
		if isDismissedName(suggestion.TagName, dismissedNames) {
			continue
		}
		tagName, _ := s.redactor.RedactText(suggestion.TagName)
		reason, _ := s.redactor.RedactText(suggestion.Reason)
		item := persistedSuggestion{
			TagName:    tagName,
			Confidence: roundConfidence(suggestion.Confidence),
			Reason:     reason,
		}
		if suggestion.TagID != uuid.Nil {
			item.TagID = suggestion.TagID.String()
			if snapshot.Policy.AutoApply {
				applied = append(applied, suggestion.TagID)
			}
		} else {
			proposed, _ := s.redactor.RedactText(suggestion.ProposedName)
			item.ProposedName = proposed
		}
		out = append(out, item)
		if len(out) >= maxTags {
			break
		}
	}
	if len(applied) > maxTags {
		applied = applied[:maxTags]
	}
	return out, applied
}

func (s *Service) deferRun(ctx context.Context, run RunView, admission Admission, log *slog.Logger) (Outcome, error) {
	retryAfter := time.Minute
	if admission.Reason == "circuit_open" && admission.CircuitOpenUntil != nil {
		if remaining := time.Until(*admission.CircuitOpenUntil); remaining > 0 {
			retryAfter = remaining
		}
	}
	message := fmt.Sprintf("dispatch deferred: %s (recent=%d rpm=%d)",
		admission.Reason, admission.RecentDispatches, admission.RequestsPerMinute)
	deferred, err := s.store.Defer(ctx, DeferParams{
		RunID:      run.ID,
		ClaimToken: run.ClaimToken,
		ErrorCode:  "dispatch_deferred",
		Error:      message,
		RetryAfter: retryAfter,
	})
	if err != nil {
		return OutcomeFailed, err
	}
	if !deferred {
		return OutcomeLeaseLost, nil
	}
	log.InfoContext(ctx, "classification deferred", "reason", admission.Reason, "retry_after", retryAfter.String())
	return OutcomeDeferred, nil
}

func (s *Service) completeEmpty(ctx context.Context, run RunView, log *slog.Logger) (Outcome, error) {
	completion, err := s.store.Complete(ctx, CompleteParams{
		RunID:          run.ID,
		ClaimToken:     run.ClaimToken,
		Suggestions:    []byte("[]"),
		AppliedTagIDs:  nil,
		TokenUsageJSON: []byte("{}"),
	})
	if err != nil {
		return OutcomeFailed, err
	}
	if completion == nil || !completion.Completed {
		log.InfoContext(ctx, "classification skip: input no longer matches snapshot")
		return OutcomeSkipped, nil
	}
	return OutcomeSucceeded, nil
}

func (s *Service) failRun(
	ctx context.Context,
	run RunView,
	code string,
	cause error,
	retry bool,
	log *slog.Logger,
) (Outcome, error) {
	message := ""
	if cause != nil {
		// Error text can echo provider payloads; redact before persistence.
		redacted, _ := s.redactor.RedactText(cause.Error())
		message = truncate(redacted, 1024)
	}
	status, err := s.store.Fail(ctx, FailParams{
		RunID:      run.ID,
		ClaimToken: run.ClaimToken,
		ErrorCode:  code,
		Error:      message,
		Retry:      retry,
	})
	if err != nil {
		return OutcomeFailed, err
	}
	if status == "" {
		return OutcomeLeaseLost, nil
	}
	log.WarnContext(ctx, "classification failed", "error_code", code, "status", status, "retry", retry)
	if status == "queued" {
		return OutcomeDeferred, nil
	}
	return OutcomeFailed, nil
}

type persistedSuggestion struct {
	TagID        string  `json:"tag_id,omitempty"`
	TagName      string  `json:"tag_name"`
	Confidence   float64 `json:"confidence"`
	Reason       string  `json:"reason,omitempty"`
	ProposedName string  `json:"proposed_name,omitempty"`
}

func roundConfidence(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return float64(int(value*1000+0.5)) / 1000
}

func filterDismissed(tags []classify.Tag, dismissedIDs map[uuid.UUID]struct{}, dismissedNames map[string]struct{}) ([]classify.Tag, map[string]struct{}) {
	names := make(map[string]struct{}, len(dismissedIDs))
	if len(dismissedIDs) == 0 && len(dismissedNames) == 0 {
		return tags, names
	}
	kept := make([]classify.Tag, 0, len(tags))
	for _, tag := range tags {
		if _, dismissed := dismissedIDs[tag.ID]; dismissed {
			names[strings.ToLower(strings.TrimSpace(tag.Name))] = struct{}{}
			continue
		}
		// A proposed-name dismissal also hides a vocabulary tag that later
		// adopted the same name.
		if isDismissedName(tag.Name, dismissedNames) {
			continue
		}
		kept = append(kept, tag)
	}
	return kept, names
}

func mergeNameSet(dst, src map[string]struct{}) {
	if len(src) == 0 {
		return
	}
	for name := range src {
		dst[name] = struct{}{}
	}
}

func isDismissedName(name string, dismissedNames map[string]struct{}) bool {
	if len(dismissedNames) == 0 {
		return false
	}
	_, found := dismissedNames[strings.ToLower(strings.TrimSpace(name))]
	return found
}

func truncate(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return value
	}
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	return string([]rune(value)[:maxRunes])
}

// classificationCostUSD converts provider-reported token usage into USD using
// the fixed-point pricing helpers. It reports false when no positive cost can be
// derived, so the cost counter is not polluted with meaningless zero samples.
func classificationCostUSD(pricing modelcatalog.ModelPricingMicros, usage classify.TokenUsage) (float64, bool) {
	if pricing.InputUSD == 0 && pricing.OutputUSD == 0 {
		return 0, false
	}
	input, err := protocol.MulTokens(usage.InputTokens, pricing.InputUSD)
	if err != nil {
		return 0, false
	}
	output, err := protocol.MulTokens(usage.OutputTokens, pricing.OutputUSD)
	if err != nil {
		return 0, false
	}
	total, err := input.Add(output)
	if err != nil || total <= 0 {
		return 0, false
	}
	return float64(total) / 1_000_000, true
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
