package real_e2e

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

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

// testManualTaskTags exercises the first-class manual tag RPCs (AddTaskTag /
// RemoveTaskTag) against the real Hub over the public listener: link, read back
// through the task surface, audit, remove, and reject cross-tenant identifiers.
func testManualTaskTags(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	public := newClients(f.publicURL, f.ownerCfg.AccessToken, f.boot.WorkspaceID)
	workspaceID := f.boot.WorkspaceID

	taskID := f.newTask(t, "Manual tag fixture task", "manual tagging over the public listener")

	tagResp, err := public.tagging.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId:    workspaceID,
		Name:           "manual-ui",
		Description:    "Applied by a user from Web/Desktop",
		IdempotencyKey: "real-e2e-manual-tag-create",
	}))
	if err != nil {
		t.Fatalf("UpsertTag(manual-ui): %v", err)
	}
	tagID := tagResp.Msg.GetTag().GetId()
	if tagID == "" {
		t.Fatal("UpsertTag(manual-ui) returned an empty id")
	}

	// 1. Manual add through the public plane reports the resulting user link.
	add, err := public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          tagID,
		IdempotencyKey: "real-e2e-manual-add",
	}))
	if err != nil {
		t.Fatalf("AddTaskTag over public plane: %v", err)
	}
	link := add.Msg.GetLink()
	if !add.Msg.GetCreated() || link.GetTaskId() != taskID || link.GetTagId() != tagID {
		t.Fatalf("AddTaskTag response = %+v", add.Msg)
	}
	if link.GetSource() != taskv1.TagSource_TAG_SOURCE_USER || link.GetTagName() != "manual-ui" {
		t.Fatalf("manual link = %+v, want source=user name=manual-ui", link)
	}
	replay, err := public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId:    workspaceID,
		TaskId:         taskID,
		TagId:          tagID,
		IdempotencyKey: "real-e2e-manual-add",
	}))
	if err != nil {
		t.Fatalf("AddTaskTag replay: %v", err)
	}
	if !replay.Msg.GetCreated() || replay.Msg.GetLink().GetTagId() != tagID {
		t.Fatalf("replayed AddTaskTag = %+v", replay.Msg)
	}

	// 2. GetBoard still exposes the vocabulary tag; ListTasks (the board task
	// read surface) exposes the user-sourced link.
	board, err := public.board.GetBoard(ctx, connect.NewRequest(&taskv1.GetBoardRequest{WorkspaceId: workspaceID}))
	if err != nil {
		t.Fatalf("GetBoard over public plane: %v", err)
	}
	var vocabularyHasTag bool
	for _, tag := range board.Msg.GetTags() {
		if tag.GetId() == tagID {
			vocabularyHasTag = true
		}
	}
	if !vocabularyHasTag {
		t.Fatalf("GetBoard vocabulary does not contain manual tag %s", tagID)
	}

	assertTaskTag := func(want bool) {
		t.Helper()
		tasks, err := public.board.ListTasks(ctx, connect.NewRequest(&taskv1.ListTasksRequest{
			WorkspaceId: workspaceID,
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
		var matched *taskv1.TaskTagLink
		for _, tag := range found.GetTags() {
			if tag.GetTagId() == tagID {
				matched = tag
			}
		}
		if want {
			if matched == nil || matched.GetSource() != taskv1.TagSource_TAG_SOURCE_USER {
				t.Fatalf("task tags = %+v, want one user link to manual-ui", found.GetTags())
			}
		} else if matched != nil {
			t.Fatalf("removed manual tag still present: %+v", found.GetTags())
		}
	}
	assertTaskTag(true)

	// The tag filter on ListTasks joins the same link.
	filtered, err := public.board.ListTasks(ctx, connect.NewRequest(&taskv1.ListTasksRequest{
		WorkspaceId: workspaceID,
		TagIds:      []string{tagID},
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTasks(tag filter): %v", err)
	}
	var filteredHit bool
	for _, task := range filtered.Msg.GetTasks() {
		if task.GetId() == taskID {
			filteredHit = true
		}
	}
	if !filteredHit {
		t.Fatalf("ListTasks(tag_ids=%s) did not return task %s", tagID, taskID)
	}

	// 3. The add is audited as a tag_added task event with the user actor.
	events, err := public.board.ListTaskEvents(ctx, connect.NewRequest(&taskv1.ListTaskEventsRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTaskEvents: %v", err)
	}
	var added, removed int
	for _, ev := range events.Msg.GetEvents() {
		switch ev.GetEventType() {
		case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED:
			added++
			if ev.GetActorType() != taskv1.ActorType_ACTOR_TYPE_USER {
				t.Fatalf("tag_added actor = %s, want USER", ev.GetActorType())
			}
		case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED:
			removed++
		}
	}
	if added != 1 || removed != 0 {
		t.Fatalf("events before removal: added=%d removed=%d", added, removed)
	}

	// 4. Manual removal through the public plane makes the tag disappear and is
	// audited; a second removal is an idempotent no-op.
	remove, err := public.tagging.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       tagID,
	}))
	if err != nil {
		t.Fatalf("RemoveTaskTag over public plane: %v", err)
	}
	if !remove.Msg.GetRemoved() || remove.Msg.GetTaskId() != taskID || remove.Msg.GetTagId() != tagID {
		t.Fatalf("RemoveTaskTag response = %+v", remove.Msg)
	}
	assertTaskTag(false)
	filtered, err = public.board.ListTasks(ctx, connect.NewRequest(&taskv1.ListTasksRequest{
		WorkspaceId: workspaceID,
		TagIds:      []string{tagID},
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTasks(tag filter) after removal: %v", err)
	}
	for _, task := range filtered.Msg.GetTasks() {
		if task.GetId() == taskID {
			t.Fatalf("tag-filtered ListTasks still returns task %s after removal", taskID)
		}
	}
	events, err = public.board.ListTaskEvents(ctx, connect.NewRequest(&taskv1.ListTaskEventsRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListTaskEvents after removal: %v", err)
	}
	removed = 0
	for _, ev := range events.Msg.GetEvents() {
		if ev.GetEventType() == taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED {
			removed++
		}
	}
	if removed != 1 {
		t.Fatalf("tag_removed events = %d, want 1", removed)
	}
	absent, err := public.tagging.RemoveTaskTag(ctx, connect.NewRequest(&taggingv1.RemoveTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       tagID,
	}))
	if err != nil {
		t.Fatalf("RemoveTaskTag absent: %v", err)
	}
	if absent.Msg.GetRemoved() {
		t.Fatalf("absent RemoveTaskTag reported removed=true: %+v", absent.Msg)
	}

	// 5. Archived tags are rejected with FailedPrecondition.
	archived, err := public.tagging.UpsertTag(ctx, connect.NewRequest(&taggingv1.UpsertTagRequest{
		WorkspaceId:    workspaceID,
		Name:           "manual-archived",
		IdempotencyKey: "real-e2e-manual-archived-create",
	}))
	if err != nil {
		t.Fatalf("UpsertTag(manual-archived): %v", err)
	}
	if _, err := public.tagging.ArchiveTag(ctx, connect.NewRequest(&taggingv1.ArchiveTagRequest{
		WorkspaceId: workspaceID,
		TagId:       archived.Msg.GetTag().GetId(),
		Archive:     true,
	})); err != nil {
		t.Fatalf("ArchiveTag(manual-archived): %v", err)
	}
	_, err = public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       archived.Msg.GetTag().GetId(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("archived AddTaskTag code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// 6. A tag or task owned by another workspace is rejected as NotFound, and a
	// body workspace outside the authenticated scope is PermissionDenied.
	foreignWS, foreignTaskID, foreignTagID := seedForeignWorkspaceTagTask(t, f)
	_, err = public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      taskID,
		TagId:       foreignTagID,
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign tag AddTaskTag code = %v, want NotFound", connect.CodeOf(err))
	}
	_, err = public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: workspaceID,
		TaskId:      foreignTaskID,
		TagId:       tagID,
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("foreign task AddTaskTag code = %v, want NotFound", connect.CodeOf(err))
	}
	_, err = public.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: foreignWS,
		TaskId:      foreignTaskID,
		TagId:       foreignTagID,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("header/body workspace mismatch code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	// Without the X-Workspace-Id header the body workspace is used for auth, so
	// a workspace the owner is not a member of is PermissionDenied.
	bodyOnly := newClients(f.publicURL, f.ownerCfg.AccessToken, "")
	_, err = bodyOnly.tagging.AddTaskTag(ctx, connect.NewRequest(&taggingv1.AddTaskTagRequest{
		WorkspaceId: foreignWS,
		TaskId:      foreignTaskID,
		TagId:       foreignTagID,
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("non-member AddTaskTag code = %v, want PermissionDenied", connect.CodeOf(err))
	}
}

// seedForeignWorkspaceTagTask creates a workspace the owner is not a member of,
// with its own board/task/tag, to prove tenant isolation over the public plane.
func seedForeignWorkspaceTagTask(t *testing.T, f *e2eFixture) (workspaceID, taskID, tagID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	wsUUID, boardUUID, columnUUID, taskUUID, tagUUID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
		VALUES ($1, $2, $3, 'team')`,
		wsUUID, "real-e2e-foreign-tags-"+wsUUID.String()[:8], f.boot.UserID,
	); err != nil {
		t.Fatalf("seed foreign tagging workspace: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO task_boards (id, workspace_id, name) VALUES ($1, $2, 'foreign-board')`,
		boardUUID, wsUUID,
	); err != nil {
		t.Fatalf("seed foreign tagging board: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
		VALUES ($1, $2, $3, 'Ready', 'ready', 1000, true)`,
		columnUUID, boardUUID, wsUUID,
	); err != nil {
		t.Fatalf("seed foreign tagging column: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO tasks (id, board_id, workspace_id, column_id, title, priority, position)
		VALUES ($1, $2, $3, $4, 'foreign task', 'P2', 1000)`,
		taskUUID, boardUUID, wsUUID, columnUUID,
	); err != nil {
		t.Fatalf("seed foreign tagging task: %v", err)
	}
	if _, err := f.h.adminPool.Exec(ctx, `
		INSERT INTO task_tags (id, workspace_id, name, description)
		VALUES ($1, $2, 'foreign-tag', 'other tenant')`,
		tagUUID, wsUUID,
	); err != nil {
		t.Fatalf("seed foreign tagging tag: %v", err)
	}
	return wsUUID.String(), taskUUID.String(), tagUUID.String()
}
