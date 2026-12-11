package tagging

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultPolicyMinConfidence = 0.600
	defaultPolicyMaxTags       = 5
	defaultPolicyRPM           = 30
	maxPolicyInstructionsRunes = 8000
)

// GetTaggingPolicy returns the single workspace policy.
func (a *API) GetTaggingPolicy(
	ctx context.Context,
	req *connect.Request[taggingv1.GetTaggingPolicyRequest],
) (*connect.Response[taggingv1.GetTaggingPolicyResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	var row db.TaggingPolicyByWorkspaceRow
	err = db.WithScopeReadOnlyTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var qErr error
		row, qErr = db.New(tx).TaggingPolicyByWorkspace(ctx, uuidToPG(workspaceID))
		if errors.Is(qErr, pgx.ErrNoRows) {
			return ErrPolicyNotFound
		}
		return qErr
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	policy, err := policyProtoFromWorkspaceRow(row)
	if err != nil {
		return nil, mapTaggingError(err)
	}
	return connect.NewResponse(&taggingv1.GetTaggingPolicyResponse{Policy: policy}), nil
}

// ListTaggingPolicies is a paginated list-shaped read over the one row per
// workspace. Pagination mirrors ListTagSuggestions.
func (a *API) ListTaggingPolicies(
	ctx context.Context,
	req *connect.Request[taggingv1.ListTaggingPoliciesRequest],
) (*connect.Response[taggingv1.ListTaggingPoliciesResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	pageSize := int(req.Msg.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultSuggestionPageSize
	}
	if pageSize > maxSuggestionPageSize {
		pageSize = maxSuggestionPageSize
	}
	offset, err := decodeOffsetToken(req.Msg.GetPageToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var rows []db.TaggingListPoliciesRow
	err = db.WithScopeReadOnlyTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var qErr error
		rows, qErr = db.New(tx).TaggingListPolicies(ctx, db.TaggingListPoliciesParams{
			WorkspaceID: uuidToPG(workspaceID),
			RowLimit:    int32(pageSize + 1),
			RowOffset:   int32(offset),
		})
		return qErr
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	resp := &taggingv1.ListTaggingPoliciesResponse{
		Policies: make([]*taggingv1.TaggingPolicy, 0, min(len(rows), pageSize)),
	}
	for i, row := range rows {
		if i >= pageSize {
			resp.NextPageToken = encodeOffsetToken(offset + pageSize)
			break
		}
		policy, err := policyProtoFromListRow(row)
		if err != nil {
			return nil, mapTaggingError(err)
		}
		resp.Policies = append(resp.Policies, policy)
	}
	return connect.NewResponse(resp), nil
}

// UpsertTaggingPolicy creates or replaces the workspace policy. A non-zero
// expected_version implements optimistic concurrency; success bumps version and
// invalidates the shared worker cache.
func (a *API) UpsertTaggingPolicy(
	ctx context.Context,
	req *connect.Request[taggingv1.UpsertTaggingPolicyRequest],
) (*connect.Response[taggingv1.UpsertTaggingPolicyResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	if err := validatePolicyRequest(req.Msg); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	metadata, err := normalizeTagMetadata(req.Msg.GetMetadataJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	modelID, err := optionalUUIDField(req.Msg.GetModelId(), "model_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	providerID, err := optionalUUIDField(req.Msg.GetModelProviderId(), "model_provider_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if providerID != nil && modelID == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("model_provider_id requires model_id"))
	}
	customInstructions, err := normalizePolicyInstructions(req.Msg.GetCustomInstructions())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	minConfidence, err := parsePolicyConfidence(req.Msg.GetMinConfidence())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	triggerEvents := policyTriggerEvents(req.Msg.GetClassifyOnCreate(), req.Msg.GetClassifyOnUpdate())

	var resp *taggingv1.UpsertTaggingPolicyResponse
	var idemKey string
	created := false
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.UpsertTaggingPolicyResponse{}
			replayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.upsert_policy",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = cached
				return nil
			}
		}

		q := db.New(tx)
		current, readErr := q.TaggingPolicyByWorkspaceForUpdate(ctx, uuidToPG(workspaceID))
		switch {
		case readErr == nil:
			if expected := req.Msg.GetExpectedVersion(); expected != 0 && int32(expected) != current.Version {
				return fmt.Errorf("%w: expected version %d, current %d", ErrPolicyConflict, expected, current.Version)
			}
			classifierKind, strategy, err := resolveClassifierConfig(
				req.Msg.GetClassifierKind(), req.Msg.GetStrategy(),
				current.ClassifierKind, current.Strategy,
			)
			if err != nil {
				return err
			}
			currentConfidence, err := numericFloat(current.MinConfidence)
			if err != nil {
				return err
			}
			minValue := policyMinConfidenceValue(minConfidence, currentConfidence)
			maxTags := policyMaxTagsValue(req.Msg.GetMaxTags(), int(current.MaxTags))
			rpm := current.RequestsPerMinute
			if rpm <= 0 {
				rpm = defaultPolicyRPM
			}
			if modelID != nil {
				if err := a.validatePolicyModelTx(ctx, tx, *modelID, providerID); err != nil {
					return err
				}
			}
			rows, err := q.TaggingUpdatePolicy(ctx, db.TaggingUpdatePolicyParams{
				WorkspaceID:            uuidToPG(workspaceID),
				IsEnabled:              req.Msg.GetEnabled(),
				ClassifierKind:         classifierKind,
				Strategy:               strategy,
				ModelID:                uuidPtrToPG(modelID),
				TriggerEvents:          triggerEvents,
				MinConfidence:          numericFromFloat(minValue),
				MaxTags:                int32(maxTags),
				AutoApply:              req.Msg.GetAutoApply(),
				AllowNewTagSuggestions: req.Msg.GetAllowNewTagSuggestions(),
				Metadata:               metadata,
				CustomInstructions:     customInstructions,
				RequestsPerMinute:      rpm,
				ExpectedVersion:        req.Msg.GetExpectedVersion(),
			})
			if err != nil {
				return err
			}
			if rows == 0 {
				return ErrPolicyConflict
			}
		case errors.Is(readErr, pgx.ErrNoRows):
			if expected := req.Msg.GetExpectedVersion(); expected != 0 {
				return fmt.Errorf("%w: policy does not exist at version %d", ErrPolicyConflict, expected)
			}
			classifierKind, strategy, err := resolveClassifierConfig(
				req.Msg.GetClassifierKind(), req.Msg.GetStrategy(), "", "",
			)
			if err != nil {
				return err
			}
			if modelID != nil {
				if err := a.validatePolicyModelTx(ctx, tx, *modelID, providerID); err != nil {
					return err
				}
			}
			if err := q.TaggingInsertPolicy(ctx, db.TaggingInsertPolicyParams{
				ID:                     uuidToPG(uuid.New()),
				WorkspaceID:            uuidToPG(workspaceID),
				IsEnabled:              req.Msg.GetEnabled(),
				ClassifierKind:         classifierKind,
				Strategy:               strategy,
				ModelID:                uuidPtrToPG(modelID),
				TriggerEvents:          triggerEvents,
				MinConfidence:          numericFromFloat(policyMinConfidenceValue(minConfidence, defaultPolicyMinConfidence)),
				MaxTags:                int32(policyMaxTagsValue(req.Msg.GetMaxTags(), defaultPolicyMaxTags)),
				AutoApply:              req.Msg.GetAutoApply(),
				AllowNewTagSuggestions: req.Msg.GetAllowNewTagSuggestions(),
				Metadata:               metadata,
				CustomInstructions:     customInstructions,
				RequestsPerMinute:      defaultPolicyRPM,
			}); err != nil {
				return err
			}
			created = true
		default:
			return readErr
		}

		stored, err := q.TaggingPolicyByWorkspace(ctx, uuidToPG(workspaceID))
		if err != nil {
			return err
		}
		policy, err := policyProtoFromWorkspaceRow(stored)
		if err != nil {
			return err
		}
		resp = &taggingv1.UpsertTaggingPolicyResponse{Policy: policy, Created: created}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	a.policies.Invalidate(workspaceID)
	return connect.NewResponse(resp), nil
}

// ReclassifyTask enqueues one run and, when force is set and the immutable v1
// run is terminal, requeues that row in place. Idempotency covers the RPC; the
// queue uniqueness key still guarantees a single row per task/input.
func (a *API) ReclassifyTask(
	ctx context.Context,
	req *connect.Request[taggingv1.ReclassifyTaskRequest],
) (*connect.Response[taggingv1.ReclassifyTaskResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	taskID, err := parseUUIDField(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *taggingv1.ReclassifyTaskResponse
	var idemKey string
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.ReclassifyTaskResponse{}
			replayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.reclassify_task",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if replayed {
				resp = cached
				return nil
			}
		}
		q := db.New(tx)
		if _, err := q.TaggingTaskRow(ctx, db.TaggingTaskRowParams{
			ID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTaskNotFound
			}
			return err
		}
		runID, err := q.TaggingEnqueueRun(ctx, db.TaggingEnqueueRunParams{
			TaskID:       uuidToPG(taskID),
			TriggerEvent: string(TriggerTaskUpdated),
			MaxAttempts:  DefaultMaxAttempts,
			Force:        req.Msg.GetForce(),
		})
		if err != nil {
			return err
		}
		run := pgToUUID(runID)
		if run == uuid.Nil {
			resp = &taggingv1.ReclassifyTaskResponse{Queued: false, Status: "not_applicable"}
			if idemKey != "" {
				return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
			}
			return nil
		}
		status, err := q.TaggingRunStatus(ctx, db.TaggingRunStatusParams{
			ID: uuidToPG(run), WorkspaceID: uuidToPG(workspaceID),
		})
		if err != nil {
			return err
		}
		queued := status.Status == "queued"
		if req.Msg.GetForce() && isTerminalRunStatus(status.Status) {
			rows, err := q.TaggingRequeueTerminalRun(ctx, db.TaggingRequeueTerminalRunParams{
				ID: uuidToPG(run), WorkspaceID: uuidToPG(workspaceID),
			})
			if err != nil {
				return err
			}
			if rows > 0 {
				status.Status = "queued"
				queued = true
			}
		}
		resp = &taggingv1.ReclassifyTaskResponse{
			RunId:  run.String(),
			Queued: queued,
			Status: status.Status,
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	return connect.NewResponse(resp), nil
}

func validatePolicyRequest(msg *taggingv1.UpsertTaggingPolicyRequest) error {
	if msg.GetMaxTags() < 0 || msg.GetMaxTags() > 20 {
		return errors.New("max_tags must be 0..20")
	}
	if kind := strings.TrimSpace(msg.GetClassifierKind()); kind != "" {
		switch kind {
		case "typesafe_systemone", "llm_structured":
		default:
			return fmt.Errorf("unsupported classifier_kind %q", kind)
		}
	}
	if strategy := strings.TrimSpace(msg.GetStrategy()); strategy != "" && !classify.Strategy(strategy).Valid() {
		return fmt.Errorf("unsupported strategy %q", strategy)
	}
	return nil
}

func resolveClassifierConfig(kind, strategy, currentKind, currentStrategy string) (string, string, error) {
	kind = strings.TrimSpace(kind)
	strategy = strings.TrimSpace(strategy)
	if kind == "" {
		kind = currentKind
	}
	if kind == "" {
		kind = "llm_structured"
	}
	if strategy == "" {
		strategy = currentStrategy
	}
	if strategy == "" {
		strategy = string(classify.StrategyJSONMultiLabel)
	}
	if !classify.Strategy(strategy).Valid() {
		return "", "", fmt.Errorf("%w: unsupported strategy %q", ErrInvalidInput, strategy)
	}
	switch kind {
	case "typesafe_systemone":
		if strategy != string(classify.StrategyPerTagNoul) && strategy != string(classify.StrategySingleChoice) {
			return "", "", fmt.Errorf("%w: %s cannot use strategy %q", ErrInvalidInput, kind, strategy)
		}
	case "llm_structured":
		if strategy != string(classify.StrategyJSONMultiLabel) {
			return "", "", fmt.Errorf("%w: %s cannot use strategy %q", ErrInvalidInput, kind, strategy)
		}
	default:
		return "", "", fmt.Errorf("%w: unsupported classifier_kind %q", ErrInvalidInput, kind)
	}
	return kind, strategy, nil
}

func policyTriggerEvents(create, update bool) []string {
	events := make([]string, 0, 2)
	if create {
		events = append(events, string(TriggerTaskCreated))
	}
	if update {
		events = append(events, string(TriggerTaskUpdated))
	}
	return events
}

func parsePolicyConfidence(raw string) (*float64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || value < 0 || value > 1 {
		return nil, errors.New("min_confidence must be a number in [0,1]")
	}
	return &value, nil
}

func policyMinConfidenceValue(requested *float64, fallback float64) float64 {
	if requested != nil {
		return *requested
	}
	if fallback < 0 || fallback > 1 {
		return defaultPolicyMinConfidence
	}
	return fallback
}

func policyMaxTagsValue(requested int32, fallback int) int {
	if requested > 0 {
		return int(requested)
	}
	if fallback < 1 || fallback > 20 {
		return defaultPolicyMaxTags
	}
	return fallback
}

func normalizePolicyInstructions(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if utf8.RuneCountInString(trimmed) > maxPolicyInstructionsRunes {
		return "", fmt.Errorf("custom_instructions must be at most %d characters", maxPolicyInstructionsRunes)
	}
	redacted, _ := protocol.DefaultRedactor.RedactText(trimmed)
	return redacted, nil
}

func numericFromFloat(value float64) pgtype.Numeric {
	var numeric pgtype.Numeric
	if err := numeric.Scan(strconv.FormatFloat(value, 'f', 3, 64)); err != nil {
		return pgtype.Numeric{}
	}
	return numeric
}

func isTerminalRunStatus(status string) bool {
	switch status {
	case "succeeded", "failed", "skipped":
		return true
	default:
		return false
	}
}

func (a *API) validatePolicyModelTx(ctx context.Context, tx pgx.Tx, modelID uuid.UUID, providerID *uuid.UUID) error {
	models, err := db.New(tx).TaggingModelConfigs(ctx, []pgtype.UUID{uuidToPG(modelID)})
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return fmt.Errorf("%w: model_id does not exist", ErrInvalidInput)
	}
	if providerID != nil && pgToUUID(models[0].ProviderID) != *providerID {
		return fmt.Errorf("%w: model_provider_id does not match model_id", ErrInvalidInput)
	}
	return nil
}

func policyProtoFromWorkspaceRow(row db.TaggingPolicyByWorkspaceRow) (*taggingv1.TaggingPolicy, error) {
	return buildPolicyProto(policyRow{
		ID: pgToUUID(row.ID), WorkspaceID: pgToUUID(row.WorkspaceID),
		Enabled: row.IsEnabled, ClassifierKind: row.ClassifierKind, Strategy: row.Strategy,
		ModelID: row.ModelID, ModelProviderID: row.ModelProviderID,
		TriggerEvents: row.TriggerEvents, MinConfidence: row.MinConfidence,
		MaxTags: row.MaxTags, AutoApply: row.AutoApply,
		AllowNewTagSuggestions: row.AllowNewTagSuggestions, Metadata: row.Metadata,
		CustomInstructions: row.CustomInstructions, Version: row.Version,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		RequestsPerMinute: row.RequestsPerMinute,
	})
}

func policyProtoFromListRow(row db.TaggingListPoliciesRow) (*taggingv1.TaggingPolicy, error) {
	return buildPolicyProto(policyRow{
		ID: pgToUUID(row.ID), WorkspaceID: pgToUUID(row.WorkspaceID),
		Enabled: row.IsEnabled, ClassifierKind: row.ClassifierKind, Strategy: row.Strategy,
		ModelID: row.ModelID, ModelProviderID: row.ModelProviderID,
		TriggerEvents: row.TriggerEvents, MinConfidence: row.MinConfidence,
		MaxTags: row.MaxTags, AutoApply: row.AutoApply,
		AllowNewTagSuggestions: row.AllowNewTagSuggestions, Metadata: row.Metadata,
		CustomInstructions: row.CustomInstructions, Version: row.Version,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		RequestsPerMinute: row.RequestsPerMinute,
	})
}

type policyRow struct {
	ID                     uuid.UUID
	WorkspaceID            uuid.UUID
	Enabled                bool
	ClassifierKind         string
	Strategy               string
	ModelID                pgtype.UUID
	ModelProviderID        pgtype.UUID
	TriggerEvents          []string
	MinConfidence          pgtype.Numeric
	MaxTags                int16
	AutoApply              bool
	AllowNewTagSuggestions bool
	Metadata               []byte
	CustomInstructions     string
	Version                int32
	CreatedAt              pgtype.Timestamptz
	UpdatedAt              pgtype.Timestamptz
	RequestsPerMinute      int32
}

func buildPolicyProto(row policyRow) (*taggingv1.TaggingPolicy, error) {
	confidence, err := numericFloat(row.MinConfidence)
	if err != nil {
		return nil, err
	}
	policy := &taggingv1.TaggingPolicy{
		Id:                     row.ID.String(),
		WorkspaceId:            row.WorkspaceID.String(),
		Enabled:                row.Enabled,
		ClassifyOnCreate:       containsString(row.TriggerEvents, string(TriggerTaskCreated)),
		ClassifyOnUpdate:       containsString(row.TriggerEvents, string(TriggerTaskUpdated)),
		AllowNewTagSuggestions: row.AllowNewTagSuggestions,
		AutoApply:              row.AutoApply,
		MinConfidence:          normalizeConfidence(strconv.FormatFloat(confidence, 'f', 6, 64)),
		MaxTags:                int32(row.MaxTags),
		ClassifierKind:         row.ClassifierKind,
		Strategy:               row.Strategy,
		CustomInstructions:     row.CustomInstructions,
		MetadataJson:           string(ensureJSONObject(row.Metadata)),
		Version:                row.Version,
		RequestsPerMinute:      row.RequestsPerMinute,
	}
	if id := pgToUUID(row.ModelID); id != uuid.Nil {
		policy.ModelId = id.String()
	}
	if id := pgToUUID(row.ModelProviderID); id != uuid.Nil {
		policy.ModelProviderId = id.String()
	}
	if row.CreatedAt.Valid {
		policy.CreatedAt = timestamppb.New(row.CreatedAt.Time)
	}
	if row.UpdatedAt.Valid {
		policy.UpdatedAt = timestamppb.New(row.UpdatedAt.Time)
	}
	return policy, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
