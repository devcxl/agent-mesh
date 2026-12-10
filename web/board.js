// Read-only Kanban board and task activity inspector.

import { describeError, getAccessToken, rpc } from "./api.js";
import { clear, el, formatTime, humanizeEnum, shortID } from "./dom.js";
import { BoardStream } from "./sse.js";

const GET_BOARD_PATH = "/task.v1.TaskBoardService/GetBoard";
const LIST_TASKS_PATH = "/task.v1.TaskBoardService/ListTasks";
const LIST_EVENTS_PATH = "/task.v1.TaskBoardService/ListTaskEvents";

export class BoardView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onOpenSession = options.onOpenSession || (() => {});
    this.onUnauthorized = options.onUnauthorized || (async () => false);
    this.refs = {
      meta: document.getElementById("board-meta"),
      columns: document.getElementById("board-columns"),
      detail: document.getElementById("task-detail"),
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
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.columns) clear(this.refs.columns);
    if (this.refs.detail) clear(this.refs.detail);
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
      this.renderEmpty("Select a workspace to view its board.");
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
    this.renderEmpty("Loading board…");
  }

  renderEmpty(message) {
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.columns) {
      clear(this.refs.columns);
      this.refs.columns.appendChild(
        el("div", { class: "state-card" }, [el("p", { class: "muted", text: message })]),
      );
    }
    if (this.refs.detail) clear(this.refs.detail);
    this.selectedTaskId = "";
  }

  renderError(err) {
    if (this.refs.meta) clear(this.refs.meta);
    if (this.refs.columns) {
      clear(this.refs.columns);
      this.refs.columns.appendChild(
        el("div", { class: "state-card state-error" }, [
          el("p", { class: "state-title", text: "Board unavailable" }),
          el("p", { class: "muted", text: describeError(err) }),
          el("button", {
            class: "button button-secondary",
            type: "button",
            text: "Retry",
            onClick: () => this.load(this.workspaceId),
          }),
        ]),
      );
    }
    if (this.refs.detail) clear(this.refs.detail);
  }

  render() {
    if (!this.refs.meta || !this.refs.columns) return;
    const scrollLeft = this.refs.columns.scrollLeft || 0;
    clear(this.refs.meta);
    clear(this.refs.columns);

    if (!this.board) {
      this.refs.columns.appendChild(
        el("div", { class: "state-card" }, [
          el("p", { class: "state-title", text: "No board" }),
          el("p", { class: "muted", text: "This workspace has no board yet." }),
        ]),
      );
      this.renderTaskDetail();
      return;
    }

    this.refs.meta.appendChild(
      el("div", { class: "board-title" }, [
        el("div", {}, [
          el("h2", { text: this.board.name || "Board" }),
          el("p", { class: "muted", text: this.board.description || "Read-only snapshot" }),
        ]),
        el("div", { class: "board-counts" }, [
          el("span", { class: "stat", text: `${this.tasks.length} tasks` }),
          el("span", { class: "stat", text: `${this.columns.length} columns` }),
        ]),
      ]),
    );

    const columns = [...this.columns].sort(comparePosition);
    for (const column of columns) {
      const tasks = this.tasks
        .filter((task) => (task.columnId || task.column_id) === column.id)
        .sort(comparePosition);
      this.refs.columns.appendChild(this.columnElement(column, tasks));
    }

    this.refs.columns.scrollLeft = scrollLeft;
    this.renderTaskDetail();
  }

  columnElement(column, tasks) {
    const wipLimit = column.wipLimit ?? column.wip_limit;
    const header = el("div", { class: "column-head" }, [
      el("h3", { text: column.name || humanizeEnum(column.category, "COLUMN_CATEGORY_") }),
      el("span", {
        class: wipLimit ? "stat stat-warn" : "stat",
        text: wipLimit ? `${tasks.length}/${wipLimit}` : String(tasks.length),
      }),
    ]);

    const list = el("div", { class: "task-list" });
    if (tasks.length === 0) {
      list.appendChild(el("p", { class: "column-empty", text: "No tasks" }));
    } else {
      for (const task of tasks) list.appendChild(this.taskCard(task));
    }

    return el(
      "section",
      {
        class: "board-column",
        dataset: { category: String(column.category || "") },
        attrs: { "aria-label": column.name || "Column" },
      },
      [header, list],
    );
  }

  taskCard(task) {
    const priority = humanizeEnum(task.priority, "TASK_PRIORITY_") || "No priority";
    const selected = task.id === this.selectedTaskId;
    const card = el("button", {
      class: "task-card",
      type: "button",
      dataset: { taskId: task.id || "" },
      attrs: { "aria-pressed": selected ? "true" : "false" },
      onClick: () => this.selectTask(task.id, { reveal: true }),
    });
    if (selected) card.classList.add("is-selected");

    card.appendChild(el("span", { class: "task-title", text: task.title || "Untitled task" }));
    const badges = el("span", { class: "task-badges" }, [
      el("span", { class: `badge priority-${priority.toLowerCase().replace(/\s+/g, "-")}`, text: priority }),
    ]);
    if (task.activeSessionId || task.active_session_id) {
      badges.appendChild(el("span", { class: "badge badge-live", text: "Live" }));
    }
    const tags = Array.isArray(task.tags) ? task.tags : [];
    for (const tag of tags.slice(0, 3)) {
      if (!tag) continue;
      badges.appendChild(
        el("span", { class: "badge badge-tag", text: tag.tagName || tag.tag_name || "" }),
      );
    }
    card.appendChild(badges);
    return card;
  }

  selectTask(taskId, options = {}) {
    if (!taskId) return;
    this.selectedTaskId = taskId;
    this.events = [];
    this.eventsError = null;
    this.render();
    if (options.reveal && this.refs.detail) {
      this.refs.detail.scrollIntoView({ block: "nearest", behavior: "smooth" });
    }
    this.loadEvents(taskId);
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
    const container = this.refs.detail;
    if (!container) return;
    clear(container);

    if (!this.selectedTaskId) {
      container.appendChild(
        el("div", { class: "detail-hint" }, [
          el("p", { class: "state-title", text: "Select a task" }),
          el("p", {
            class: "muted",
            text: "Task details and activity appear here. The board is read-only in the light client.",
          }),
        ]),
      );
      return;
    }

    const task = this.tasks.find((item) => item.id === this.selectedTaskId);
    if (!task) {
      container.appendChild(el("p", { class: "muted", text: "Task no longer on the board." }));
      return;
    }

    const column = this.columns.find((item) => item.id === (task.columnId || task.column_id));
    const header = el("div", { class: "detail-head" }, [
      el("div", {}, [
        el("p", { class: "eyebrow", text: column?.name || "Task" }),
        el("h2", { text: task.title || "Untitled task" }),
      ]),
      el("button", {
        class: "icon-button",
        type: "button",
        text: "Close",
        attrs: { "aria-label": "Close task details" },
        onClick: () => {
          this.selectedTaskId = "";
          this.events = [];
          this.render();
        },
      }),
    ]);
    container.appendChild(header);

    const badges = el("div", { class: "badge-row" }, [
      el("span", {
        class: "badge",
        text: humanizeEnum(task.priority, "TASK_PRIORITY_") || "No priority",
      }),
    ]);
    if (task.activeSessionId || task.active_session_id) {
      badges.appendChild(el("span", { class: "badge badge-live", text: "Active session" }));
    }
    container.appendChild(badges);

    if (task.description) {
      container.appendChild(el("pre", { class: "task-description", text: task.description }));
    }

    container.appendChild(
      el("dl", { class: "meta-grid" }, [
        metaItem("Task", shortID(task.id, 13)),
        metaItem("Created", formatTime(task.createdAt || task.created_at)),
        metaItem("Updated", formatTime(task.updatedAt || task.updated_at)),
        metaItem("Assignee", shortID(task.assigneeAgentId || task.assignee_agent_id)),
        metaItem("Worktree", shortID(task.worktreeId || task.worktree_id)),
        metaItem("Device", shortID(task.preferredDeviceId || task.preferred_device_id)),
      ]),
    );

    const activeSessionId = task.activeSessionId || task.active_session_id;
    if (activeSessionId) {
      container.appendChild(
        el("div", { class: "detail-actions" }, [
          el("button", {
            class: "button button-primary",
            type: "button",
            text: "Watch live session",
            onClick: () => this.onOpenSession(activeSessionId, this.workspaceId),
          }),
        ]),
      );
    }

    container.appendChild(el("h3", { class: "section-title", text: "Activity" }));
    if (this.eventsLoading) {
      container.appendChild(el("p", { class: "muted", text: "Loading events…" }));
      return;
    }
    if (this.eventsError) {
      container.appendChild(
        el("div", { class: "inline-error" }, [
          el("p", { text: describeError(this.eventsError) }),
          el("button", {
            class: "button button-secondary",
            type: "button",
            text: "Retry",
            onClick: () => this.loadEvents(task.id),
          }),
        ]),
      );
      return;
    }
    if (this.events.length === 0) {
      container.appendChild(el("p", { class: "muted", text: "No recorded activity." }));
      return;
    }
    container.appendChild(this.eventList(task));
  }

  eventList(task) {
    const list = el("ol", { class: "event-list" });
    for (const event of this.events) {
      const payload = event.payloadJson || event.payload_json || "";
      const item = el("li", { class: "event-item" }, [
        el("div", { class: "event-head" }, [
          el("span", {
            class: "event-type",
            text: humanizeEnum(event.eventType, "TASK_EVENT_TYPE_") || "Event",
          }),
          el("time", { class: "muted", text: formatTime(event.createdAt || event.created_at) }),
        ]),
      ]);
      const actor = humanizeEnum(event.actorType, "ACTOR_TYPE_") || "Actor";
      item.appendChild(
        el("p", {
          class: "muted",
          text: `${actor}${event.actorAgentId ? ` · agent ${shortID(event.actorAgentId)}` : ""}`,
        }),
      );
      if (payload && payload !== "{}") {
        item.appendChild(
          el("details", { class: "event-payload" }, [
            el("summary", { text: "Payload" }),
            el("pre", { class: "code", text: prettyPayload(payload) }),
          ]),
        );
      }
      list.appendChild(item);
    }
    return el("div", { class: "event-block" }, [list]);
  }
}

function comparePosition(a, b) {
  const left = Number.parseFloat(a?.position ?? "0");
  const right = Number.parseFloat(b?.position ?? "0");
  const safeLeft = Number.isFinite(left) ? left : 0;
  const safeRight = Number.isFinite(right) ? right : 0;
  return safeLeft - safeRight;
}

function metaItem(label, value) {
  return el("div", { class: "meta-item" }, [
    el("dt", { text: label }),
    el("dd", { text: value || "—" }),
  ]);
}

function prettyPayload(payload) {
  try {
    return JSON.stringify(JSON.parse(payload), null, 2);
  } catch {
    return String(payload);
  }
}
