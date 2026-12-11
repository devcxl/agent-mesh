package tagging

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	"github.com/devcxl/agent-mesh/gen/proto/tagging/v1/taggingv1connect"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

var _ taggingv1connect.TaggingServiceHandler = (*API)(nil)

const (
	defaultSuggestionPageSize = 50
	maxSuggestionPageSize     = 200
	defaultTagColor           = "#64748b"
	maxTagNameLen             = 64
	defaultTaggingIdemTTL     = idempotency.DefaultTTL
)

var (
	// ErrUnauthenticated means the request has no authenticated principal.
	ErrUnauthenticated = errors.New("tagging api: authenticated principal required")
	// ErrWorkspaceMismatch means the request workspace differs from the RLS scope.
	ErrWorkspaceMismatch = errors.New("tagging api: request workspace does not match scope")
	// ErrWorkspaceWriteDenied means the caller may read but not write the workspace.
	ErrWorkspaceWriteDenied = errors.New("tagging api: workspace write access required")
	// ErrSuggestionNotFound means the stored classifier run has no matching suggestion.
	ErrSuggestionNotFound = errors.New("tagging api: tag suggestion not found")
	// ErrTagNotFound means the tag is absent or outside the workspace.
	ErrTagNotFound = errors.New("tagging api: tag not found")
	// ErrTagArchived rejects accepting a tag that was archived after classification.
	ErrTagArchived = errors.New("tagging api: tag is archived")
	// ErrTagCycle rejects a parent_tag_id that would create an ancestry cycle.
	ErrTagCycle = errors.New("tagging api: tag hierarchy cycle")
	// ErrPolicyConflict rejects an upsert whose expected_version is stale.
	ErrPolicyConflict = errors.New("tagging api: policy version conflict")
	// ErrTaskNotFound means the task is absent or outside the workspace.
	ErrTaskNotFound = errors.New("tagging api: task not found")
)

// APIConfig wires the tagging review RPC surface.
type APIConfig struct {
	Pool           *pgxpool.Pool
	Publisher      EventPublisher
	ScopeExtractor func(ctx context.Context) (db.Scope, bool)
	Now            func() time.Time
	// Policies is shared with the worker; an upsert invalidates the cached
	// policy so the next classification uses the new version immediately.
	Policies *PolicyCache
}

// API implements taggingv1connect.TaggingServiceHandler on the Hub.
type API struct {
	pool           *pgxpool.Pool
	publisher      EventPublisher
	scopeExtractor func(ctx context.Context) (db.Scope, bool)
	now            func() time.Time
	policies       *PolicyCache
}

// NewAPI validates cfg and applies safe defaults.
func NewAPI(cfg APIConfig) (*API, error) {
	if cfg.Pool == nil {
		return nil, db.ErrNilPool
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	var extractor func(ctx context.Context) (db.Scope, bool)
	if cfg.ScopeExtractor != nil {
		extractor = cfg.ScopeExtractor
	}
	policies := cfg.Policies
	if policies == nil {
		policies = NewPolicyCache(PolicyCacheConfig{})
	}
	return &API{
		pool: cfg.Pool, publisher: cfg.Publisher, scopeExtractor: extractor,
		now: now, policies: policies,
	}, nil
}

// ListTagSuggestions returns pending classifier proposals, newest first.
func (a *API) ListTagSuggestions(
	ctx context.Context,
	req *connect.Request[taggingv1.ListTagSuggestionsRequest],
) (*connect.Response[taggingv1.ListTagSuggestionsResponse], error) {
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
	var taskFilter = uuid.Nil
	if raw := strings.TrimSpace(req.Msg.GetTaskId()); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
		}
		taskFilter = id
	}

	var rows []db.TaggingListSuggestionRowsRow
	err = db.WithScopeReadOnlyTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var qErr error
		rows, qErr = db.New(tx).TaggingListSuggestionRows(ctx, db.TaggingListSuggestionRowsParams{
			WorkspaceID: uuidToPG(workspaceID),
			TaskID:      uuidToPG(taskFilter),
			RowLimit:    int32(pageSize + 1),
			RowOffset:   int32(offset),
		})
		return qErr
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}

	resp := &taggingv1.ListTagSuggestionsResponse{Suggestions: make([]*taggingv1.TagSuggestion, 0, min(len(rows), pageSize))}
	for i, row := range rows {
		if i >= pageSize {
			resp.NextPageToken = encodeOffsetToken(offset + pageSize)
			break
		}
		suggestion := &taggingv1.TagSuggestion{
			WorkspaceId:     workspaceID.String(),
			TaskId:          pgToUUID(row.TaskID).String(),
			TaskTitle:       row.TaskTitle,
			ClassifierRunId: pgToUUID(row.ClassifierRunID).String(),
			TagId:           row.TagID,
			TagName:         row.TagName,
			ProposedName:    row.ProposedName,
			Reason:          row.Reason,
			Confidence:      normalizeConfidence(row.Confidence),
			Source:          taskv1.TagSource_TAG_SOURCE_CLASSIFIER,
		}
		if row.ClassifiedAt.Valid {
			suggestion.ClassifiedAt = timestamppb.New(row.ClassifiedAt.Time)
		}
		resp.Suggestions = append(resp.Suggestions, suggestion)
	}
	return connect.NewResponse(resp), nil
}

// AcceptTagSuggestion applies one proposal: it links the tag, clears any
// dismissal, appends the run's applied_tag_ids and emits tag_added.
func (a *API) AcceptTagSuggestion(
	ctx context.Context,
	req *connect.Request[taggingv1.AcceptTagSuggestionRequest],
) (*connect.Response[taggingv1.AcceptTagSuggestionResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	taskID, err := parseUUIDField(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	runID, err := parseUUIDField(req.Msg.GetClassifierRunId(), "classifier_run_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	requestedTagID, err := optionalUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	proposedName := strings.TrimSpace(req.Msg.GetProposedName())
	if requestedTagID == nil && proposedName == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tag_id or proposed_name is required"))
	}

	var resp *taggingv1.AcceptTagSuggestionResponse
	var events []*taskv1.TaskEvent
	var idemKey string
	replayed := false
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.AcceptTagSuggestionResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.accept_suggestion",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		q := db.New(tx)
		run, err := q.TaggingRunForTask(ctx, db.TaggingRunForTaskParams{
			ID:          uuidToPG(runID),
			TaskID:      uuidToPG(taskID),
			WorkspaceID: uuidToPG(workspaceID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSuggestionNotFound
			}
			return err
		}
		stored, err := findStoredSuggestion(run.Suggestions, requestedTagID, proposedName)
		if err != nil {
			return err
		}
		tag, tagCreated, err := a.resolveAcceptedTag(ctx, tx, workspaceID, stored, proposedName)
		if err != nil {
			return err
		}
		if _, err := q.TaggingDeleteDismissal(ctx, db.TaggingDeleteDismissalParams{
			WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), TagID: tag.ID,
		}); err != nil {
			return err
		}
		if stored.TagID == uuid.Nil {
			// Accepting a draft must clear the negative feedback keyed by the
			// normalized proposed name, otherwise the row could keep hiding a
			// future suggestion for the same name.
			proposed, err := normalizeProposedName(firstNonEmptyString(stored.ProposedName, proposedName))
			if err != nil {
				return err
			}
			if _, err := q.TaggingDeleteProposedDismissal(ctx, db.TaggingDeleteProposedDismissalParams{
				WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), ProposedName: proposed,
			}); err != nil {
				return err
			}
		}
		if err := q.TaggingUpsertClassifierLink(ctx, db.TaggingUpsertClassifierLinkParams{
			TaskID:           uuidToPG(taskID),
			TagID:            tag.ID,
			WorkspaceID:      uuidToPG(workspaceID),
			ConfidenceText:   normalizeConfidence(confidenceString(stored.Confidence)),
			ClassifierRunID:  uuidToPG(runID),
			AssignedByUserID: uuidPtrToPG(scope.UserID),
			Reason:           stored.Reason,
		}); err != nil {
			return err
		}
		if err := q.TaggingAppendAppliedTag(ctx, db.TaggingAppendAppliedTagParams{
			TagID: tag.ID, ID: uuidToPG(runID), WorkspaceID: uuidToPG(workspaceID),
		}); err != nil {
			return err
		}
		link, err := q.TaggingLinkByTaskTag(ctx, db.TaggingLinkByTaskTagParams{
			WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), TagID: tag.ID,
		})
		if err != nil {
			return err
		}
		ev, err := appendTaskEvent(ctx, tx, workspaceID, taskID, scope,
			taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED,
			map[string]any{
				"kind":              "tag_added",
				"task_id":           taskID.String(),
				"tag_id":            pgToUUID(tag.ID).String(),
				"tag_name":          tag.Name,
				"source":            "classifier",
				"classifier_run_id": runID.String(),
				"confidence":        normalizeConfidence(confidenceString(stored.Confidence)),
			})
		if err != nil {
			return err
		}
		events = append(events, ev)
		resp = &taggingv1.AcceptTagSuggestionResponse{
			Link:       linkRowToProto(link),
			Tag:        tagToProto(tag),
			TagCreated: tagCreated,
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	// Publish whenever this call produced a fresh mutation. Idempotent requests
	// are not replayed only when they did real work, so keyed accepts must still
	// broadcast their tag_added event.
	if !replayed {
		for _, ev := range events {
			a.publishTaskEvent(ctx, workspaceID, ev)
		}
	}
	return connect.NewResponse(resp), nil
}

// DismissTagSuggestion records negative feedback for exactly one target:
// an existing vocabulary tag (tag_id) or an allow_new_tag_suggestions draft
// (proposed_name). A classifier link is removed only for tag ids; a draft has
// no link to remove.
func (a *API) DismissTagSuggestion(
	ctx context.Context,
	req *connect.Request[taggingv1.DismissTagSuggestionRequest],
) (*connect.Response[taggingv1.DismissTagSuggestionResponse], error) {
	workspaceID, scope, err := a.resolveScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, mapTaggingError(err)
	}
	taskID, err := parseUUIDField(req.Msg.GetTaskId(), "task_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tagID, err := optionalUUIDField(req.Msg.GetTagId(), "tag_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	proposedName, err := resolveDismissTarget(tagID, req.Msg.GetProposedName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	runID, err := optionalUUIDField(req.Msg.GetClassifierRunId(), "classifier_run_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var resp *taggingv1.DismissTagSuggestionResponse
	var events []*taskv1.TaskEvent
	var idemKey string
	replayed := false
	err = db.WithScopeTx(ctx, a.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		idemKey = strings.TrimSpace(req.Msg.GetIdempotencyKey())
		if idemKey != "" {
			cached := &taggingv1.DismissTagSuggestionResponse{}
			wasReplayed, err := idempotency.Acquire(ctx, tx, workspaceID, idemKey, "tagging.dismiss_suggestion",
				req.Msg, cached, a.now(), defaultTaggingIdemTTL)
			if err != nil {
				return err
			}
			if wasReplayed {
				replayed = true
				resp = cached
				return nil
			}
		}
		q := db.New(tx)
		if runID != nil {
			if _, err := q.TaggingRunForTask(ctx, db.TaggingRunForTaskParams{
				ID: uuidToPG(*runID), TaskID: uuidToPG(taskID), WorkspaceID: uuidToPG(workspaceID),
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		var (
			tagName     string
			linkRemoved bool
		)
		if tagID != nil {
			tag, err := q.TaggingTagByID(ctx, db.TaggingTagByIDParams{ID: uuidToPG(*tagID), WorkspaceID: uuidToPG(workspaceID)})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrTagNotFound
				}
				return err
			}
			tagName = tag.Name
			if err := q.TaggingUpsertDismissal(ctx, db.TaggingUpsertDismissalParams{
				WorkspaceID:        uuidToPG(workspaceID),
				TaskID:             uuidToPG(taskID),
				TagID:              uuidToPG(*tagID),
				DismissedByUserID:  uuidPtrToPG(scope.UserID),
				DismissedFromRunID: uuidPtrToPG(runID),
				Reason:             optionalTrimmedString(req.Msg.GetReason()),
			}); err != nil {
				return err
			}
			removed, err := q.TaggingDeleteClassifierLink(ctx, db.TaggingDeleteClassifierLinkParams{
				WorkspaceID: uuidToPG(workspaceID), TaskID: uuidToPG(taskID), TagID: uuidToPG(*tagID),
			})
			if err != nil {
				return err
			}
			if removed > 0 {
				linkRemoved = true
				ev, err := appendTaskEvent(ctx, tx, workspaceID, taskID, scope,
					taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED,
					map[string]any{
						"kind": "tag_removed", "task_id": taskID.String(),
						"tag_id": tagID.String(), "tag_name": tag.Name, "source": "classifier",
					})
				if err != nil {
					return err
				}
				events = append(events, ev)
			}
		} else {
			tagName = proposedName
			if err := q.TaggingUpsertProposedDismissal(ctx, db.TaggingUpsertProposedDismissalParams{
				WorkspaceID:        uuidToPG(workspaceID),
				TaskID:             uuidToPG(taskID),
				ProposedName:       proposedName,
				DismissedByUserID:  uuidPtrToPG(scope.UserID),
				DismissedFromRunID: uuidPtrToPG(runID),
				Reason:             optionalTrimmedString(req.Msg.GetReason()),
			}); err != nil {
				return err
			}
		}
		dismissedPayload := map[string]any{
			"kind": "tag_dismissed", "task_id": taskID.String(),
			"tag_name": tagName, "reason": req.Msg.GetReason(),
		}
		if tagID != nil {
			dismissedPayload["tag_id"] = tagID.String()
		} else {
			dismissedPayload["proposed_name"] = proposedName
		}
		if runID != nil {
			dismissedPayload["classifier_run_id"] = runID.String()
		}
		ev, err := appendTaskEvent(ctx, tx, workspaceID, taskID, scope,
			taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED, dismissedPayload)
		if err != nil {
			return err
		}
		events = append(events, ev)
		resp = &taggingv1.DismissTagSuggestionResponse{Dismissed: true, ClassifierLinkRemoved: linkRemoved}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, workspaceID, idemKey, resp)
		}
		return nil
	})
	if err != nil {
		return nil, mapTaggingError(err)
	}
	if !replayed {
		for _, ev := range events {
			a.publishTaskEvent(ctx, workspaceID, ev)
		}
	}
	return connect.NewResponse(resp), nil
}

// resolveAcceptedTag returns the tag to link, creating or restoring it when the
// suggestion carried only a proposed name.
func (a *API) resolveAcceptedTag(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, stored storedSuggestion, requestedName string) (db.TaskTag, bool, error) {
	q := db.New(tx)
	if stored.TagID != uuid.Nil {
		tag, err := q.TaggingTagByID(ctx, db.TaggingTagByIDParams{ID: uuidToPG(stored.TagID), WorkspaceID: uuidToPG(workspaceID)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return db.TaskTag{}, false, ErrTagNotFound
			}
			return db.TaskTag{}, false, err
		}
		if tag.IsArchived {
			return db.TaskTag{}, false, ErrTagArchived
		}
		return tag, false, nil
	}
	name, err := normalizeProposedName(firstNonEmptyString(stored.ProposedName, requestedName))
	if err != nil {
		return db.TaskTag{}, false, err
	}
	if existing, err := q.TaggingTagByNormalizedName(ctx, db.TaggingTagByNormalizedNameParams{WorkspaceID: uuidToPG(workspaceID), Name: name}); err == nil {
		if !existing.IsArchived {
			return existing, false, nil
		}
		// Restoring bumps tag_vocab_version via the 00008 trigger.
		restored, err := q.TaggingUnarchiveTag(ctx, db.TaggingUnarchiveTagParams{ID: existing.ID, WorkspaceID: uuidToPG(workspaceID)})
		if err != nil {
			return db.TaskTag{}, false, err
		}
		return restored, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return db.TaskTag{}, false, err
	}
	description := strings.TrimSpace(stored.Reason)
	tag, err := q.TaggingInsertTag(ctx, db.TaggingInsertTagParams{
		ID:          uuidToPG(uuid.New()),
		WorkspaceID: uuidToPG(workspaceID),
		Name:        name,
		Description: description,
		Color:       defaultTagColor,
		Metadata:    []byte("{}"),
	})
	if err != nil {
		return db.TaskTag{}, false, err
	}
	return tag, true, nil
}
