package tagging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/modelcatalog"
	"github.com/devcxl/agent-mesh/internal/llm/classify"
)

// pgStore is the production Store. Every method runs inside db.WithSystemTx:
// the worker has no authenticated actor and the tagging tables are FORCE RLS,
// so only system mode may read/write them. User input never controls the mode.
type pgStore struct {
	pool *pgxpool.Pool
}

// NewStore builds a PostgreSQL-backed tagging Store.
func NewStore(pool *pgxpool.Pool) Store {
	return &pgStore{pool: pool}
}

// ReconcileCandidates lists recently updated active tasks that have no
// classification run created at or after the update. The caller still goes
// through EnqueueRun, which re-checks the policy trigger allow-list and input
// hash before inserting.
func (s *pgStore) ReconcileCandidates(ctx context.Context, since time.Time, limit int) ([]uuid.UUID, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []uuid.UUID
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).TaggingReconcileCandidates(ctx, db.TaggingReconcileCandidatesParams{
			UpdatedSince: pgtype.Timestamptz{Time: since, Valid: true},
			LimitCount:   int32(limit),
		})
		if qErr != nil {
			return qErr
		}
		out = make([]uuid.UUID, 0, len(rows))
		for _, id := range rows {
			out = append(out, pgToUUID(id))
		}
		return nil
	})
	return out, err
}

func (s *pgStore) EnqueueRun(ctx context.Context, taskID uuid.UUID, trigger string, maxAttempts int, force bool) (uuid.UUID, error) {
	var runID uuid.UUID
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		got, qErr := db.New(tx).TaggingEnqueueRun(ctx, db.TaggingEnqueueRunParams{
			TaskID:       uuidToPG(taskID),
			TriggerEvent: trigger,
			MaxAttempts:  int32(maxAttempts),
			Force:        force,
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return qErr
		}
		runID = pgToUUID(got)
		return nil
	})
	return runID, err
}

func (s *pgStore) ReapClaims(ctx context.Context, limit int) error {
	if limit <= 0 {
		limit = DefaultReapLimit
	}
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return db.New(tx).TaggingReapClaims(ctx, int32(limit))
	})
}

func (s *pgStore) ClaimRuns(ctx context.Context, workerID string, batchSize, leaseSeconds int) ([]RunView, error) {
	var runs []RunView
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).TaggingClaimRuns(ctx, db.TaggingClaimRunsParams{
			WorkerID:     workerID,
			BatchSize:    int32(batchSize),
			LeaseSeconds: int32(leaseSeconds),
		})
		if qErr != nil {
			return qErr
		}
		runs = make([]RunView, 0, len(rows))
		for _, row := range rows {
			runs = append(runs, runViewFromRow(row))
		}
		// claim_tag_classification_runs picks rows in (created_at, id) order but
		// UPDATE ... RETURNING does not preserve it, so re-sort here: the worker
		// admits runs best-effort oldest-first, which decides who wins the
		// per-policy rate limit / circuit breaker budget.
		sort.Slice(runs, func(i, j int) bool {
			if !runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
				return runs[i].CreatedAt.Before(runs[j].CreatedAt)
			}
			return runs[i].ID.String() < runs[j].ID.String()
		})
		return nil
	})
	return runs, err
}

func (s *pgStore) Heartbeat(ctx context.Context, runID, claimToken uuid.UUID, leaseSeconds int) (bool, error) {
	renewed := false
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, qErr := db.New(tx).TaggingHeartbeatRun(ctx, db.TaggingHeartbeatRunParams{
			LeaseSeconds: int32(leaseSeconds),
			ID:           uuidToPG(runID),
			ClaimToken:   uuidToPG(claimToken),
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return qErr
		}
		renewed = true
		return nil
	})
	return renewed, err
}

func (s *pgStore) Fail(ctx context.Context, params FailParams) (string, error) {
	var status string
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		got, qErr := db.New(tx).TaggingFailRun(ctx, db.TaggingFailRunParams{
			ID:         uuidToPG(params.RunID),
			ClaimToken: uuidToPG(params.ClaimToken),
			ErrorCode:  params.ErrorCode,
			Error:      params.Error,
			Retry:      params.Retry,
		})
		if qErr != nil {
			return qErr
		}
		status = got
		return nil
	})
	return status, err
}

func (s *pgStore) Defer(ctx context.Context, params DeferParams) (bool, error) {
	if params.RetryAfter < time.Second {
		params.RetryAfter = time.Minute
	}
	deferred := false
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, qErr := db.New(tx).TaggingDeferRun(ctx, db.TaggingDeferRunParams{
			ErrorCode:         params.ErrorCode,
			Error:             params.Error,
			RetryAfterSeconds: int32(params.RetryAfter / time.Second),
			ID:                uuidToPG(params.RunID),
			ClaimToken:        uuidToPG(params.ClaimToken),
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return nil
			}
			return qErr
		}
		deferred = true
		return nil
	})
	return deferred, err
}

func (s *pgStore) Complete(ctx context.Context, params CompleteParams) (*CompleteResult, error) {
	var out *CompleteResult
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		raw, qErr := db.New(tx).TaggingCompleteRun(ctx, db.TaggingCompleteRunParams{
			ID:            uuidToPG(params.RunID),
			ClaimToken:    uuidToPG(params.ClaimToken),
			Suggestions:   ensureJSONArray(params.Suggestions),
			AppliedTagIds: uuidsToPG(params.AppliedTagIDs),
			ModelID:       uuidPtrToPG(params.ModelID),
			LatencyMs:     params.LatencyMS,
			TokenUsage:    ensureJSONObject(params.TokenUsageJSON),
		})
		if qErr != nil {
			return qErr
		}
		var row struct {
			Completed     bool     `json:"out_completed"`
			AppliedTagIDs []string `json:"out_applied_tag_ids"`
			TaskEventID   *string  `json:"out_task_event_id"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return fmt.Errorf("tagging: decode completion result: %w", err)
		}
		result := &CompleteResult{Completed: row.Completed}
		for _, value := range row.AppliedTagIDs {
			if id, err := uuid.Parse(value); err == nil {
				result.AppliedTagIDs = append(result.AppliedTagIDs, id)
			}
		}
		if row.TaskEventID != nil {
			if id, err := uuid.Parse(*row.TaskEventID); err == nil {
				result.TaskEventID = &id
			}
		}
		out = result
		return nil
	})
	return out, err
}

func (s *pgStore) Policy(ctx context.Context, policyID uuid.UUID) (*Policy, error) {
	var policy *Policy
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).TaggingPolicyByID(ctx, uuidToPG(policyID))
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrPolicyNotFound
			}
			return qErr
		}
		minConfidence, err := numericFloat(row.MinConfidence)
		if err != nil {
			return err
		}
		policy = &Policy{
			ID:                     pgToUUID(row.ID),
			WorkspaceID:            pgToUUID(row.WorkspaceID),
			Enabled:                row.IsEnabled,
			ClassifierKind:         row.ClassifierKind,
			Strategy:               row.Strategy,
			ModelID:                pgToUUIDPtr(row.ModelID),
			ModelProviderID:        pgToUUIDPtr(row.ModelProviderID),
			TriggerEvents:          row.TriggerEvents,
			MinConfidence:          minConfidence,
			MaxTags:                int(row.MaxTags),
			AutoApply:              row.AutoApply,
			AllowNewTagSuggestions: row.AllowNewTagSuggestions,
			CustomInstructions:     row.CustomInstructions,
			Metadata:               row.Metadata,
			Version:                row.Version,
			RequestsPerMinute:      row.RequestsPerMinute,
			ConsecutiveFailures:    row.ConsecutiveFailures,
			CircuitOpenUntil:       pgToTimePtr(row.CircuitOpenUntil),
			CreatedAt:              pgToTime(row.CreatedAt),
			UpdatedAt:              pgToTime(row.UpdatedAt),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return policy, nil
}

func (s *pgStore) PolicyByWorkspace(ctx context.Context, workspaceID uuid.UUID) (*Policy, error) {
	var policy *Policy
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).TaggingPolicyByWorkspace(ctx, uuidToPG(workspaceID))
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrPolicyNotFound
			}
			return qErr
		}
		minConfidence, err := numericFloat(row.MinConfidence)
		if err != nil {
			return err
		}
		policy = &Policy{
			ID:                     pgToUUID(row.ID),
			WorkspaceID:            pgToUUID(row.WorkspaceID),
			Enabled:                row.IsEnabled,
			ClassifierKind:         row.ClassifierKind,
			Strategy:               row.Strategy,
			ModelID:                pgToUUIDPtr(row.ModelID),
			ModelProviderID:        pgToUUIDPtr(row.ModelProviderID),
			TriggerEvents:          row.TriggerEvents,
			MinConfidence:          minConfidence,
			MaxTags:                int(row.MaxTags),
			AutoApply:              row.AutoApply,
			AllowNewTagSuggestions: row.AllowNewTagSuggestions,
			CustomInstructions:     row.CustomInstructions,
			Metadata:               row.Metadata,
			Version:                row.Version,
			RequestsPerMinute:      row.RequestsPerMinute,
			ConsecutiveFailures:    row.ConsecutiveFailures,
			CircuitOpenUntil:       pgToTimePtr(row.CircuitOpenUntil),
			CreatedAt:              pgToTime(row.CreatedAt),
			UpdatedAt:              pgToTime(row.UpdatedAt),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return policy, nil
}

func (s *pgStore) Models(ctx context.Context, modelIDs []uuid.UUID) ([]ModelConfig, error) {
	if len(modelIDs) == 0 {
		return nil, nil
	}
	var models []ModelConfig
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).TaggingModelConfigs(ctx, uuidsToPG(modelIDs))
		if qErr != nil {
			return qErr
		}
		byID := make(map[uuid.UUID]ModelConfig, len(rows))
		for _, row := range rows {
			pricing, _ := decodeModelPricing(row.PricingPer1m)
			byID[pgToUUID(row.ID)] = ModelConfig{
				ModelID:          pgToUUID(row.ID),
				ProviderID:       pgToUUID(row.ProviderID),
				ModelCode:        row.ModelCode,
				Capabilities:     row.Capabilities,
				Pricing:          pricing,
				ProviderType:     row.ProviderType,
				BaseURL:          row.BaseUrl,
				SecretID:         pgToUUIDPtr(row.SecretID),
				DeviceEndpointID: pgToUUIDPtr(row.DeviceEndpointID),
				ExtraHeaders:     row.ExtraHeaders,
				ModelEnabled:     row.IsEnabled,
				ProviderEnabled:  row.ProviderIsEnabled,
			}
		}
		// Preserve the caller's (primary + fallback) order.
		models = make([]ModelConfig, 0, len(modelIDs))
		for _, id := range modelIDs {
			if model, ok := byID[id]; ok {
				models = append(models, model)
			}
		}
		return nil
	})
	return models, err
}

func (s *pgStore) Vocabulary(ctx context.Context, workspaceID uuid.UUID) ([]classify.Tag, error) {
	var tags []classify.Tag
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).TaggingActiveVocabulary(ctx, uuidToPG(workspaceID))
		if qErr != nil {
			return qErr
		}
		tags = make([]classify.Tag, 0, len(rows))
		for _, row := range rows {
			tags = append(tags, classify.Tag{
				ID:          pgToUUID(row.ID),
				Name:        row.Name,
				Description: row.Description,
			})
		}
		return nil
	})
	return tags, err
}

func (s *pgStore) DismissedTagIDs(ctx context.Context, workspaceID, taskID uuid.UUID) (map[uuid.UUID]struct{}, error) {
	dismissed := make(map[uuid.UUID]struct{})
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := db.New(tx).TaggingDismissedTagIDs(ctx, db.TaggingDismissedTagIDsParams{
			WorkspaceID: uuidToPG(workspaceID),
			TaskID:      uuidToPG(taskID),
		})
		if qErr != nil {
			return qErr
		}
		for _, row := range rows {
			if id := pgToUUID(row); id != uuid.Nil {
				dismissed[id] = struct{}{}
			}
		}
		return nil
	})
	return dismissed, err
}

// DismissedTagNames loads proposed-name dismissals (migration 00010) directly;
// sqlc has no query for this yet and both columns are system-scoped.
func (s *pgStore) DismissedTagNames(ctx context.Context, workspaceID, taskID uuid.UUID) (map[string]struct{}, error) {
	names := make(map[string]struct{})
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
SELECT proposed_name
FROM task_tag_dismissals
WHERE workspace_id = $1
  AND task_id = $2
  AND tag_id IS NULL
  AND proposed_name <> ''`, uuidToPG(workspaceID), uuidToPG(taskID))
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			if normalized := strings.ToLower(strings.TrimSpace(name)); normalized != "" {
				names[normalized] = struct{}{}
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

func (s *pgStore) AdmitDispatch(ctx context.Context, policyID, runID, claimToken uuid.UUID, leaseSeconds int) (Admission, error) {
	var admission Admission
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		lockKey := "agent_mesh.tagging.dispatch:" + policyID.String()
		if err := q.TaggingLockPolicy(ctx, lockKey); err != nil {
			return err
		}
		gate, qErr := q.TaggingPolicyGate(ctx, db.TaggingPolicyGateParams{
			ID:       uuidToPG(runID),
			PolicyID: uuidToPG(policyID),
		})
		if qErr != nil {
			if errors.Is(qErr, pgx.ErrNoRows) {
				return ErrPolicyNotFound
			}
			return qErr
		}
		admission = Admission{
			RecentDispatches:  gate.RecentDispatches,
			RequestsPerMinute: gate.RequestsPerMinute,
			CircuitOpenUntil:  pgToTimePtr(gate.CircuitOpenUntil),
		}
		switch {
		case !gate.IsEnabled:
			admission.Reason = "policy_disabled"
			return nil
		case gate.CircuitOpenUntil.Valid && gate.CircuitOpenUntil.Time.After(gate.DbNow.Time):
			admission.Reason = "circuit_open"
			return nil
		case gate.RecentDispatches >= gate.RequestsPerMinute:
			admission.Reason = "rate_limited"
			return nil
		}
		marked, qErr := q.TaggingMarkDispatch(ctx, db.TaggingMarkDispatchParams{
			LeaseSeconds: int32(leaseSeconds),
			ID:           uuidToPG(runID),
			ClaimToken:   uuidToPG(claimToken),
		})
		if qErr != nil {
			return qErr
		}
		if marked == 0 {
			admission.Reason = "lease_lost"
			return nil
		}
		admission.Allowed = true
		return nil
	})
	return admission, err
}

func (s *pgStore) RecordPolicyFailure(ctx context.Context, policyID uuid.UUID, threshold int, openFor time.Duration) (PolicyFailureState, error) {
	var state PolicyFailureState
	if threshold <= 0 {
		threshold = DefaultCircuitFailureThreshold
	}
	if openFor <= 0 {
		openFor = DefaultCircuitOpenSeconds * time.Second
	}
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		row, qErr := db.New(tx).TaggingRecordPolicyFailure(ctx, db.TaggingRecordPolicyFailureParams{
			FailureThreshold: int32(threshold),
			OpenSeconds:      int32(openFor / time.Second),
			PolicyID:         uuidToPG(policyID),
		})
		if qErr != nil {
			return qErr
		}
		state = PolicyFailureState{
			ConsecutiveFailures: row.ConsecutiveFailures,
			CircuitOpenUntil:    pgToTimePtr(row.CircuitOpenUntil),
		}
		return nil
	})
	return state, err
}

func (s *pgStore) RecordPolicySuccess(ctx context.Context, policyID uuid.UUID) error {
	return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return db.New(tx).TaggingResetPolicyCircuit(ctx, uuidToPG(policyID))
	})
}

// decodeModelPricing decodes the models.pricing_per_1m JSON into fixed-point
// micro-dollar pricing. Malformed pricing degrades to zero cost instead of
// failing classification.
func decodeModelPricing(raw []byte) (modelcatalog.ModelPricingMicros, error) {
	pb, err := modelcatalog.DecodePricingJSON(raw)
	if err != nil {
		return modelcatalog.ModelPricingMicros{}, err
	}
	return modelcatalog.ParseModelPricing(pb)
}

// ResolveDeviceEndpoint mirrors the llmgw resolution for providers bound to a
// WireGuard device endpoint (e.g. an internal Ollama instance).
func (s *pgStore) ResolveDeviceEndpoint(ctx context.Context, endpointID uuid.UUID) (string, *uuid.UUID, error) {
	var (
		protocol     string
		port         int32
		basePath     string
		authSecretID *uuid.UUID
		wgIP         *netip.Prefix
		deviceStatus string
	)
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT de.protocol, de.port, de.base_path, de.auth_secret_id, d.wg_ip, d.status
			FROM device_endpoints de
			JOIN devices d ON d.id = de.device_id
			WHERE de.id = $1`, endpointID,
		).Scan(&protocol, &port, &basePath, &authSecretID, &wgIP, &deviceStatus)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, fmt.Errorf("%w: device endpoint %s not found", ErrInvalidInput, endpointID)
		}
		return "", nil, err
	}
	if deviceStatus == "revoked" || wgIP == nil || !wgIP.Addr().IsValid() {
		return "", nil, fmt.Errorf("%w: device endpoint %s unavailable", ErrInvalidInput, endpointID)
	}
	scheme := protocol
	if scheme != "http" && scheme != "https" {
		scheme = "http"
	}
	if basePath != "" && !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	return fmt.Sprintf("%s://%s:%d%s", scheme, wgIP.Addr().String(), port, strings.TrimRight(basePath, "/")), authSecretID, nil
}
