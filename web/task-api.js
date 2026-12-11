// RPC paths and pure helpers for the editable board. Keeping the Connect paths
// together makes it obvious which Hub services the light client writes to; the
// helpers below are DOM-free so they can be reasoned about on their own.

import { rpc } from "./api.js";

export const BOARD_PATHS = {
  getBoard: "/task.v1.TaskBoardService/GetBoard",
  listTasks: "/task.v1.TaskBoardService/ListTasks",
  createTask: "/task.v1.TaskBoardService/CreateTask",
  updateTask: "/task.v1.TaskBoardService/UpdateTask",
  moveTask: "/task.v1.TaskBoardService/MoveTask",
  archiveTask: "/task.v1.TaskBoardService/ArchiveTask",
  startTaskSession: "/task.v1.TaskBoardService/StartTaskSession",
  listTaskEvents: "/task.v1.TaskBoardService/ListTaskEvents",
};

export const TAG_PATHS = {
  listTags: "/tagging.v1.TaggingService/ListTags",
  upsertTag: "/tagging.v1.TaggingService/UpsertTag",
  archiveTag: "/tagging.v1.TaggingService/ArchiveTag",
  listSuggestions: "/tagging.v1.TaggingService/ListTagSuggestions",
  acceptSuggestion: "/tagging.v1.TaggingService/AcceptTagSuggestion",
  dismissSuggestion: "/tagging.v1.TaggingService/DismissTagSuggestion",
  addTaskTag: "/tagging.v1.TaggingService/AddTaskTag",
  removeTaskTag: "/tagging.v1.TaggingService/RemoveTaskTag",
};

export const GRAPH_PATHS = {
  getGraph: "/task.v1.TaskGraphService/GetTaskGraph",
  addDependencies: "/task.v1.TaskGraphService/AddTaskDependencies",
  removeDependency: "/task.v1.TaskGraphService/RemoveTaskDependency",
};

// fetchAllTasks pages through ListTasks. includeArchived is true for the board
// so the Archived filter and the inspector's Restore action can operate on the
// same in-memory task list without a second round trip.
export async function fetchAllTasks(workspaceId, options = {}) {
  const all = [];
  let pageToken = "";
  for (let page = 0; page < 20; page += 1) {
    const body = {
      workspaceId,
      pageSize: 200,
      includeArchived: options.includeArchived === true,
    };
    if (pageToken) body.pageToken = pageToken;
    const response = await rpc(BOARD_PATHS.listTasks, body, { workspaceId });
    const tasks = Array.isArray(response.tasks) ? response.tasks : [];
    all.push(...tasks);
    pageToken = response.nextPageToken || "";
    if (!pageToken) break;
  }
  return all;
}

export function isArchivedTask(task) {
  return Boolean(task && (task.archivedAt || task.archived_at));
}

export function taskPosition(task) {
  const value = Number.parseFloat(task?.position ?? "0");
  return Number.isFinite(value) ? value : 0;
}

export function comparePosition(a, b) {
  return taskPosition(a) - taskPosition(b);
}

// NUMERIC(20,10) means ten decimal places; formatPosition keeps the string
// stable so the Hub never has to round a JavaScript float on its behalf.
function formatPosition(value) {
  if (!Number.isFinite(value)) return "1.0000000000";
  return value.toFixed(10);
}

// positionAtIndex returns a decimal string that sorts between the task before
// and after `index` in an already-sorted neighbor list. The Hub only needs a
// NUMERIC(20,10), so a midpoint keeps future insertions cheap.
export function positionAtIndex(sortedNeighbors, index) {
  const clamped = Math.max(0, Math.min(index, sortedNeighbors.length));
  const previous = clamped > 0 ? taskPosition(sortedNeighbors[clamped - 1]) : null;
  const next = clamped < sortedNeighbors.length ? taskPosition(sortedNeighbors[clamped]) : null;

  if (previous === null && next === null) return formatPosition(1);
  if (previous === null) return formatPosition(next - 1);
  if (next === null) return formatPosition(previous + 1);
  if (next > previous) return formatPosition(previous + (next - previous) / 2);

  // Degenerate server data (equal positions): fall back to whole-unit spacing.
  return formatPosition(previous + 1);
}

// isWipLimitError recognizes the Hub's failed_precondition WIP rejection so the
// board can ask for wip_override_confirmed before retrying.
export function isWipLimitError(err) {
  if (!err) return false;
  const message = String(err.message || "").toLowerCase();
  return err.code === "failed_precondition" && message.includes("wip limit");
}

// priorityNumber maps the catalog/select value onto the proto enum number used
// by JSON transports that prefer integers. Named values are easier to read in
// requests, so callers send the enum name.
export function priorityName(value) {
  const raw = String(value || "").trim().toUpperCase();
  if (!raw || raw === "UNSPECIFIED") return "";
  return raw.startsWith("TASK_PRIORITY_") ? raw : `TASK_PRIORITY_${raw}`;
}

// toTimestamp converts a datetime-local input into an RFC 3339 string accepted
// by protojson's google.protobuf.Timestamp.
export function toTimestamp(value) {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return date.toISOString();
}

// toDateTimeLocal renders an RFC 3339 timestamp for an <input type="datetime-local">.
export function toDateTimeLocal(value) {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (part) => String(part).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(
    date.getHours(),
  )}:${pad(date.getMinutes())}`;
}
