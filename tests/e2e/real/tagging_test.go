package real_e2e

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	taggingv1 "github.com/devcxl/agent-mesh/gen/proto/tagging/v1"
	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

const (
	taggingFixtureTitle   = "Tagging fixture task: crash on save"
	taggingFixtureTagName = "bug"
)

func testTaggingPolicy(t *testing.T, f *e2eFixture) {
	c := f.clients.tagging
	ctx := context.Background()

	// 1. Upsert, then read back and list the single workspace policy.
	created, err := c.UpsertTaggingPolicy(ctx, connect.NewRequest(&taggingv1.UpsertTaggingPolicyRequest{
		WorkspaceId:        f.boot.WorkspaceID,
		Enabled:            true,
		ClassifyOnCreate:   false,
		ClassifyOnUpdate:   false,
		AutoApply:          false,
		MinConfidence:      "0.600",
		MaxTags:            3,
		ModelId:            f.modelID,
		ClassifierKind:     "llm_structured",
		Strategy:           "json_multi_label",
		CustomInstructions: "Prefer the existing vocabulary.",
		IdempotencyKey:     "real-e2e-policy-create",
	}))
	if err != nil {
		t.Fatalf("UpsertTaggingPolicy: %v", err)
	}
	if !created.Msg.GetCreated() {
		t.Fatal("UpsertTaggingPolicy did not report created=true for a fresh workspace")
	}
	policy := created.Msg.GetPolicy()
	if policy.GetWorkspaceId() != f.boot.WorkspaceID || policy.GetModelId() != f.modelID {
		t.Fatalf("policy workspace/model = %q/%q, want %q/%q",
			policy.GetWorkspaceId(), policy.GetModelId(), f.boot.WorkspaceID, f.modelID)
	}
	if !policy.GetEnabled() || policy.GetClassifierKind() != "llm_structured" || policy.GetStrategy() != "json_multi_label" {
		t.Fatalf("unexpected policy config: %+v", policy)
	}
	if policy.GetVersion() < 1 {
		t.Fatalf("policy version = %d, want >=1", policy.GetVersion())
	}

	got, err := c.GetTaggingPolicy(ctx, connect.NewRequest(&taggingv1.GetTaggingPolicyRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("GetTaggingPolicy: %v", err)
	}
	if got.Msg.GetPolicy().GetId() != policy.GetId() || got.Msg.GetPolicy().GetVersion() != policy.GetVersion() {
		t.Fatalf("GetTaggingPolicy returned %+v, want id=%s version=%d", got.Msg.GetPolicy(), policy.GetId(), policy.GetVersion())
	}
	listed, err := c.ListTaggingPolicies(ctx, connect.NewRequest(&taggingv1.ListTaggingPoliciesRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("ListTaggingPolicies: %v", err)
	}
	if len(listed.Msg.GetPolicies()) != 1 || listed.Msg.GetPolicies()[0].GetId() != policy.GetId() {
		t.Fatalf("ListTaggingPolicies returned %d policies, want the upserted one", len(listed.Msg.GetPolicies()))
	}

	// 2. Seed a small vocabulary through the real API; the classifier may only
	// return tags that exist here.
	bugTag, err := c.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		Name:           taggingFixtureTagName,
		Description:    "Something is broken",
		Color:          "#d73a4a",
		IdempotencyKey: "real-e2e-tag-bug",
	}))
	if err != nil {
		t.Fatalf("UpsertTag(bug): %v", err)
	}
	if !bugTag.Msg.GetCreated() || bugTag.Msg.GetTag().GetName() != taggingFixtureTagName {
		t.Fatalf("UpsertTag(bug) returned created=%v tag=%+v", bugTag.Msg.GetCreated(), bugTag.Msg.GetTag())
	}
	if _, err := c.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		Name:           "feature",
		Description:    "New capability",
		IdempotencyKey: "real-e2e-tag-feature",
	})); err != nil {
		t.Fatalf("UpsertTag(feature): %v", err)
	}
	tags, err := c.ListTags(ctx, connect.NewRequest(&taggingv1.ListTagsRequest{WorkspaceId: f.boot.WorkspaceID}))
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}
	if len(tags.Msg.GetTags()) != 2 {
		t.Fatalf("ListTags returned %d tags, want 2", len(tags.Msg.GetTags()))
	}

	// 3. Create the task through the real TaskBoard RPC, then enqueue a forced
	// run. The identical idempotency key must replay the same run instead of
	// creating a second queue row.
	taskID := f.newTask(t, taggingFixtureTitle, "Saving the editor crashes when the document is empty.")
	first, err := c.ReclassifyTask(ctx, connect.NewRequest(&taggingv1.ReclassifyTaskRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		TaskId:         taskID,
		Force:          true,
		IdempotencyKey: "real-e2e-reclassify-1",
	}))
	if err != nil {
		t.Fatalf("ReclassifyTask: %v", err)
	}
	if !first.Msg.GetQueued() || first.Msg.GetRunId() == "" || first.Msg.GetStatus() != "queued" {
		t.Fatalf("ReclassifyTask returned queued=%v status=%q run=%q, want queued run", first.Msg.GetQueued(), first.Msg.GetStatus(), first.Msg.GetRunId())
	}
	replay, err := c.ReclassifyTask(ctx, connect.NewRequest(&taggingv1.ReclassifyTaskRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		TaskId:         taskID,
		Force:          true,
		IdempotencyKey: "real-e2e-reclassify-1",
	}))
	if err != nil {
		t.Fatalf("ReclassifyTask replay: %v", err)
	}
	if replay.Msg.GetRunId() != first.Msg.GetRunId() {
		t.Fatalf("ReclassifyTask replay run = %s, want %s", replay.Msg.GetRunId(), first.Msg.GetRunId())
	}

	// 4. The Hub's durable worker drains the queue. It polls every 30s, so allow
	// one full tick; no Worker internals are invoked from the test.
	var suggestions []*taggingv1.TagSuggestion
	waitFor(t, 75*time.Second, 500*time.Millisecond, "tag classification suggestion", func() (bool, error) {
		resp, err := c.ListTagSuggestions(ctx, connect.NewRequest(&taggingv1.ListTagSuggestionsRequest{
			WorkspaceId: f.boot.WorkspaceID,
			TaskId:      taskID,
			PageSize:    10,
		}))
		if err != nil {
			return false, err
		}
		suggestions = resp.Msg.GetSuggestions()
		return len(suggestions) > 0, nil
	})
	if got := f.stub.Count(stubKindClassifier); got != 1 {
		t.Fatalf("classifier endpoint saw %d calls, want exactly 1 (idempotent replay must not requeue)", got)
	}
	if err := f.stub.LastError(); err != "" {
		t.Fatalf("model stub rejected the classifier request: %s", err)
	}
	suggestion := suggestions[0]
	if suggestion.GetTaskId() != taskID || suggestion.GetTaskTitle() != taggingFixtureTitle {
		t.Fatalf("suggestion task = %q/%q, want %q/%q", suggestion.GetTaskId(), suggestion.GetTaskTitle(), taskID, taggingFixtureTitle)
	}
	if suggestion.GetTagName() != taggingFixtureTagName || suggestion.GetTagId() != bugTag.Msg.GetTag().GetId() {
		t.Fatalf("suggestion tag = %q/%q, want %q/%q", suggestion.GetTagName(), suggestion.GetTagId(), taggingFixtureTagName, bugTag.Msg.GetTag().GetId())
	}
	if suggestion.GetConfidence() != "0.900" {
		t.Fatalf("suggestion confidence = %q, want 0.900", suggestion.GetConfidence())
	}
	if suggestion.GetClassifierRunId() != first.Msg.GetRunId() {
		t.Fatalf("suggestion run = %q, want %q", suggestion.GetClassifierRunId(), first.Msg.GetRunId())
	}

	// 5. The desktop review action accepts the suggestion through the same API
	// the UI uses, persisting a classifier-sourced link on the task.
	accepted, err := c.AcceptTagSuggestion(ctx, connect.NewRequest(&taggingv1.AcceptTagSuggestionRequest{
		WorkspaceId:     f.boot.WorkspaceID,
		TaskId:          taskID,
		ClassifierRunId: suggestion.GetClassifierRunId(),
		TagId:           suggestion.GetTagId(),
		IdempotencyKey:  "real-e2e-accept-bug",
	}))
	if err != nil {
		t.Fatalf("AcceptTagSuggestion: %v", err)
	}
	link := accepted.Msg.GetLink()
	if link.GetTaskId() != taskID || link.GetTagId() != suggestion.GetTagId() || link.GetTagName() != taggingFixtureTagName {
		t.Fatalf("accepted link = %+v, want task=%s tag=%s", link, taskID, taggingFixtureTagName)
	}
	if link.GetSource() != taskv1.TagSource_TAG_SOURCE_CLASSIFIER {
		t.Fatalf("accepted link source = %s, want CLASSIFIER", link.GetSource())
	}
	if accepted.Msg.GetTagCreated() {
		t.Fatal("AcceptTagSuggestion created a duplicate tag instead of reusing the vocabulary entry")
	}

	// The accepted link disappears from the pending review surface.
	waitFor(t, 10*time.Second, 200*time.Millisecond, "accepted suggestion to leave the pending list", func() (bool, error) {
		resp, err := c.ListTagSuggestions(ctx, connect.NewRequest(&taggingv1.ListTagSuggestionsRequest{
			WorkspaceId: f.boot.WorkspaceID,
			TaskId:      taskID,
			PageSize:    10,
		}))
		if err != nil {
			return false, err
		}
		return len(resp.Msg.GetSuggestions()) == 0, nil
	})

	// The task read surface (same one the desktop board uses) shows the link.
	tasks, err := f.clients.board.ListTasks(ctx, connect.NewRequest(&taskv1.ListTasksRequest{
		WorkspaceId: f.boot.WorkspaceID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	var found *taskv1.Task
	for _, task := range tasks.Msg.GetTasks() {
		if task.GetId() == taskID {
			found = task
			break
		}
	}
	if found == nil {
		t.Fatalf("ListTasks did not return task %s", taskID)
	}
	if len(found.GetTags()) != 1 || found.GetTags()[0].GetTagId() != bugTag.Msg.GetTag().GetId() {
		t.Fatalf("task tags = %+v, want one link to %s", found.GetTags(), taggingFixtureTagName)
	}
}
