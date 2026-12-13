// Pure-ish renderers for the Kanban grid and its filter chips. BoardView owns
// state and actions; this module only turns state into flight-console markup.

import { colorDot, el, humanizeEnum, relativeTime, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import { comparePosition, isArchivedTask } from "./task-api.js";

export function visibleTasks(view) {
  const archived = view.filters.archived === true;
  const tagIds = view.filters.tagIds;
  return view.tasks
    .filter((task) => (archived ? isArchivedTask(task) : !isArchivedTask(task)))
    .filter((task) => {
      if (!tagIds || tagIds.size === 0) return true;
      const links = Array.isArray(task.tags) ? task.tags : [];
      return links.some((link) => tagIds.has(link.tagId || link.tag_id));
    })
    .sort(comparePosition);
}

export function renderBoardMeta(view) {
  const meta = view.refs.meta;
  if (!meta) return;
  const activeCount = view.tasks.filter((task) => !isArchivedTask(task)).length;
  const archivedCount = view.tasks.filter(isArchivedTask).length;

  meta.appendChild(
    el("span", {
      class: "board-name",
      attrs: { "data-testid": "board-title" },
      text: view.board?.name || t("board.titleFallback"),
    }),
  );
  meta.appendChild(
    el("span", {
      class: "board-desc",
      text: view.board?.description || t("board.descriptionFallback"),
    }),
  );
  meta.appendChild(
    el("span", {
      class: "chip",
      attrs: { "data-testid": "board-task-count" },
      text: tn("board.stats.tasks", activeCount),
    }),
  );
  meta.appendChild(
    el("span", {
      class: "chip",
      attrs: { "data-testid": "board-column-count" },
      text: tn("board.stats.columns", view.columns.length),
    }),
  );
  if (view.filters.archived) {
    meta.appendChild(
      el("span", {
        class: "chip chip--accent",
        attrs: { "data-testid": "board-archived-count" },
        text: tn("board.stats.archived", archivedCount),
      }),
    );
  }
}

export function renderTagFilters(view) {
  const container = view.refs.tagFilters;
  if (!container) return;
  container.replaceChildren();
  const tags = (view.tags || []).filter((tag) => !tag.isArchived);
  if (tags.length === 0) {
    container.hidden = true;
    return;
  }
  container.hidden = false;
  container.appendChild(
    el("span", { class: "filter-label", text: t("board.filter.tags") }),
  );
  for (const tag of tags) {
    const active = view.filters.tagIds.has(tag.id);
    container.appendChild(
      el("button", {
        class: "filter-chip tag-filter" + (active ? " is-on" : ""),
        type: "button",
        dataset: { tagId: tag.id },
        attrs: {
          "data-testid": "board-tag-filter",
          "aria-pressed": active ? "true" : "false",
        },
        onClick: () => view.toggleTagFilter(tag.id),
      }, [
        colorDot(tag.color),
        el("span", { text: tag.name }),
      ]),
    );
  }
}

export function renderColumns(view) {
  const container = view.refs.columns;
  if (!container) return;
  container.replaceChildren();
  if (!view.board) {
    container.appendChild(
      el("div", { class: "state", attrs: { "data-testid": "board-empty" } }, [
        el("p", { class: "state-title", text: t("board.empty.title") }),
        el("p", { class: "state-desc", text: t("board.empty.body") }),
      ]),
    );
    return;
  }

  const tasks = visibleTasks(view);
  const columns = [...view.columns].sort(comparePosition);
  for (const column of columns) {
    const columnTasks = tasks.filter((task) => (task.columnId || task.column_id) === column.id);
    container.appendChild(columnElement(view, column, columnTasks));
  }
}

function columnElement(view, column, tasks) {
  const category = String(column.category || "").toUpperCase().replace(/^COLUMN_CATEGORY_/, "");
  const dotClass =
    category === "ACTIVE"
      ? "is-running is-live"
      : category === "REVIEW"
        ? "is-waiting"
        : category === "DONE"
          ? "is-success"
          : "is-idle";
  const header = el("header", { class: "col-head" }, [
    el("span", { class: "dot " + dotClass, attrs: { "aria-hidden": "true" } }),
    el("span", {
      class: "col-name",
      text: column.name || humanizeEnum(column.category, "COLUMN_CATEGORY_"),
    }),
    el("span", { class: "col-count", text: String(tasks.length) }),
    column.wipLimit
      ? el("span", {
          class: "col-wip",
          text: t("board.wipLabel", { limit: column.wipLimit }),
        })
      : null,
  ]);

  const body = el("div", {
    class: "col-body",
    dataset: { columnId: column.id || "", dropZone: "true" },
  });
  if (tasks.length === 0) {
    body.appendChild(el("p", { class: "column-empty", text: t("board.column.empty") }));
  } else {
    for (const task of tasks) body.appendChild(taskCard(view, task, column));
  }

  const foot = el("div", { class: "col-foot" }, [
    el("button", {
      class: "col-add",
      type: "button",
      attrs: { "data-testid": "column-add-task" },
      dataset: { columnId: column.id },
      onClick: () => view.openCreateTask(column.id),
    }, [el("span", { text: t("board.column.add") })]),
  ]);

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
    [header, body, foot],
  );
}

function taskCard(view, task, column) {
  const priority = humanizeEnum(task.priority, "TASK_PRIORITY_") || t("board.priority.none");
  const selected = task.id === view.selectedTaskId;
  const archived = isArchivedTask(task);
  const activeSession = task.activeSessionId || task.active_session_id;
  const queuedSession = view.queuedSessionFor?.(task.id) || "";
  // A div with role=button (rather than a <button>) keeps the queued badge a
  // real nested button instead of invalid interactive-inside-interactive HTML.
  const card = el("div", {
    class:
      "card task-card" +
      (selected ? " is-selected" : "") +
      (archived ? " is-archived" : "") +
      (queuedSession ? " is-queued" : ""),
    dataset: {
      taskId: task.id || "",
      columnId: task.columnId || task.column_id || "",
      position: task.position || "",
    },
    attrs: {
      role: "button",
      tabindex: "0",
      "aria-pressed": selected ? "true" : "false",
      "aria-describedby": "board-drag-hint",
      "data-testid": "task-card",
    },
    onClick: () => view.selectTask(task.id, { reveal: true }),
    onKeydown: (event) => {
      if (event.target !== card) return;
      if (event.key === "Enter" || event.key === " ") {
        event.preventDefault();
        view.selectTask(task.id, { reveal: true });
        return;
      }
      view.handleCardKeydown(event, task);
    },
  });

  card.appendChild(
    el("span", { class: "card-top" }, [
      el("span", { class: "card-id", text: shortID(task.id, 8) }),
      queuedSession
        ? el("button", {
            class: "card-queued",
            type: "button",
            attrs: {
              "data-testid": "task-queued-badge",
              title: t("board.queued.hint"),
              "aria-label": t("board.queued.aria"),
            },
            onClick: (event) => {
              event.stopPropagation();
              view.openQueuedSession(task.id);
            },
          }, [el("span", { text: t("board.queued.badge") })])
        : null,
      archived
        ? el("span", { class: "card-archived", text: t("board.archived.badge") })
        : null,
      el("span", { class: "card-pri", text: priority }),
    ]),
  );
  card.appendChild(
    el("span", { class: "card-title", text: task.title || t("board.detail.titleFallback") }),
  );

  const tags = Array.isArray(task.tags) ? task.tags : [];
  if (tags.length > 0) {
    const tagRow = el("span", { class: "card-tags" });
    for (const tag of tags.slice(0, 4)) {
      const name = tag?.tagName || tag?.tag_name || "";
      if (!name) continue;
      const color = tag?.tagColor || tag?.tag_color || "";
      tagRow.appendChild(
        el("span", { class: "tag badge-tag" }, [
          color ? colorDot(color) : null,
          el("span", { text: name }),
        ]),
      );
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

