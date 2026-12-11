package tagging

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func TestTaggingPolicyCRUDIntegration(t *testing.T) {
	api, sysPool, _, f := newAPITestHarness(t)
	ctx := context.Background()

	get, err := api.GetTaggingPolicy(ctx, connect.NewRequest(&taggingv1.GetTaggingPolicyRequest{
		WorkspaceId: f.workspaceID.String(),
	}))
	if err != nil {
		t.Fatalf("GetTaggingPolicy: %v", err)
	}
	if get.Msg.GetPolicy().GetWorkspaceId() != f.workspaceID.String() {
		t.Fatalf("workspace = %q", get.Msg.GetPolicy().GetWorkspaceId())
	}
	if get.Msg.GetPolicy().GetVersion() != 1 {
		t.Fatalf("initial version = %d", get.Msg.GetPolicy().GetVersion())
	}
	if !get.Msg.GetPolicy().GetClassifyOnCreate() || get.Msg.GetPolicy().GetClassifyOnUpdate() {
		t.Fatalf("unexpected trigger defaults: create=%v update=%v",
			get.Msg.GetPolicy().GetClassifyOnCreate(), get.Msg.GetPolicy().GetClassifyOnUpdate())
	}

	upsert := &taggingv1.UpsertTaggingPolicyRequest{
		WorkspaceId:            f.workspaceID.String(),
		Enabled:                true,
		ClassifyOnCreate:       true,
		ClassifyOnUpdate:       true,
		AutoApply:              false,
		AllowNewTagSuggestions: true,
		MinConfidence:          "0.700",
		MaxTags:                4,
		CustomInstructions:     "Prefer specific infrastructure tags.",
		MetadataJson:           `{"timeout_seconds":6}`,
		IdempotencyKey:         "policy-upsert-1",
		ExpectedVersion:        1,
	}
	first, err := api.UpsertTaggingPolicy(ctx, connect.NewRequest(upsert))
	if err != nil {
		t.Fatalf("UpsertTaggingPolicy: %v", err)
	}
	if first.Msg.GetCreated() || first.Msg.GetPolicy().GetVersion() != 2 {
		t.Fatalf("unexpected upsert response: %+v", first.Msg)
	}
	if got := first.Msg.GetPolicy().GetMinConfidence(); got != "0.700" {
		t.Fatalf("min_confidence = %q", got)
	}
	if got := first.Msg.GetPolicy().GetCustomInstructions(); got != "Prefer specific infrastructure tags." {
		t.Fatalf("custom_instructions = %q", got)
	}
	if !first.Msg.GetPolicy().GetClassifyOnUpdate() {
		t.Fatal("classify_on_update not persisted")
	}
	if n := countScalar(t, sysPool, `SELECT version FROM tag_classification_policies WHERE workspace_id=$1`, f.workspaceID); n != 2 {
		t.Fatalf("stored version = %d", n)
	}

	// Idempotent replay must not bump the version again.
	replay, err := api.UpsertTaggingPolicy(ctx, connect.NewRequest(upsert))
	if err != nil {
		t.Fatalf("policy replay: %v", err)
	}
	if replay.Msg.GetPolicy().GetVersion() != 2 {
		t.Fatalf("replay version = %d", replay.Msg.GetPolicy().GetVersion())
	}

	// Stale expected_version is rejected.
	stale := proto.Clone(upsert).(*taggingv1.UpsertTaggingPolicyRequest)
	stale.IdempotencyKey = "policy-upsert-stale"
	stale.ExpectedVersion = 1
	stale.MaxTags = 3
	if _, err := api.UpsertTaggingPolicy(ctx, connect.NewRequest(stale)); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale upsert error = %v, want Aborted", err)
	}

	list, err := api.ListTaggingPolicies(ctx, connect.NewRequest(&taggingv1.ListTaggingPoliciesRequest{
		WorkspaceId: f.workspaceID.String(),
	}))
	if err != nil {
		t.Fatalf("ListTaggingPolicies: %v", err)
	}
	if len(list.Msg.GetPolicies()) != 1 || list.Msg.GetPolicies()[0].GetVersion() != 2 {
		t.Fatalf("list = %+v", list.Msg.GetPolicies())
	}

	// Other workspaces are invisible through RLS.
	otherAPI, err := NewAPI(APIConfig{
		Pool: api.pool,
		ScopeExtractor: func(context.Context) (db.Scope, bool) {
			user, ws := f.userID, f.otherWSID
			return db.Scope{UserID: &user, WorkspaceID: &ws}, true
		},
	})
	if err != nil {
		t.Fatalf("other NewAPI: %v", err)
	}
	if _, err := otherAPI.GetTaggingPolicy(ctx, connect.NewRequest(&taggingv1.GetTaggingPolicyRequest{
		WorkspaceId: f.otherWSID.String(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing policy error = %v, want NotFound", err)
	}
}

func TestReclassifyTaskIntegration(t *testing.T) {
	api, sysPool, _, f := newAPITestHarness(t)
	ctx := context.Background()

	// Default fixture policy only subscribes to task.created, so a non-forced
	// update-triggered reclassification is not applicable.
	plain, err := api.ReclassifyTask(ctx, connect.NewRequest(&taggingv1.ReclassifyTaskRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      f.taskID.String(),
	}))
	if err != nil {
		t.Fatalf("non-forced reclassify: %v", err)
	}
	if plain.Msg.GetQueued() || plain.Msg.GetStatus() != "not_applicable" {
		t.Fatalf("non-forced response = %+v", plain.Msg)
	}

	forced := &taggingv1.ReclassifyTaskRequest{
		WorkspaceId:    f.workspaceID.String(),
		TaskId:         f.taskID.String(),
		Force:          true,
		IdempotencyKey: "reclassify-1",
	}
	first, err := api.ReclassifyTask(ctx, connect.NewRequest(forced))
	if err != nil {
		t.Fatalf("forced reclassify: %v", err)
	}
	if !first.Msg.GetQueued() || first.Msg.GetStatus() != "queued" || first.Msg.GetRunId() == "" {
		t.Fatalf("forced response = %+v", first.Msg)
	}
	runID, err := uuid.Parse(first.Msg.GetRunId())
	if err != nil {
		t.Fatalf("run id: %v", err)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM tag_classification_runs WHERE task_id=$1 AND input_hash_version=1`, f.taskID); n != 2 {
		// Fixture seeds one legacy succeeded run with a random hash; the
		// forced enqueue adds exactly one immutable v1 run.
		t.Fatalf("v1 runs = %d, want 2", n)
	}

	// Replay returns the same run without a second row.
	replay, err := api.ReclassifyTask(ctx, connect.NewRequest(forced))
	if err != nil {
		t.Fatalf("replay reclassify: %v", err)
	}
	if replay.Msg.GetRunId() != first.Msg.GetRunId() {
		t.Fatalf("replay run = %s, want %s", replay.Msg.GetRunId(), first.Msg.GetRunId())
	}

	// Forcing a terminal run requeues the same immutable row in place.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tag_classification_runs
			SET status='succeeded', finished_at=now(), attempt_count=2
			WHERE id=$1`, runID)
		return err
	}); err != nil {
		t.Fatalf("mark terminal: %v", err)
	}
	forced.IdempotencyKey = "reclassify-2"
	requeued, err := api.ReclassifyTask(ctx, connect.NewRequest(forced))
	if err != nil {
		t.Fatalf("requeue terminal: %v", err)
	}
	if !requeued.Msg.GetQueued() || requeued.Msg.GetStatus() != "queued" {
		t.Fatalf("requeue response = %+v", requeued.Msg)
	}
	if n := countScalar(t, sysPool, `SELECT count(*) FROM tag_classification_runs WHERE task_id=$1 AND input_hash_version=1`, f.taskID); n != 2 {
		t.Fatalf("requeue created a duplicate run: %d", n)
	}
	if n := countScalar(t, sysPool, `SELECT attempt_count FROM tag_classification_runs WHERE id=$1`, runID); n != 0 {
		t.Fatalf("attempt_count = %d, want 0", n)
	}

	// Tasks from another workspace are not reclassifiable through this scope.
	if _, err := api.ReclassifyTask(ctx, connect.NewRequest(&taggingv1.ReclassifyTaskRequest{
		WorkspaceId: f.workspaceID.String(),
		TaskId:      uuid.NewString(),
		Force:       true,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown task error = %v, want NotFound", err)
	}
}

func TestUpsertTagRejectsIndirectCycleIntegration(t *testing.T) {
	api, _, _, f := newAPITestHarness(t)
	ctx := context.Background()

	// Create a third tag under backend: backend -> infra.
	created, err := api.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId: f.workspaceID.String(),
		Name:        "infra",
		Color:       "#123456",
		ParentTagId: f.tagBackend.String(),
	}))
	if err != nil {
		t.Fatalf("create infra: %v", err)
	}
	infraID := created.Msg.GetTag().GetId()

	// Closing the loop backend -> infra -> backend must fail. Setting
	// backend.parent = infra is invalid because backend is already in infra's
	// ancestry.
	_, err = api.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId: f.workspaceID.String(),
		TagId:       f.tagBackend.String(),
		Name:        "backend",
		Color:       "#123456",
		ParentTagId: infraID,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !errors.Is(err, ErrTagCycle) {
		t.Fatalf("cycle error = %v, want InvalidArgument/ErrTagCycle", err)
	}
}
