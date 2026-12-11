// Read-only Kanban board and task inspector, rendered in the flight-console
// (hairline columns, compact cards, right-hand inspector drawer).
//
// The board is fed by GetBoard/ListTasks and kept fresh by the workspace SSE
// stream. Task create/move still belongs to the desktop app; this client only
// observes real Hub state.

import { describeError, getAccessToken, rpc } from "./api.js";
import { clear, el, humanizeEnum, relativeTime, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import { BoardStream } from "./sse.js";
import { renderTaskInspector } from "./task-inspector.js";

const GET_BOARD_PATH = "/task.v1.TaskBoardService/GetBoard";
const LIST_TASKS_PATH = "/task.v1.TaskBoardService/ListTasks";
const LIST_EVENTS_PATH = "/task.v1.TaskBoardService/ListTaskEvents";

export class BoardView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onOpenSession = options.onOpenSession || (() => {});
    this.onUnauthorized = options.onUnauthorized || (async () => false);
    this.onCount = options.onCount || (() => {});
    this.refs = {
      meta: document.getElementById("board-meta"),
      columns: document.getElementById("board-columns"),
      inspector: document.getElementById("task-detail"),
    };
    this.workspaceId = "";
    this.board = null;
    this.columns = [];
    this.tasks = [];
    this.selectedTaskId = "";
    this.events = [];
    this.eventsLoading = false;
    this.eventsError = null;
    this.loadSeq = 0;
    this.stream = null;
    this.streamWorkspace = "";
    this.refreshTimer = null;
  }

  reset() {
    this.stopStream();
    this.workspaceId = "";
    this.board = null;
    this.columns = [];
    this.tasks = [];
    this.selectedTaskId = "";
    this.events = [];
    this.loadSeq += 1;
    clear(this.refs.meta);
    clear(this.refs.columns);
    this.closeInspector();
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
    this.stream = new BoardStream({
      workspaceId: this.workspaceId,
      getToken: getAccessToken,
      onUnauthorized: this.onUnauthorized,
      onEvent: () => this.scheduleRefresh(),
      onError: (err) => this.showToast(describeError(err), "warn"),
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
      this.renderEmpty(t("board.selectWorkspace"), "board-state");
      return;
    }

    if (!options.fromStream || switched) this.renderLoading();
    try {
      const [boardResponse, tasks] = await Promise.all([
        rpc(GET_BOARD_PATH, { workspaceId: this.workspaceId }, { workspaceId: this.workspaceId }),
        this.fetchTasks(this.workspaceId),
      ]);
      if (seq !== this.loadSeq) return;
      this.board = boardResponse.board || null;
      this.columns = boardResponse.columns || [];
      this.tasks = tasks;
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

  async fetchTasks(workspaceId) {
    const all = [];
    let pageToken = "";
    for (let page = 0; page < 20; page += 1) {
      const body = { workspaceId, pageSize: 200 };
      if (pageToken) body.pageToken = pageToken;
      const response = await rpc(LIST_TASKS_PATH, body, { workspaceId });
      const tasks = Array.isArray(response.tasks) ? response.tasks : [];
      all.push(...tasks);
      pageToken = response.nextPageToken || "";
      if (!pageToken) break;
    }
    return all;
  }

  renderLoading() {
    this.renderEmpty(t("board.loading"), "board-loading");
  }

  renderEmpty(message, testId = "board-state") {
    clear(this.refs.meta);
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
    clear(this.refs.columns);
    this.onCount(this.tasks.length);

    if (!this.board) {
      this.refs.columns.appendChild(
        el("div", { class: "state", attrs: { "data-testid": "board-empty" } }, [
          el("p", { class: "state-title", text: t("board.empty.title") }),
          el("p", { class: "state-desc", text: t("board.empty.body") }),
        ]),
      );
      return;
    }

    this.refs.meta.appendChild(
      el("span", { class: "board-name", attrs: { "data-testid": "board-title" }, text: this.board.name || t("board.titleFallback") }),
    );
    this.refs.meta.appendChild(
      el("span", { class: "board-desc", text: this.board.description || t("board.descriptionFallback") }),
    );
    this.refs.meta.appendChild(
      el("span", {
        class: "chip",
        attrs: { "data-testid": "board-task-count" },
        text: tn("board.stats.tasks", this.tasks.length),
      }),
    );
    this.refs.meta.appendChild(
      el("span", {
        class: "chip",
        attrs: { "data-testid": "board-column-count" },
        text: tn("board.stats.columns", this.columns.length),
      }),
    );

    const columns = [...this.columns].sort(comparePosition);
    for (const column of columns) {
      const tasks = this.tasks
        .filter((task) => (task.columnId || task.column_id) === column.id)
        .sort(comparePosition);
      this.refs.columns.appendChild(this.columnElement(column, tasks));
    }
    if (this.selectedTaskId) this.renderTaskDetail();
  }

  columnElement(column, tasks) {
    const category = String(column.category || "").toUpperCase().replace(/^COLUMN_CATEGORY_/, "");
    const dotClass =
      category === "ACTIVE" ? "is-running is-live" : category === "REVIEW" ? "is-waiting" : category === "DONE" ? "is-success" : "is-idle";
    const header = el("header", { class: "col-head" }, [
      el("span", { class: "dot " + dotClass, attrs: { "aria-hidden": "true" } }),
      el("span", {
        class: "col-name",
        text: column.name || humanizeEnum(column.category, "COLUMN_CATEGORY_"),
      }),
      el("span", { class: "col-count", text: String(tasks.length) }),
    ]);

    const body = el("div", { class: "col-body" });
    if (tasks.length === 0) {
      body.appendChild(el("p", { class: "column-empty", text: t("board.column.empty") }));
    } else {
      for (const task of tasks) body.appendChild(this.taskCard(task, column));
    }

    return el(
      "section",
      {
        class: "col board-column",
        dataset: { category: String(column.category || ""), columnId: column.id || "" },
        attrs: {
          "aria-label": column.name || t("board.column.aria"),
          "data-testid": "board-column",
        },
      },
      [header, body],
    );
  }

  taskCard(task, column) {
    const priority = humanizeEnum(task.priority, "TASK_PRIORITY_") || t("board.priority.none");
    const selected = task.id === this.selectedTaskId;
    const activeSession = task.activeSessionId || task.active_session_id;
    const card = el("button", {
      class: "card task-card" + (selected ? " is-selected" : ""),
      type: "button",
      dataset: { taskId: task.id || "" },
      attrs: { "aria-pressed": selected ? "true" : "false", "data-testid": "task-card" },
      onClick: () => this.selectTask(task.id, { reveal: true }),
    });

    card.appendChild(
      el("span", { class: "card-top" }, [
        el("span", { class: "card-id", text: shortID(task.id, 8) }),
        el("span", { class: "card-pri", text: priority }),
      ]),
    );
    card.appendChild(
      el("span", { class: "card-title", text: task.title || t("board.detail.titleFallback") }),
    );

    const tags = Array.isArray(task.tags) ? task.tags : [];
    if (tags.length > 0) {
      const tagRow = el("span", { class: "card-tags" });
      for (const tag of tags.slice(0, 3)) {
        const name = tag?.tagName || tag?.tag_name || "";
        if (!name) continue;
        tagRow.appendChild(el("span", { class: "tag badge-tag", text: name }));
      }
      if (tagRow.childNodes.length > 0) card.appendChild(tagRow);
    }

    const meta = el("span", { class: "card-meta" }, [
      el("span", {
        class: "dot " + (activeSession ? "is-running is-live" : "is-idle"),
        attrs: { "aria-hidden": "true" },
      }),
      el("span", {
        class: "mono",
        text:
          shortID(task.preferredDeviceId || task.preferred_device_id, 14) ||
          column?.name ||
          "—",
      }),
      el("span", { text: "·" }),
      el("span", { text: relativeTime(task.updatedAt || task.updated_at) }),
    ]);
    card.appendChild(meta);
    return card;
  }

  selectTask(taskId, options = {}) {
    if (!taskId) return;
    this.selectedTaskId = taskId;
    this.events = [];
    this.eventsError = null;
    this.render();
    this.openInspector();
    if (options.reveal) this.refs.inspector?.scrollIntoView({ block: "nearest" });
    this.loadEvents(taskId);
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
    renderTaskInspector(this);
  }
}

function comparePosition(a, b) {
  const left = Number.parseFloat(a?.position ?? "0");
  const right = Number.parseFloat(b?.position ?? "0");
  const safeLeft = Number.isFinite(left) ? left : 0;
  const safeRight = Number.isFinite(right) ? right : 0;
  return safeLeft - safeRight;
}
