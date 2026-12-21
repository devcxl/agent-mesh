// Editable Kanban board and task inspector, rendered in the flight-console
// shell. Reads come from GetBoard/ListTasks; every create, edit, move, archive,
// tag, dependency, and run action writes through the real Hub RPCs. The SSE
// stream keeps the board fresh without polling.

import { listAgents, listDevices } from "./admin-api.js";
import { listModels } from "./admin-catalog-api.js";
import { describeError, getAccessToken, rpc } from "./api.js";
import { BoardDragController } from "./board-drag.js";
import { renderBoardMeta, renderColumns, renderTagFilters, visibleTasks } from "./board-render.js";
import { clear, el } from "./dom.js";
import { t } from "./i18n/index.js";
import { normalizeSessionStatus } from "./session-format.js";
import { fetchQueuedSessions } from "./sessions.js";
import { BoardStream } from "./sse.js";
import { loadGraph, loadSuggestions, moveTaskTo } from "./task-actions.js";
import {
  BOARD_PATHS,
  comparePosition,
  fetchAllTasks,
  isArchivedTask,
  isWipLimitError,
  positionAtIndex,
} from "./task-api.js";
import { TaskDialogs } from "./task-dialogs.js";
import { renderTaskInspector } from "./task-inspector.js";
import { TagManager } from "./tag-manager.js";

const GET_BOARD_PATH = BOARD_PATHS.getBoard;
const LIST_EVENTS_PATH = BOARD_PATHS.listTaskEvents;

export class BoardView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onOpenSession = options.onOpenSession || (() => {});
    this.onOpenSessions = options.onOpenSessions || (() => {});
    this.onNavigateAdmin = options.onNavigateAdmin || (() => {});
    this.onUnauthorized = options.onUnauthorized || (async () => false);
    this.onCount = options.onCount || (() => {});
    this.refs = {
      meta: document.getElementById("board-meta"),
      columns: document.getElementById("board-columns"),
      onboarding: document.getElementById("board-onboarding"),
      inspector: document.getElementById("task-detail"),
      tagFilters: document.getElementById("board-tag-filters"),
      newTask: document.getElementById("board-new-task"),
      tagManager: document.getElementById("board-tag-manager"),
      archivedToggle: document.getElementById("board-archived-filter"),
      allFilter: document.querySelector('[data-board-filter="all"]'),
    };
    this.workspaceId = "";
    this.board = null;
    this.columns = [];
    this.tasks = [];
    this.tags = [];
    // task_id -> queued session id. Populated from ListSessions on load so the
    // board can badge queued work without one request per card.
    this.queuedByTask = new Map();
    this.selectedTaskId = "";
    this.events = [];
    this.eventsLoading = false;
    this.eventsError = null;
    this.filters = { archived: false, tagIds: new Set() };
    this.inspectorState = emptyInspectorState();
    this.readiness = null;
    this.loadSeq = 0;
    this.stream = null;
    this.streamWorkspace = "";
    this.streamErrorNotified = false;
    this.refreshTimer = null;
    this.keyboardFocusTaskId = "";
    this.focusRestoreTimer = null;

    this.dialogs = new TaskDialogs({ view: this, showToast: this.showToast });
    this.tagManagerView = new TagManager({ view: this, showToast: this.showToast });
    this.drag = new BoardDragController({
      root: this.refs.columns,
      onMove: (taskId, columnId, index) => this.moveTask(taskId, columnId, index),
    });
    this.wireToolbar();
  }

  wireToolbar() {
    this.refs.newTask?.addEventListener("click", () => this.openCreateTask());
    this.refs.tagManager?.addEventListener("click", () => this.openTagManager());
    this.refs.archivedToggle?.addEventListener("click", () => this.toggleArchived());
    this.refs.allFilter?.addEventListener("click", () => this.clearFilters());
  }

  reset() {
    this.stopStream();
    this.drag.stop();
    this.dialogs.closeAll();
    this.tagManagerView.close();
    this.workspaceId = "";
    this.board = null;
    this.columns = [];
    this.tasks = [];
    this.tags = [];
    this.queuedByTask = new Map();
    this.selectedTaskId = "";
    this.events = [];
    this.filters = { archived: false, tagIds: new Set() };
    this.inspectorState = emptyInspectorState();
    this.loadSeq += 1;
    clear(this.refs.meta);
    clear(this.refs.columns);
    if (this.refs.tagFilters) clear(this.refs.tagFilters);
    if (this.refs.onboarding) {
      clear(this.refs.onboarding);
      this.refs.onboarding.hidden = true;
    }
    this.readiness = null;
    this.closeInspector();
    this.updateToolbar();
    this.onCount(0);
  }

  refresh() {
    if (!this.workspaceId) {
      this.renderEmpty(t("board.selectWorkspace"), "board-state");
      return;
    }
    this.render();
    if (this.selectedTaskId) this.renderTaskDetail();
  }

  startStream() {
    if (!this.workspaceId) return;
    if (this.stream && this.streamWorkspace === this.workspaceId) return;
    this.stopStream();
    this.streamWorkspace = this.workspaceId;
    this.streamErrorNotified = false;
    this.stream = new BoardStream({
      workspaceId: this.workspaceId,
      getToken: getAccessToken,
      onUnauthorized: this.onUnauthorized,
      onEvent: () => {
        this.streamErrorNotified = false;
        this.scheduleRefresh();
      },
      onError: (err) => {
        if (this.streamErrorNotified) return;
        this.streamErrorNotified = true;
        this.showToast(describeError(err), "warn");
      },
    });
    this.stream.start();
  }

  stopStream() {
    if (this.refreshTimer) {
      clearTimeout(this.refreshTimer);
      this.refreshTimer = null;
    }
    if (this.stream) {
      this.stream.stop();
      this.stream = null;
    }
    this.streamWorkspace = "";
  }

  scheduleRefresh() {
    if (this.refreshTimer) clearTimeout(this.refreshTimer);
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = null;
      if (this.drag?.drag || this.drag?.pending) {
        this.scheduleRefresh();
        return;
      }
      if (this.workspaceId) this.load(this.workspaceId, { fromStream: true });
    }, 250);
  }

  async load(workspaceId, options = {}) {
    const switched = (workspaceId || "") !== this.workspaceId;
    this.workspaceId = workspaceId || "";
    const seq = ++this.loadSeq;
    if (!this.workspaceId) {
      this.stopStream();
      this.board = null;
      this.columns = [];
      this.tasks = [];
      this.readiness = null;
      this.renderEmpty(t("board.selectWorkspace"), "board-state");
      return;
    }

    if (!options.fromStream || switched) {
      this.renderOnboarding();
      this.renderLoading();
    }
    try {
      const [boardResponse, tasks, queuedSessions, readiness] = await Promise.all([
        rpc(GET_BOARD_PATH, { workspaceId: this.workspaceId }, { workspaceId: this.workspaceId }),
        fetchAllTasks(this.workspaceId, { includeArchived: true }),
        fetchQueuedSessions(this.workspaceId).catch(() => []),
        !options.fromStream || switched
          ? this.fetchReadiness(this.workspaceId)
          : Promise.resolve(this.readiness),
      ]);
      if (seq !== this.loadSeq) return;
      this.board = boardResponse.board || null;
      this.columns = boardResponse.columns || [];
      this.tasks = tasks;
      this.tags = Array.isArray(boardResponse.tags) ? boardResponse.tags : [];
      this.readiness = readiness;
      this.setQueuedSessions(queuedSessions);
      this.render();
      const target = options.pendingTaskId || "";
      if (target) this.selectTask(target, { reveal: true });
      this.startStream();
    } catch (err) {
      if (seq !== this.loadSeq) return;
      if (!options.fromStream) {
        this.renderError(err);
        this.showToast(describeError(err), "error");
      }
    }
  }

  renderLoading() {
    this.renderEmpty(t("board.loading"), "board-loading");
  }

  renderEmpty(message, testId = "board-state") {
    clear(this.refs.meta);
    if (this.refs.onboarding) {
      this.refs.onboarding.replaceChildren();
      this.refs.onboarding.hidden = true;
    }
    this.onCount(0);
    if (this.refs.columns) {
      clear(this.refs.columns);
      this.refs.columns.appendChild(
        el("div", { class: "state", attrs: { "data-testid": testId } }, [
          el("p", { class: "state-title", text: message }),
        ]),
      );
    }
    this.closeInspector();
  }

  renderError(err) {
    clear(this.refs.meta);
    if (this.refs.onboarding) {
      this.refs.onboarding.replaceChildren();
      this.refs.onboarding.hidden = true;
    }
    this.onCount(0);
    if (this.refs.columns) {
      clear(this.refs.columns);
      this.refs.columns.appendChild(
        el("div", { class: "state", attrs: { "data-testid": "board-error" } }, [
          el("p", { class: "state-title", text: t("board.error.title") }),
          el("p", { class: "state-desc", text: describeError(err) }),
          el("button", {
            class: "btn btn--sm",
            type: "button",
            text: t("common.retry"),
            onClick: () => this.load(this.workspaceId),
          }),
        ]),
      );
    }
    this.closeInspector();
  }

  render() {
    if (!this.refs.meta || !this.refs.columns) return;
    clear(this.refs.meta);
    this.onCount(this.tasks.filter((task) => !isArchivedTask(task)).length);
    if (!this.board) {
      clear(this.refs.columns);
      this.refs.columns.appendChild(
        el("div", { class: "state", attrs: { "data-testid": "board-empty" } }, [
          el("p", { class: "state-title", text: t("board.empty.title") }),
          el("p", { class: "state-desc", text: t("board.empty.body") }),
        ]),
      );
      return;
    }
    renderBoardMeta(this);
    renderTagFilters(this);
    this.renderOnboarding();
    renderColumns(this);
    this.restoreKeyboardFocus();
    this.updateToolbar();
    if (this.selectedTaskId) this.renderTaskDetail();
  }

  restoreKeyboardFocus() {
    if (!this.keyboardFocusTaskId) return;
    const card = [...(this.refs.columns?.querySelectorAll('[data-testid="task-card"]') || [])].find(
      (node) => node.dataset.taskId === this.keyboardFocusTaskId,
    );
    if (!card) return;
    const active = document.activeElement;
    if (active && active !== document.body && active !== card && !active.classList?.contains("task-card")) {
      return;
    }
    card.focus({ preventScroll: true });
  }

  onboardingDismissKey(workspaceId) {
    return `agentmesh.onboarding.dismissed.${workspaceId}`;
  }

  isOnboardingDismissed(workspaceId) {
    try {
      return Boolean(workspaceId && localStorage.getItem(this.onboardingDismissKey(workspaceId)) === "1");
    } catch {
      return false;
    }
  }

  dismissOnboarding() {
    if (!this.workspaceId) return;
    try {
      localStorage.setItem(this.onboardingDismissKey(this.workspaceId), "1");
    } catch {
      // ignore storage errors
    }
    this.renderOnboarding();
  }

  async fetchReadiness(workspaceId) {
    if (!workspaceId || this.isOnboardingDismissed(workspaceId)) {
      return null;
    }
    const [modelsRes, agentsRes, devicesRes] = await Promise.allSettled([
      listModels({ workspaceId, includeGlobal: true }),
      listAgents(workspaceId, { includeGlobal: true }),
      listDevices(workspaceId, {}),
    ]);
    const models = modelsRes.status === "fulfilled" ? modelsRes.value : null;
    const agents = agentsRes.status === "fulfilled" ? agentsRes.value.agents : null;
    const devices = devicesRes.status === "fulfilled" ? devicesRes.value.devices : null;
    if (!models && !agents && !devices) {
      return null;
    }
    const hasModel = Array.isArray(models) ? models.some((m) => m.isEnabled !== false) : true;
    const hasAgent = Array.isArray(agents) ? agents.length > 0 : true;
    const hasOnlineNode = Array.isArray(devices)
      ? devices.some((d) => d.statusKey === "online" || d.statusKey === "busy")
      : true;
    return { hasModel, hasAgent, hasOnlineNode };
  }

  renderOnboarding() {
    const box = this.refs.onboarding;
    if (!box) return;
    box.replaceChildren();
    if (!this.board || !this.workspaceId || !this.readiness || this.isOnboardingDismissed(this.workspaceId)) {
      box.hidden = true;
      return;
    }
    const hasTask = this.tasks.some((task) => !isArchivedTask(task));
    if (hasTask) {
      box.hidden = true;
      return;
    }
    const { hasModel, hasAgent, hasOnlineNode } = this.readiness;

    const stepRow = (done, label, ctaLabel, onClick) =>
      el("div", { class: "board-onboarding-step" + (done ? " is-done" : "") }, [
        el("span", { class: "board-onboarding-label" }, [
          el("span", { class: "board-onboarding-check", text: done ? "✓" : "○" }),
          el("span", { text: label }),
        ]),
        !done && ctaLabel
          ? el("button", { class: "btn btn--xs", type: "button", text: ctaLabel, onClick })
          : null,
      ]);

    box.appendChild(
      el("div", { class: "board-onboarding-head" }, [
        el("span", { class: "board-onboarding-title", text: t("board.onboarding.title") }),
        el("button", {
          class: "btn-link",
          type: "button",
          text: t("board.onboarding.dismiss"),
          onClick: () => this.dismissOnboarding(),
        }),
      ]),
    );
    box.appendChild(
      el("div", { class: "board-onboarding-steps" }, [
        stepRow(hasModel, t("board.onboarding.model"), t("board.onboarding.configure"), () =>
          this.onNavigateAdmin("quick-model"),
        ),
        stepRow(hasAgent, t("board.onboarding.agent"), t("board.onboarding.configure"), () =>
          this.onNavigateAdmin("agents"),
        ),
        stepRow(hasOnlineNode, t("board.onboarding.node"), t("board.onboarding.enroll"), () =>
          this.onNavigateAdmin("devices"),
        ),
        stepRow(hasTask, t("board.onboarding.task"), t("board.newTask"), () =>
          this.openCreateTask(),
        ),
      ]),
    );
    box.hidden = false;
  }

  updateToolbar() {
    if (this.refs.archivedToggle) {
      const on = this.filters.archived;
      this.refs.archivedToggle.classList.toggle("is-on", on);
      this.refs.archivedToggle.setAttribute("aria-pressed", on ? "true" : "false");
    }
    this.refs.allFilter?.classList.toggle(
      "is-on",
      !this.filters.archived && this.filters.tagIds.size === 0,
    );
  }

  toggleArchived() {
    this.filters.archived = !this.filters.archived;
    this.render();
    if (this.selectedTaskId) this.renderTaskDetail();
  }

  toggleTagFilter(tagId) {
    if (this.filters.tagIds.has(tagId)) this.filters.tagIds.delete(tagId);
    else this.filters.tagIds.add(tagId);
    this.render();
  }

  clearFilters() {
    this.filters.archived = false;
    this.filters.tagIds.clear();
    this.render();
  }

  // setQueuedSessions rebuilds the task -> queued-session projection from one
  // authoritative ListSessions page. It only replaces state; the caller renders.
  setQueuedSessions(sessions) {
    const next = new Map();
    for (const session of sessions || []) {
      const status = normalizeSessionStatus(session.status);
      if (status !== "QUEUED") continue;
      const taskId = session.taskId || session.task_id || "";
      const sessionId = session.id || "";
      if (taskId && sessionId) next.set(taskId, sessionId);
    }
    this.queuedByTask = next;
  }

  queuedSessionFor(taskId) {
    return this.queuedByTask.get(taskId) || "";
  }

  // setTaskQueued keeps the badge honest immediately after a start/reuse
  // response, without waiting for the next ListSessions refresh. Callers render.
  setTaskQueued(taskId, sessionId) {
    if (!taskId) return;
    if (sessionId) this.queuedByTask.set(taskId, sessionId);
    else this.queuedByTask.delete(taskId);
  }

  openQueuedSession(taskId) {
    const sessionId = this.queuedSessionFor(taskId);
    if (sessionId) this.onOpenSession(sessionId, this.workspaceId);
    else this.onOpenSessions({ status: "QUEUED" });
  }

  openCreateTask(columnId) {
    this.dialogs.openCreate({
      columns: this.columns,
      tags: this.tags,
      defaultColumnId: columnId || "",
    });
  }

  openTagManager() {
    this.tagManagerView.open();
  }

  positionFor(columnId, index, excludeTaskId) {
    const neighbors = this.tasks
      .filter(
        (task) =>
          task.id !== excludeTaskId &&
          (task.columnId || task.column_id) === columnId &&
          !isArchivedTask(task),
      )
      .sort(comparePosition);
    return positionAtIndex(neighbors, index);
  }

  async moveTask(taskId, columnId, index, options = {}) {
    try {
      const response = await moveTaskTo(this, taskId, columnId, index, options);
      if (response?.autoStarted && response.startedSessionId) {
        this.showToast(t("board.move.autoStarted"));
        this.onOpenSession(response.startedSessionId, this.workspaceId);
      }
      return response;
    } catch (err) {
      if (isWipLimitError(err) && !options.wipOverrideConfirmed) {
        const column = this.columns.find((item) => item.id === columnId);
        const confirmed = await this.dialogs.confirmWip({
          columnName: column?.name || "",
          limit: column?.wipLimit,
        });
        if (confirmed) {
          return this.moveTask(taskId, columnId, index, { wipOverrideConfirmed: true });
        }
        return null;
      }
      this.showToast(describeError(err), "error");
      return null;
    }
  }

  handleCardKeydown(event, task) {
    if (!event.altKey) return;
    const key = event.key;
    if (!["ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight"].includes(key)) return;
    event.preventDefault();
    const currentColumn = task.columnId || task.column_id;
    const columns = [...this.columns].sort(comparePosition);
    const columnIndex = columns.findIndex((column) => column.id === currentColumn);
    if (columnIndex < 0) return;

    if (key === "ArrowLeft" || key === "ArrowRight") {
      const delta = key === "ArrowLeft" ? -1 : 1;
      const nextColumn = columns[(columnIndex + delta + columns.length) % columns.length];
      if (nextColumn) this.moveCardWithFocus(task.id, nextColumn.id, 0);
      return;
    }
    const siblings = visibleTasks(this)
      .filter((item) => (item.columnId || item.column_id) === currentColumn && item.id !== task.id)
      .sort(comparePosition);
    const currentIndex = siblings.findIndex(
      (item) => comparePosition(item, task) > 0,
    );
    const effective = currentIndex === -1 ? siblings.length : currentIndex;
    const nextIndex = key === "ArrowUp" ? Math.max(0, effective - 1) : effective + 1;
    this.moveCardWithFocus(task.id, currentColumn, nextIndex);
  }

  async moveCardWithFocus(taskId, columnId, index) {
    this.keyboardFocusTaskId = taskId;
    const response = await this.moveTask(taskId, columnId, index);
    if (!response) {
      this.keyboardFocusTaskId = "";
      return;
    }
    this.restoreKeyboardFocus();
    if (this.focusRestoreTimer) clearTimeout(this.focusRestoreTimer);
    this.focusRestoreTimer = setTimeout(() => {
      this.focusRestoreTimer = null;
      this.keyboardFocusTaskId = "";
    }, 600);
  }

  selectTask(taskId, options = {}) {
    if (!taskId) return;
    if (this.drag.consumeSuppressedClick()) return;
    this.selectedTaskId = taskId;
    this.events = [];
    this.eventsError = null;
    this.inspectorState = emptyInspectorState();
    this.render();
    this.openInspector();
    if (options.reveal) this.refs.inspector?.scrollIntoView({ block: "nearest" });
    this.loadEvents(taskId);
    this.loadGraphFor(taskId);
    this.loadSuggestionsFor(taskId);
  }

  loadGraphFor(taskId) {
    loadGraph(this, taskId);
  }

  loadSuggestionsFor(taskId) {
    loadSuggestions(this, taskId);
  }

  openInspector() {
    if (!this.refs.inspector) return;
    this.refs.inspector.classList.add("is-open");
    this.refs.inspector.setAttribute("aria-hidden", "false");
  }

  closeInspector() {
    if (!this.refs.inspector) return;
    this.refs.inspector.classList.remove("is-open");
    this.refs.inspector.setAttribute("aria-hidden", "true");
    clear(this.refs.inspector);
    this.inspectorState = emptyInspectorState();
    if (this.selectedTaskId) {
      this.selectedTaskId = "";
      this.events = [];
      for (const card of this.refs.columns?.querySelectorAll('[data-testid="task-card"]') || []) {
        card.classList.remove("is-selected");
        card.setAttribute("aria-pressed", "false");
      }
    }
  }

  async loadEvents(taskId) {
    const workspaceId = this.workspaceId;
    if (!workspaceId) return;
    this.eventsLoading = true;
    this.eventsError = null;
    this.renderTaskDetail();

    try {
      const response = await rpc(
        LIST_EVENTS_PATH,
        { workspaceId, taskId, pageSize: 50 },
        { workspaceId },
      );
      if (this.selectedTaskId !== taskId) return;
      this.events = Array.isArray(response.events) ? response.events : [];
    } catch (err) {
      if (this.selectedTaskId !== taskId) return;
      this.eventsError = err;
    } finally {
      if (this.selectedTaskId === taskId) {
        this.eventsLoading = false;
        this.renderTaskDetail();
      }
    }
  }

  renderTaskDetail() {
    // Preserve in-progress task edits when background SSE or graph refreshes arrive.
    if (this.inspectorState.editing && this.refs.inspector?.querySelector('[data-testid="task-edit-save"]')) {
      return;
    }
    renderTaskInspector(this);
  }
}

function emptyInspectorState() {
  return {
    editing: false,
    graph: null,
    graphLoading: false,
    graphError: null,
    suggestions: [],
    suggestionsLoading: false,
    suggestionsError: null,
  };
}
