// Mutation orchestration for the editable board.
//
// Every write goes straight to the real Hub. Each action applies an optimistic
// local change first (so drag/edit/tag feel immediate), then reconciles with the
// authoritative task row and rolls back to the snapshot on failure. The view's
// render() is the only place that touches the DOM.

import { newIdempotencyKey, rpc } from "./api.js";
import {
  BOARD_PATHS,
  GRAPH_PATHS,
  TAG_PATHS,
  fetchAllTasks,
  isArchivedTask,
  priorityName,
  taskPosition,
  toTimestamp,
} from "./task-api.js";

function workspaceBody(view, extra = {}) {
  return { workspaceId: view.workspaceId, ...extra };
}

function findTask(view, taskId) {
  return view.tasks.find((item) => item.id === taskId) || null;
}

function columnIdOf(task) {
  return task.columnId || task.column_id || "";
}

function replaceTask(view, next) {
  if (!next || !next.id) return;
  const index = view.tasks.findIndex((item) => item.id === next.id);
  if (index >= 0) view.tasks[index] = next;
  else view.tasks.push(next);
}

function snapshotTask(task) {
  return { ...task };
}

function restoreTask(view, snapshot) {
  const index = view.tasks.findIndex((item) => item.id === snapshot.id);
  if (index >= 0) view.tasks[index] = snapshot;
}

function renderInspector(view) {
  if (view.selectedTaskId) view.renderTaskDetail();
}

// reloadTasks refetches the authoritative list (including archived rows) and
// keeps the current selection so the drawer does not flicker closed.
export async function reloadTasks(view) {
  const tasks = await fetchAllTasks(view.workspaceId, { includeArchived: true });
  view.tasks = tasks;
  view.render();
  renderInspector(view);
  return tasks;
}

export async function loadTagVocabulary(view) {
  const response = await rpc(
    TAG_PATHS.listTags,
    workspaceBody(view, { includeArchived: true }),
    { workspaceId: view.workspaceId },
  );
  view.tags = Array.isArray(response.tags) ? response.tags : [];
  // Drop filters that point at a tag that just disappeared or was archived so
  // the board does not silently hide every card.
  if (view.filters?.tagIds) {
    const active = new Set(view.tags.filter((tag) => !tag.isArchived).map((tag) => tag.id));
    for (const id of [...view.filters.tagIds]) {
      if (!active.has(id)) view.filters.tagIds.delete(id);
    }
  }
  view.render();
  return view.tags;
}

export async function createTask(view, input) {
  const body = workspaceBody(view, {
    columnId: input.columnId,
    title: input.title,
    description: input.description || "",
    idempotencyKey: newIdempotencyKey(),
  });
  if (input.priority) body.priority = priorityName(input.priority);
  if (Array.isArray(input.tagIds) && input.tagIds.length > 0) body.tagIds = input.tagIds;
  const response = await rpc(BOARD_PATHS.createTask, body, { workspaceId: view.workspaceId });
  const task = response.task;
  if (task) {
    replaceTask(view, task);
    view.render();
    view.selectTask(task.id, { reveal: true });
  }
  return task;
}

export async function updateTask(view, taskId, patch) {
  const task = findTask(view, taskId);
  if (!task) throw new Error("task not found");
  const body = workspaceBody(view, {
    taskId,
    idempotencyKey: newIdempotencyKey(),
  });
  const optimistic = snapshotTask(task);
  let changed = false;

  if (patch.title !== undefined && patch.title !== (task.title || "")) {
    body.title = patch.title;
    task.title = patch.title;
    changed = true;
  }
  if (patch.description !== undefined && patch.description !== (task.description || "")) {
    body.description = patch.description;
    task.description = patch.description;
    changed = true;
  }
  if (patch.priority !== undefined) {
    const normalized = priorityName(patch.priority);
    if (normalized !== (task.priority || "")) {
      body.priority = normalized;
      task.priority = normalized;
      changed = true;
    }
  }
  if (patch.dueAt !== undefined) {
    const next = toTimestamp(patch.dueAt);
    if (next) {
      body.dueAt = next;
      task.dueAt = next;
      changed = true;
    } else if (String(patch.dueAt || "").trim() === "" && (task.dueAt || task.due_at)) {
      body.clearDueAt = true;
      task.dueAt = null;
      delete task.due_at;
      changed = true;
    }
  }
  if (patch.reviewNote !== undefined && patch.reviewNote !== (task.reviewNote || task.review_note || "")) {
    body.reviewNote = patch.reviewNote;
    task.reviewNote = patch.reviewNote;
    changed = true;
  }

  if (!changed) return task;
  view.render();
  renderInspector(view);
  try {
    const response = await rpc(BOARD_PATHS.updateTask, body, { workspaceId: view.workspaceId });
    if (response.task) replaceTask(view, response.task);
    view.render();
    renderInspector(view);
    return response.task || task;
  } catch (err) {
    restoreTask(view, optimistic);
    view.render();
    renderInspector(view);
    throw err;
  }
}

export async function setArchived(view, taskId, unarchive) {
  const task = findTask(view, taskId);
  if (!task) throw new Error("task not found");
  const optimistic = snapshotTask(task);
  if (unarchive) delete task.archivedAt;
  else task.archivedAt = new Date().toISOString();
  view.render();
  renderInspector(view);
  try {
    const response = await rpc(
      BOARD_PATHS.archiveTask,
      workspaceBody(view, {
        taskId,
        unarchive: Boolean(unarchive),
        idempotencyKey: newIdempotencyKey(),
      }),
      { workspaceId: view.workspaceId },
    );
    if (response.task) replaceTask(view, response.task);
    view.render();
    renderInspector(view);
    return response.task || task;
  } catch (err) {
    restoreTask(view, optimistic);
    view.render();
    renderInspector(view);
    throw err;
  }
}

// moveTaskTo places a task at `index` among the target column's other tasks.
// It returns the MoveTask response so the caller can react to auto-start.
export async function moveTaskTo(view, taskId, targetColumnId, index, options = {}) {
  const task = findTask(view, taskId);
  if (!task) throw new Error("task not found");
  const neighbors = view.tasks
    .filter((item) => item.id !== taskId && columnIdOf(item) === targetColumnId && !isArchivedTask(item))
    .sort((a, b) => taskPosition(a) - taskPosition(b));
  const sameColumn = columnIdOf(task) === targetColumnId;
  const currentIndex = neighbors.findIndex((item) => taskPosition(item) > taskPosition(task));
  const effectiveCurrent = currentIndex === -1 ? neighbors.length : currentIndex;
  if (sameColumn && effectiveCurrent === Math.max(0, Math.min(index, neighbors.length))) {
    return null;
  }

  const optimistic = snapshotTask(task);
  const position = view.positionFor(targetColumnId, index, taskId);
  task.columnId = targetColumnId;
  task.position = position;
  view.render();
  renderInspector(view);

  try {
    const response = await rpc(
      BOARD_PATHS.moveTask,
      workspaceBody(view, {
        taskId,
        targetColumnId,
        position,
        wipOverrideConfirmed: Boolean(options.wipOverrideConfirmed),
        idempotencyKey: newIdempotencyKey(),
      }),
      { workspaceId: view.workspaceId },
    );
    if (response.task) replaceTask(view, response.task);
    if (response.rebalanced) {
      await reloadTasks(view);
    } else {
      view.render();
      renderInspector(view);
    }
    return response;
  } catch (err) {
    restoreTask(view, optimistic);
    view.render();
    renderInspector(view);
    throw err;
  }
}

export async function loadGraph(view, taskId) {
  const state = view.inspectorState;
  state.graphLoading = true;
  state.graphError = null;
  renderInspector(view);
  try {
    const response = await rpc(
      GRAPH_PATHS.getGraph,
      workspaceBody(view, { taskId }),
      { workspaceId: view.workspaceId },
    );
    if (view.selectedTaskId !== taskId) return;
    state.graph = response.graph || null;
  } catch (err) {
    if (view.selectedTaskId !== taskId) return;
    state.graphError = err;
    state.graph = null;
  } finally {
    if (view.selectedTaskId === taskId) {
      state.graphLoading = false;
      renderInspector(view);
    }
  }
}

export async function addDependencies(view, taskId, dependsOnTaskIds) {
  const response = await rpc(
    GRAPH_PATHS.addDependencies,
    workspaceBody(view, {
      taskId,
      dependsOnTaskIds,
      idempotencyKey: newIdempotencyKey(),
    }),
    { workspaceId: view.workspaceId },
  );
  view.inspectorState.graph = response.graph || view.inspectorState.graph;
  renderInspector(view);
  return response;
}

export async function removeDependency(view, taskId, dependsOnTaskId) {
  const response = await rpc(
    GRAPH_PATHS.removeDependency,
    workspaceBody(view, {
      taskId,
      dependsOnTaskId,
      idempotencyKey: newIdempotencyKey(),
    }),
    { workspaceId: view.workspaceId },
  );
  view.inspectorState.graph = response.graph || view.inspectorState.graph;
  renderInspector(view);
  return response;
}

export async function loadSuggestions(view, taskId) {
  const state = view.inspectorState;
  state.suggestionsLoading = true;
  state.suggestionsError = null;
  renderInspector(view);
  try {
    const response = await rpc(
      TAG_PATHS.listSuggestions,
      workspaceBody(view, { taskId, pageSize: 50 }),
      { workspaceId: view.workspaceId },
    );
    if (view.selectedTaskId !== taskId) return;
    state.suggestions = Array.isArray(response.suggestions) ? response.suggestions : [];
  } catch (err) {
    if (view.selectedTaskId !== taskId) return;
    state.suggestionsError = err;
    state.suggestions = [];
  } finally {
    if (view.selectedTaskId === taskId) {
      state.suggestionsLoading = false;
      renderInspector(view);
    }
  }
}

export async function acceptSuggestion(view, suggestion) {
  await rpc(
    TAG_PATHS.acceptSuggestion,
    workspaceBody(view, {
      taskId: suggestion.taskId || view.selectedTaskId,
      classifierRunId: suggestion.classifierRunId || "",
      tagId: suggestion.tagId || "",
      proposedName: suggestion.proposedName || "",
      idempotencyKey: newIdempotencyKey(),
    }),
    { workspaceId: view.workspaceId },
  );
  await Promise.all([
    reloadTasks(view),
    loadSuggestions(view, view.selectedTaskId),
    loadTagVocabulary(view),
  ]);
}

export async function dismissSuggestion(view, suggestion) {
  await rpc(
    TAG_PATHS.dismissSuggestion,
    workspaceBody(view, {
      taskId: suggestion.taskId || view.selectedTaskId,
      tagId: suggestion.tagId || "",
      proposedName: suggestion.proposedName || "",
      classifierRunId: suggestion.classifierRunId || "",
      idempotencyKey: newIdempotencyKey(),
    }),
    { workspaceId: view.workspaceId },
  );
  await loadSuggestions(view, view.selectedTaskId);
}

export async function addTaskTag(view, taskId, tagId) {
  const response = await rpc(
    TAG_PATHS.addTaskTag,
    workspaceBody(view, { taskId, tagId, idempotencyKey: newIdempotencyKey() }),
    { workspaceId: view.workspaceId },
  );
  const task = findTask(view, taskId);
  if (task && response.link) {
    const tags = Array.isArray(task.tags) ? task.tags : [];
    if (!tags.some((link) => (link.tagId || link.tag_id) === tagId)) tags.push(response.link);
    task.tags = tags;
  }
  view.render();
  renderInspector(view);
  return response;
}

export async function removeTaskTag(view, taskId, tagId) {
  await rpc(
    TAG_PATHS.removeTaskTag,
    workspaceBody(view, { taskId, tagId, idempotencyKey: newIdempotencyKey() }),
    { workspaceId: view.workspaceId },
  );
  const task = findTask(view, taskId);
  if (task && Array.isArray(task.tags)) {
    task.tags = task.tags.filter((link) => (link.tagId || link.tag_id) !== tagId);
  }
  view.render();
  renderInspector(view);
}

export async function upsertTag(view, input) {
  const body = workspaceBody(view, {
    tagId: input.tagId || "",
    name: input.name,
    description: input.description || "",
    color: input.color || "",
    parentTagId: input.parentTagId || "",
    idempotencyKey: newIdempotencyKey(),
  });
  const response = await rpc(TAG_PATHS.upsertTag, body, { workspaceId: view.workspaceId });
  await loadTagVocabulary(view);
  return response;
}

export async function setTagArchived(view, tagId, archive) {
  const response = await rpc(
    TAG_PATHS.archiveTag,
    workspaceBody(view, { tagId, archive: Boolean(archive), idempotencyKey: newIdempotencyKey() }),
    { workspaceId: view.workspaceId },
  );
  await loadTagVocabulary(view);
  return response;
}

export async function startTaskSession(view, task, options = {}) {
  const body = workspaceBody(view, {
    taskId: task.id,
    maxBudgetUsd: options.maxBudgetUsd || "5.000000",
    idempotencyKey: newIdempotencyKey(),
  });
  const worktreeId = task.worktreeId || task.worktree_id;
  if (worktreeId) body.worktreeId = worktreeId;
  if (options.dependencyOverride) {
    body.dependencyOverrideConfirmed = true;
    body.dependencyOverrideToken = options.dependencyOverrideToken || "";
    if (options.dependencyOverrideNote) body.dependencyOverrideNote = options.dependencyOverrideNote;
  }
  const response = await rpc(BOARD_PATHS.startTaskSession, body, {
    workspaceId: view.workspaceId,
  });
  if (response.task) replaceTask(view, response.task);
  // Keep the card badge honest without waiting for the next board refresh: a
  // queued response (fresh or reused) marks the task, an active start clears it.
  const queuedSessionId = response.queued
    ? response.queuedSessionId || response.queued_session_id || response.sessionId || ""
    : "";
  view.setTaskQueued?.(task.id, queuedSessionId);
  view.render();
  renderInspector(view);
  return response;
}

