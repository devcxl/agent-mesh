package tagging

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

type apiFixture struct {
	userID      uuid.UUID
	workspaceID uuid.UUID
	otherWSID   uuid.UUID
	boardID     uuid.UUID
	columnID    uuid.UUID
	taskID      uuid.UUID
	tagBackend  uuid.UUID
	tagFrontend uuid.UUID
	otherTag    uuid.UUID
	runID       uuid.UUID
}

func seedAPIFixture(t *testing.T, sysPool *pgxpool.Pool) *apiFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token := uuid.NewString()
	f := &apiFixture{
		userID: uuid.New(), workspaceID: uuid.New(), otherWSID: uuid.New(),
		boardID: uuid.New(), columnID: uuid.New(), taskID: uuid.New(),
		tagBackend: uuid.New(), tagFrontend: uuid.New(), otherTag: uuid.New(), runID: uuid.New(),
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Tag API User')`,
			f.userID, "tag-api-"+token+"@example.invalid"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, name, owner_user_id) VALUES ($1, $2, $3), ($4, $5, $3)`,
			f.workspaceID, "tag-api-ws-"+token, f.userID, f.otherWSID, "tag-api-other-"+token); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
			f.workspaceID, f.userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_boards (id, workspace_id, name) VALUES ($1, $2, $3)`,
			f.boardID, f.workspaceID, "tag-api-board-"+token); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
			VALUES ($1, $2, $3, 'Ready', 'ready', 1000, true)`, f.columnID, f.boardID, f.workspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tasks (id, board_id, workspace_id, column_id, title, description, priority, position)
			VALUES ($1, $2, $3, $4, 'Tag API task', 'classify me', 'P2', 1000)`,
			f.taskID, f.boardID, f.workspaceID, f.columnID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_tags (id, workspace_id, name, description) VALUES
			($1, $4, 'backend', 'server side'), ($2, $4, 'frontend', 'ui'), ($3, $5, 'other-ws-tag', 'x')`,
			f.tagBackend, f.tagFrontend, f.otherTag, f.workspaceID, f.otherWSID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tag_classification_policies (id, workspace_id, classifier_kind, strategy)
			VALUES ($1, $2, 'llm_structured', 'json_multi_label')`, uuid.New(), f.workspaceID); err != nil {
			return err
		}
		var policyID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM tag_classification_policies WHERE workspace_id = $1`, f.workspaceID).Scan(&policyID); err != nil {
			return err
		}
		suggestions := []map[string]any{
			{"tag_id": f.tagBackend.String(), "tag_name": "backend", "confidence": 0.93, "reason": "API"},
			{"tag_name": "infra", "proposed_name": "infra", "confidence": 0.71, "reason": "deploy"},
		}
		raw, _ := json.Marshal(suggestions)
		if _, err := tx.Exec(ctx, `INSERT INTO tag_classification_runs
			(id, workspace_id, policy_id, task_id, status, input_hash, suggestions, finished_at)
			VALUES ($1, $2, $3, $4, 'succeeded', $5, $6, now())`,
			f.runID, f.workspaceID, policyID, f.taskID, uuid.NewString(), raw); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed api fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		if err := db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, []uuid.UUID{f.workspaceID, f.otherWSID})
			return err
		}); err != nil {
			t.Logf("cleanup api fixture: %v", err)
		}
	})
	return f
}

func (f *apiFixture) scope() db.Scope {
	user, ws := f.userID, f.workspaceID
	return db.Scope{UserID: &user, WorkspaceID: &ws}
}

func newAPITestHarness(t *testing.T) (*API, *pgxpool.Pool, *pgxpool.Pool, *apiFixture) {
	t.Helper()
	return newAPITestHarnessWithPublisher(t, nil)
}

func newAPITestHarnessWithPublisher(t *testing.T, publisher EventPublisher) (*API, *pgxpool.Pool, *pgxpool.Pool, *apiFixture) {
	t.Helper()
	sysPool, appPool := db.OpenTestPools(t)
	f := seedAPIFixture(t, sysPool)
	api, err := NewAPI(APIConfig{
		Pool:      appPool,
		Publisher: publisher,
		ScopeExtractor: func(context.Context) (db.Scope, bool) {
			return f.scope(), true
		},
	})
	if err != nil {
		t.Fatalf("NewAPI: %v", err)
	}
	return api, sysPool, appPool, f
}

func TestAPIListAcceptDismissIntegration(t *testing.T) {
	api, sysPool, _, f := newAPITestHarness(t)
	ctx := context.Background()

	list, err := api.ListTagSuggestions(ctx, connect.NewRequest(&taggingv1.ListTagSuggestionsRequest{
		WorkspaceId: f.workspaceID.String(),
	}))
	if err != nil {
		t.Fatalf("ListTagSuggestions: %v", err)
	}
	if len(list.Msg.GetSuggestions()) != 2 {
		t.Fatalf("suggestions = %d, want 2", len(list.Msg.GetSuggestions()))
	}
	if got := list.Msg.GetSuggestions()[0].GetConfidence(); got != "0.930" {
		t.Fatalf("confidence = %q", got)
	}
	if list.Msg.GetSuggestions()[0].GetSource() != taskv1.TagSource_TAG_SOURCE_CLASSIFIER {
		t.Fatal("source not classifier")
	}

	// Seed a dismissal so accept must clear it.
	if _, err := api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		TagId:           f.tagFrontend.String(),
		ClassifierRunId: f.runID.String(),
	})); err != nil {
		t.Fatalf("dismiss frontend: %v", err)
	}

	acceptReq := &taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		ClassifierRunId: f.runID.String(),
		TagId:           f.tagBackend.String(),
		IdempotencyKey:  "accept-backend-1",
	}
	first, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(acceptReq))
	if err != nil {
		t.Fatalf("accept backend: %v", err)
	}
	if first.Msg.GetLink().GetSource() != taskv1.TagSource_TAG_SOURCE_CLASSIFIER || first.Msg.GetTagCreated() {
		t.Fatalf("unexpected accept response: %+v", first.Msg)
	}
	// Replay must not duplicate the event or link.
	replay, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(acceptReq))
	if err != nil {
		t.Fatalf("accept replay: %v", err)
	}
	if replay.Msg.GetLink().GetTagId() != first.Msg.GetLink().GetTagId() {
		t.Fatalf("replay link mismatch: %+v", replay.Msg)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_added'`, f.taskID); n != 1 {
		t.Fatalf("tag_added events = %d", n)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_tag_links WHERE task_id=$1`, f.taskID); n != 1 {
		t.Fatalf("links = %d", n)
	}
	var applied string
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT array_to_string(applied_tag_ids, ',') FROM tag_classification_runs WHERE id=$1`, f.runID).Scan(&applied)
	}); err != nil {
		t.Fatalf("load applied: %v", err)
	}
	if applied != f.tagBackend.String() {
		t.Fatalf("applied_tag_ids = %q", applied)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_tag_dismissals WHERE task_id=$1`, f.taskID); n != 1 {
		t.Fatalf("frontend dismissal should remain, got %d", n)
	}

	// Accepting the drafted proposal creates the tag.
	created, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(&taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		ClassifierRunId: f.runID.String(),
		ProposedName:    "infra",
		IdempotencyKey:  "accept-infra-1",
	}))
	if err != nil {
		t.Fatalf("accept proposed: %v", err)
	}
	if !created.Msg.GetTagCreated() || created.Msg.GetTag().GetName() != "infra" {
		t.Fatalf("proposed accept: %+v", created.Msg)
	}

	// Dismissing a classifier link removes it and writes both events.
	removed, err := api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		TagId:           f.tagBackend.String(),
		ClassifierRunId: f.runID.String(),
		Reason:          "not relevant",
	}))
	if err != nil {
		t.Fatalf("dismiss backend: %v", err)
	}
	if !removed.Msg.GetDismissed() || !removed.Msg.GetClassifierLinkRemoved() {
		t.Fatalf("dismiss response: %+v", removed.Msg)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_tag_links WHERE task_id=$1 AND tag_id=$2`, f.taskID, f.tagBackend); n != 0 {
		t.Fatalf("classifier link not removed: %d", n)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_removed'`, f.taskID); n != 1 {
		t.Fatalf("tag_removed events = %d", n)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='tag_dismissed'`, f.taskID); n != 2 {
		t.Fatalf("tag_dismissed events = %d", n)
	}

	// Exactly one target is required.
	_, err = api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("neither-target dismiss code = %v", connect.CodeOf(err))
	}
	_, err = api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:  f.workspaceID.String(),
		TaskId:       f.taskID.String(),
		TagId:        f.tagBackend.String(),
		ProposedName: "infra",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("both-target dismiss code = %v", connect.CodeOf(err))
	}

	// Accepted tags no longer appear as suggestions.
	list, err = api.ListTagSuggestions(ctx, connect.NewRequest(&taggingv1.ListTagSuggestionsRequest{
		WorkspaceId: f.workspaceID.String(),
	}))
	if err != nil {
		t.Fatalf("list after accept: %v", err)
	}
	for _, s := range list.Msg.GetSuggestions() {
		if s.GetTagId() == f.tagBackend.String() || s.GetProposedName() == "infra" {
			t.Fatalf("resolved suggestion still listed: %+v", s)
		}
	}
}

// TestAPIKeyedMutationsPublishSSE guards against the `idemKey == ""` regression:
// an idempotent-keyed accept/dismiss that does real work must still broadcast,
// while a replayed key must stay silent.
func TestAPIKeyedMutationsPublishSSE(t *testing.T) {
	publisher := &capturePublisher{}
	api, _, _, f := newAPITestHarnessWithPublisher(t, publisher)
	ctx := context.Background()

	acceptReq := &taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		ClassifierRunId: f.runID.String(),
		TagId:           f.tagBackend.String(),
		IdempotencyKey:  "keyed-accept-1",
	}
	if _, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(acceptReq)); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if got := len(publisher.snapshot()); got != 1 {
		t.Fatalf("keyed accept must publish one event, got %d", got)
	}
	if _, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(acceptReq)); err != nil {
		t.Fatalf("accept replay: %v", err)
	}
	if got := len(publisher.snapshot()); got != 1 {
		t.Fatalf("replayed accept must not re-publish, got %d events", got)
	}

	if _, err := api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		TagId:           f.tagFrontend.String(),
		ClassifierRunId: f.runID.String(),
		IdempotencyKey:  "keyed-dismiss-1",
	})); err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	if got := len(publisher.snapshot()); got != 2 {
		t.Fatalf("keyed dismiss must publish one event, got %d total", got)
	}
}

func TestAPIProposedNameDismissalIntegration(t *testing.T) {
	api, sysPool, appPool, f := newAPITestHarness(t)
	ctx := context.Background()

	listProposed := func() map[string]int {
		t.Helper()
		resp, err := api.ListTagSuggestions(ctx, connect.NewRequest(&taggingv1.ListTagSuggestionsRequest{
			WorkspaceId: f.workspaceID.String(),
		}))
		if err != nil {
			t.Fatalf("ListTagSuggestions: %v", err)
		}
		counts := make(map[string]int)
		for _, suggestion := range resp.Msg.GetSuggestions() {
			if suggestion.GetProposedName() == "infra" {
				counts[suggestion.GetTaskId()]++
			}
		}
		return counts
	}

	if got := listProposed()[f.taskID.String()]; got != 1 {
		t.Fatalf("initial infra suggestions for task = %d", got)
	}

	// Normalization: padding and case collapse to the stored lower-case name.
	dismissed, err := api.DismissTagSuggestion(ctx, connect.NewRequest(&taggingv1.DismissTagSuggestionRequest{
		WorkspaceId:  f.workspaceID.String(),
		TaskId:       f.taskID.String(),
		ProposedName: "  INFRA ",
		Reason:       "not a tag",
	}))
	if err != nil {
		t.Fatalf("dismiss proposed: %v", err)
	}
	if !dismissed.Msg.GetDismissed() || dismissed.Msg.GetClassifierLinkRemoved() {
		t.Fatalf("dismiss response: %+v", dismissed.Msg)
	}
	if n := countScalar(t, sysPool, `SELECT count(*)
		FROM task_tag_dismissals
		WHERE task_id=$1 AND tag_id IS NULL AND proposed_name='infra'`, f.taskID); n != 1 {
		t.Fatalf("proposed dismissal rows = %d", n)
	}
	if got := listProposed()[f.taskID.String()]; got != 0 {
		t.Fatalf("dismissed proposed suggestion still listed: %d", got)
	}

	// A re-classification pass writes a fresh run; the dismissal still hides the
	// proposal because listing joins the dismissal on the normalized name.
	var policyID uuid.UUID
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id FROM tag_classification_policies WHERE workspace_id=$1`, f.workspaceID).Scan(&policyID)
	}); err != nil {
		t.Fatalf("load policy: %v", err)
	}
	reclassifiedRun := uuid.New()
	reclassified, _ := json.Marshal([]map[string]any{
		{"tag_name": "infra", "proposed_name": "INFRA", "confidence": 0.68, "reason": "deploy"},
	})
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO tag_classification_runs
			(id, workspace_id, policy_id, task_id, status, input_hash, suggestions, finished_at)
			VALUES ($1, $2, $3, $4, 'succeeded', $5, $6, now())`,
			reclassifiedRun, f.workspaceID, policyID, f.taskID, uuid.NewString(), reclassified)
		return err
	}); err != nil {
		t.Fatalf("insert reclassified run: %v", err)
	}
	if got := listProposed()[f.taskID.String()]; got != 0 {
		t.Fatalf("re-classified proposed suggestion leaked past dismissal: %d", got)
	}

	// Dismissal is per task: the same proposed name on another task stays visible.
	otherTask := uuid.New()
	otherRun := uuid.New()
	otherSuggestions, _ := json.Marshal([]map[string]any{
		{"tag_name": "infra", "proposed_name": "infra", "confidence": 0.61, "reason": "infra work"},
	})
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tasks (id, board_id, workspace_id, column_id, title, description, priority, position)
			VALUES ($1, $2, $3, $4, 'Second tag API task', 'same proposal', 'P2', 1001)`,
			otherTask, f.boardID, f.workspaceID, f.columnID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tag_classification_runs
			(id, workspace_id, policy_id, task_id, status, input_hash, suggestions, finished_at)
			VALUES ($1, $2, $3, $4, 'succeeded', $5, $6, now())`,
			otherRun, f.workspaceID, policyID, otherTask, uuid.NewString(), otherSuggestions)
		return err
	}); err != nil {
		t.Fatalf("insert second task/run: %v", err)
	}
	counts := listProposed()
	if counts[f.taskID.String()] != 0 || counts[otherTask.String()] != 1 {
		t.Fatalf("cross-task leakage: %+v", counts)
	}

	// Accepting the draft creates/reuses the tag and clears the proposed-name
	// dismissal for that task only.
	accepted, err := api.AcceptTagSuggestion(ctx, connect.NewRequest(&taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     f.workspaceID.String(),
		TaskId:          f.taskID.String(),
		ClassifierRunId: reclassifiedRun.String(),
		ProposedName:    "infra",
		IdempotencyKey:  "accept-infra-after-dismiss",
	}))
	if err != nil {
		t.Fatalf("accept proposed: %v", err)
	}
	if !accepted.Msg.GetTagCreated() || accepted.Msg.GetTag().GetName() != "infra" {
		t.Fatalf("accept response: %+v", accepted.Msg)
	}
	if n := countScalar(t, sysPool, `SELECT count(*)
		FROM task_tag_dismissals WHERE task_id=$1 AND tag_id IS NULL`, f.taskID); n != 0 {
		t.Fatalf("proposed dismissal not cleared on accept: %d", n)
	}
	counts = listProposed()
	if counts[f.taskID.String()] != 0 || counts[otherTask.String()] != 1 {
		t.Fatalf("post-accept listing: %+v", counts)
	}

	// RLS: the same application role cannot write a dismissal for a workspace
	// the principal is not a member of, even when the task id is valid.
	otherBoard, otherColumn, otherTag := uuid.New(), uuid.New(), uuid.New()
	otherWSTask := uuid.New()
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO task_boards (id, workspace_id, name)
			VALUES ($1, $2, 'other tag api board')`, otherBoard, f.otherWSID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
			VALUES ($1, $2, $3, 'Ready', 'ready', 1000, true)`, otherColumn, otherBoard, f.otherWSID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position)
			VALUES ($1, $2, $3, $4, 'other workspace task', 'P2', 1000)`,
			otherWSTask, otherBoard, f.otherWSID, otherColumn); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO task_tags (id, workspace_id, name) VALUES ($1, $2, 'other-ws-proposal')`,
			otherTag, f.otherWSID)
		return err
	}); err != nil {
		t.Fatalf("seed other-workspace fixture: %v", err)
	}
	user, otherWS := f.userID, f.otherWSID
	err = db.WithScopeTx(ctx, appPool, db.Scope{UserID: &user, WorkspaceID: &otherWS},
		func(ctx context.Context, tx pgx.Tx) error {
			_, execErr := tx.Exec(ctx, `INSERT INTO task_tag_dismissals (workspace_id, task_id, proposed_name)
				VALUES ($1, $2, 'leak')`, f.otherWSID, otherWSTask)
			return execErr
		})
	if err == nil {
		t.Fatal("expected RLS denial writing a dismissal to another workspace")
	}
}

func TestAPIVocabularyAndRLSIntegration(t *testing.T) {
	api, sysPool, appPool, f := newAPITestHarness(t)
	ctx := context.Background()

	tags, err := api.ListTags(ctx, connect.NewRequest(&taggingv1.ListTagsRequest{WorkspaceId: f.workspaceID.String()}))
	if err != nil || len(tags.Msg.GetTags()) != 2 {
		t.Fatalf("ListTags: %v %d", err, len(tags.Msg.GetTags()))
	}

	beforeVersion := countScalar(t, sysPool, `SELECT tag_vocab_version FROM workspaces WHERE id=$1`, f.workspaceID)
	upsert, err := api.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId:    f.workspaceID.String(),
		Name:           "payments",
		Description:    "billing",
		Color:          "#112233",
		MetadataJson:   `{"owner":"fin"}`,
		IdempotencyKey: "upsert-payments",
	}))
	if err != nil {
		t.Fatalf("UpsertTag: %v", err)
	}
	if !upsert.Msg.GetCreated() || upsert.Msg.GetTag().GetName() != "payments" {
		t.Fatalf("upsert response: %+v", upsert.Msg)
	}
	tagID := upsert.Msg.GetTag().GetId()
	if after := countScalar(t, sysPool, `SELECT tag_vocab_version FROM workspaces WHERE id=$1`, f.workspaceID); after <= beforeVersion {
		t.Fatalf("tag_vocab_version did not bump: %d -> %d", beforeVersion, after)
	}

	update, err := api.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TagId:       tagID,
		Name:        "payments",
		Description: "billing v2",
		Color:       "#445566",
	}))
	if err != nil || update.Msg.GetCreated() || update.Msg.GetTag().GetDescription() != "billing v2" {
		t.Fatalf("update: %v %+v", err, update.Msg)
	}

	archived, err := api.ArchiveTag(ctx, connect.NewRequest(&taggingv1.ArchiveTagRequest{
		WorkspaceId: f.workspaceID.String(), TagId: tagID, Archive: true,
	}))
	if err != nil || !archived.Msg.GetTag().GetIsArchived() {
		t.Fatalf("archive: %v %+v", err, archived.Msg)
	}
	tags, _ = api.ListTags(ctx, connect.NewRequest(&taggingv1.ListTagsRequest{WorkspaceId: f.workspaceID.String()}))
	if len(tags.Msg.GetTags()) != 2 {
		t.Fatalf("archived tag leaked into default list: %d", len(tags.Msg.GetTags()))
	}
	tags, _ = api.ListTags(ctx, connect.NewRequest(&taggingv1.ListTagsRequest{
		WorkspaceId: f.workspaceID.String(), IncludeArchived: true,
	}))
	if len(tags.Msg.GetTags()) != 3 {
		t.Fatalf("include_archived list = %d", len(tags.Msg.GetTags()))
	}

	// Cross-workspace request is rejected before touching RLS.
	_, err = api.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId: f.otherWSID.String(), Name: "nope", Color: "#000000",
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace upsert code = %v (%v)", connect.CodeOf(err), err)
	}
	// RLS also denies a directly scoped write into the other workspace.
	otherUser, otherWS := f.userID, f.otherWSID
	err = db.WithScopeTx(ctx, appPool, db.Scope{UserID: &otherUser, WorkspaceID: &otherWS},
		func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO task_tags (workspace_id, name) VALUES ($1, $2)`, f.otherWSID, "denied")
			return err
		})
	if err == nil {
		t.Fatal("expected RLS denial writing to another workspace")
	}
}

func countScalar(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.WithSystemTx(context.Background(), pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("count query: %v", err)
	}
	return n
}
