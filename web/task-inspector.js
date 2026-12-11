// Task inspector drawer: editable fields, tags, suggestions, dependencies, the
// run action, and the real ListTaskEvents feed. BoardView owns the data; this
// module composes the flight-console sections and delegates writes to actions.

import { describeError } from "./api.js";
import { clear, el, formatTime, humanizeEnum, relativeTime, shortID } from "./dom.js";
import { t } from "./i18n/index.js";
import { setArchived, updateTask } from "./task-actions.js";
import { isArchivedTask, toDateTimeLocal } from "./task-api.js";
import { renderDependencySection } from "./task-deps.js";
import { renderSuggestionSection, renderTagSection } from "./task-tags.js";

const PRIORITIES = ["P0", "P1", "P2", "P3"];

function priorityValue(task) {
  const raw = String(task?.priority || "").toUpperCase();
  const short = raw.replace(/^TASK_PRIORITY_/, "");
  return PRIORITIES.includes(short) ? short : "P2";
}

export function renderTaskInspector(view) {
  const container = view.refs.inspector;
  if (!container) return;
  clear(container);
  if (!view.selectedTaskId) return;

  const task = view.tasks.find((item) => item.id === view.selectedTaskId);
  if (!task) {
    container.appendChild(el("p", { class: "muted insp-empty", text: t("board.detail.missing") }));
    return;
  }

  const column = view.columns.find((item) => item.id === (task.columnId || task.column_id));
  const activeSessionId = task.activeSessionId || task.active_session_id;
  const archived = isArchivedTask(task);
  const editing = view.inspectorState.editing && !archived;

  container.appendChild(inspectorHeader(view, task, column, activeSessionId, archived, editing));

  const body = el("div", { class: "insp-body" });
  if (editing) {
    body.appendChild(editForm(view, task));
  } else {
    body.appendChild(titleBlock(task, archived));
    body.appendChild(statusLine(task, column, activeSessionId));
    body.appendChild(metaGrid(task, column, archived));
    if (archived) {
      body.appendChild(
        el("p", { class: "archived-banner", attrs: { "data-testid": "task-archived-banner" } }, [
          t("insp.archivedNotice"),
        ]),
      );
    }
    appendMaybe(body, reviewSection(view, task, column));
    appendMaybe(body, descriptionSection(task));
    appendMaybe(body, activeSessionSection(view, task, activeSessionId));
    body.appendChild(renderTagSection(view, task));
    const suggestions = renderSuggestionSection(view, task);
    if (suggestions) body.appendChild(suggestions);
    body.appendChild(renderDependencySection(view, task));
    body.appendChild(activitySection(view, task));
  }
  container.appendChild(body);
}

function inspectorHeader(view, task, column, activeSessionId, archived, editing) {
  const actions = [];
  if (!editing) {
    actions.push(
      editButton(view, Boolean(archived)),
      runButton(view, task, Boolean(archived), Boolean(activeSessionId)),
      archiveButton(view, task, Boolean(archived)),
    );
  }
  actions.push(
    el("button", {
      class: "icon-btn",
      type: "button",
      attrs: { "data-testid": "task-detail-close", "aria-label": t("board.detail.closeAria") },
      onClick: () => view.closeInspector(),
    }, [
      el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
        el("use", { attrs: { href: "#i-close" } }),
      ]),
    ]),
  );

  const chipClass = archived ? "chip--danger" : activeSessionId ? "chip--success" : "chip--accent";
  const dotClass = archived ? "is-danger" : activeSessionId ? "is-running is-live" : "is-accent";
  return el("header", { class: "insp-head" }, [
    el("span", { class: "insp-id", text: shortID(task.id, 8) }),
    el("span", { class: "chip " + chipClass }, [
      el("span", { class: "dot " + dotClass, attrs: { "aria-hidden": "true" } }),
      el("span", {
        text: archived
          ? t("board.archived.badge")
          : activeSessionId
            ? t("board.detail.activeSession")
            : column?.name || t("board.detail.columnFallback"),
      }),
    ]),
    el("span", { class: "insp-actions" }, actions),
  ]);
}

function editButton(view, archived) {
  return el("button", {
    class: "btn btn--sm",
    type: "button",
    text: t("insp.edit"),
    attrs: { "data-testid": "task-edit-toggle" },
    disabled: archived,
    title: archived ? t("insp.edit.archivedDisabled") : "",
    onClick: () => {
      view.inspectorState.editing = true;
      view.inspectorState.error = null;
      view.renderTaskDetail();
    },
  });
}

function runButton(view, task, archived, activeSession) {
  return el("button", {
    class: "btn btn--sm btn--primary",
    type: "button",
    text: t("insp.run"),
    attrs: { "data-testid": "task-run" },
    disabled: archived || activeSession,
    title: archived
      ? t("insp.run.archivedDisabled")
      : activeSession
        ? t("insp.run.activeDisabled")
        : "",
    onClick: () => view.dialogs.openRun(task),
  });
}

function archiveButton(view, task, archived) {
  return el("button", {
    class: "btn btn--sm",
    type: "button",
    text: archived ? t("insp.unarchive") : t("insp.archive"),
    attrs: { "data-testid": archived ? "task-restore" : "task-archive" },
    onClick: async () => {
      try {
        await setArchived(view, task.id, archived);
        view.showToast(archived ? t("insp.unarchive.success") : t("insp.archive.success"));
      } catch (err) {
        view.showToast(describeError(err), "error");
      }
    },
  });
}

function titleBlock(task, archived) {
  return el("div", { class: "insp-title-block" }, [
    el("h2", {
      class: "insp-title",
      text: task.title || t("board.detail.titleFallback"),
      attrs: { "data-testid": "task-title" },
    }),
    archived
      ? el("span", { class: "chip chip--danger", text: t("board.archived.badge") })
      : null,
  ]);
}

function statusLine(task, column, activeSessionId) {
  return el("div", { class: "insp-statusline" }, [
    el("span", { class: "status" }, [
      el("span", {
        class: "dot " + (activeSessionId ? "is-running is-live" : "is-idle"),
        attrs: { "aria-hidden": "true" },
      }),
      el("span", { class: "mono", text: shortID(task.id, 8) }),
    ]),
    el("span", {
      class: "muted small",
      text:
        [shortID(task.preferredDeviceId || task.preferred_device_id, 14), column?.name]
          .filter(Boolean)
          .join(" · ") || t("board.descriptionFallback"),
    }),
    el("span", { class: "ctx-spacer" }),
    el("span", { class: "set-note", text: relativeTime(task.updatedAt || task.updated_at) }),
  ]);
}

function metaGrid(task, column, archived) {
  const priority = humanizeEnum(task.priority, "TASK_PRIORITY_") || t("board.priority.none");
  const due = task.dueAt || task.due_at;
  return el("div", { class: "insp-meta" }, [
    metaItem(t("insp.column"), column?.name || t("board.detail.columnFallback")),
    metaItem(t("insp.priority"), priority),
    metaItem(t("insp.due"), due ? formatTime(due) : t("insp.due.none")),
    metaItem(t("board.meta.worktree"), shortID(task.worktreeId || task.worktree_id, 14)),
    metaItem(t("insp.updated"), formatTime(task.updatedAt || task.updated_at)),
    archived
      ? metaItem(t("insp.archivedAt"), formatTime(task.archivedAt || task.archived_at))
      : null,
  ]);
}

function reviewSection(view, task, column) {
  const note = task.reviewNote || task.review_note || "";
  const category = String(column?.category || "").toUpperCase();
  if (!note && !category.endsWith("REVIEW")) return null;
  const section = el("section", { class: "insp-section" }, [
    el("div", { class: "section-head" }, [
      el("h3", { text: t("insp.review"), attrs: { "data-testid": "task-review" } }),
      el("span", { class: "ctx-spacer" }),
      el("span", {
        class: "chip " + (note ? "chip--accent" : ""),
        text: note ? t("insp.review.hasNote") : t("insp.review.none"),
      }),
    ]),
  ]);
  if (note) {
    section.appendChild(el("pre", { class: "task-description", text: note }));
  } else {
    section.appendChild(
      el("p", { class: "muted small", text: t("insp.review.noneBody") }),
    );
  }
  return section;
}

function descriptionSection(task) {
  if (!task.description) return null;
  return el("section", { class: "insp-section" }, [
    el("div", { class: "section-head" }, [el("h3", { text: t("insp.about") })]),
    el("pre", { class: "task-description", text: task.description }),
  ]);
}

function activeSessionSection(view, task, activeSessionId) {
  if (!activeSessionId) return null;
  return el("section", { class: "insp-section" }, [
    el("div", { class: "section-head" }, [
      el("h3", { text: t("board.detail.activeSession") }),
      el("span", { class: "ctx-spacer" }),
      el("span", { class: "chip chip--success" }, [
        el("span", { class: "dot is-running is-live", attrs: { "aria-hidden": "true" } }),
        el("span", { class: "mono", text: "#" + shortID(activeSessionId, 8) }),
      ]),
    ]),
    el("button", {
      class: "btn btn--sm btn--primary",
      type: "button",
      text: t("board.watchSession"),
      attrs: { "data-testid": "task-watch-session" },
      onClick: () => view.onOpenSession(activeSessionId, view.workspaceId),
    }),
  ]);
}

function editForm(view, task) {
  const form = el("form", {
    class: "task-edit-form",
    attrs: { novalidate: "", "data-testid": "task-edit-form" },
  });
  const error = el("p", {
    class: "inline-error small",
    role: "alert",
    attrs: { "data-testid": "task-edit-error", hidden: "" },
  });

  const title = el("input", {
    class: "input",
    type: "text",
    maxlength: "255",
    value: task.title || "",
    attrs: { "data-testid": "task-edit-title" },
  });
  form.appendChild(field(t("insp.edit.title"), title));

  const description = el("textarea", {
    class: "textarea",
    rows: "4",
    attrs: { "data-testid": "task-edit-description" },
  });
  description.value = task.description || "";
  form.appendChild(field(t("insp.edit.description"), description));

  const priority = el("select", {
    class: "input",
    attrs: { "data-testid": "task-edit-priority" },
  });
  for (const value of PRIORITIES) priority.appendChild(el("option", { value, text: value }));
  priority.value = priorityValue(task);
  form.appendChild(field(t("insp.edit.priority"), priority));

  const due = el("input", {
    class: "input",
    type: "datetime-local",
    value: toDateTimeLocal(task.dueAt || task.due_at),
    attrs: { "data-testid": "task-edit-due" },
  });
  form.appendChild(field(t("insp.edit.due"), due));

  const reviewNote = el("textarea", {
    class: "textarea",
    rows: "3",
    attrs: { "data-testid": "task-edit-review" },
  });
  reviewNote.value = task.reviewNote || task.review_note || "";
  form.appendChild(field(t("insp.edit.reviewNote"), reviewNote));

  form.appendChild(error);

  const save = el("button", {
    class: "btn btn--primary",
    type: "submit",
    text: t("insp.edit.save"),
    attrs: { "data-testid": "task-edit-save" },
  });
  form.appendChild(
    el("div", { class: "edit-actions" }, [
      el("button", {
        class: "btn",
        type: "button",
        text: t("insp.edit.cancel"),
        attrs: { "data-testid": "task-edit-cancel" },
        onClick: () => {
          view.inspectorState.editing = false;
          view.inspectorState.error = null;
          view.renderTaskDetail();
        },
      }),
      save,
    ]),
  );

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    error.hidden = true;
    const nextTitle = title.value.trim();
    if (!nextTitle) {
      error.textContent = t("insp.edit.titleRequired");
      error.hidden = false;
      title.focus();
      return;
    }
    save.disabled = true;
    try {
      await updateTask(view, task.id, {
        title: nextTitle,
        description: description.value,
        priority: priority.value,
        dueAt: due.value,
        reviewNote: reviewNote.value,
      });
      view.inspectorState.editing = false;
      view.showToast(t("insp.edit.saved"));
      view.renderTaskDetail();
    } catch (err) {
      error.textContent = describeError(err);
      error.hidden = false;
    } finally {
      save.disabled = false;
    }
  });

  return form;
}

function activitySection(view, task) {
  const activity = el("section", { class: "insp-section" }, [
    el("div", { class: "section-head" }, [
      el("h3", { text: t("board.activity"), attrs: { "data-testid": "task-activity" } }),
    ]),
  ]);
  if (view.eventsLoading) {
    activity.appendChild(el("p", { class: "muted small", text: t("board.activity.loading") }));
  } else if (view.eventsError) {
    activity.appendChild(el("p", { class: "muted small", text: describeError(view.eventsError) }));
    activity.appendChild(
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("common.retry"),
        onClick: () => view.loadEvents(task.id),
      }),
    );
  } else if (view.events.length === 0) {
    activity.appendChild(el("p", { class: "muted small", text: t("board.activity.empty") }));
  } else {
    activity.appendChild(eventList(view));
  }
  return activity;
}

function eventList(view) {
  const list = el("ol", { class: "event-list" });
  for (const event of view.events) {
    const payload = event.payloadJson || event.payload_json || "";
    const item = el("li", { class: "event-item", attrs: { "data-testid": "task-event" } }, [
      el("div", { class: "event-head" }, [
        el("span", {
          class: "event-type",
          text: humanizeEnum(event.eventType, "TASK_EVENT_TYPE_") || t("board.event.typeFallback"),
        }),
        el("time", { text: formatTime(event.createdAt || event.created_at) }),
      ]),
    ]);
    const actor = humanizeEnum(event.actorType, "ACTOR_TYPE_") || t("board.event.actorFallback");
    item.appendChild(
      el("p", {
        class: "muted small",
        text: `${actor}${
          event.actorAgentId ? t("board.event.agentSuffix", { id: shortID(event.actorAgentId) }) : ""
        }`,
      }),
    );
    if (payload && payload !== "{}") {
      item.appendChild(
        el("details", { class: "event-payload" }, [
          el("summary", { text: t("common.payload") }),
          el("pre", { class: "code", text: prettyPayload(payload) }),
        ]),
      );
    }
    list.appendChild(item);
  }
  return list;
}

function metaItem(label, value) {
  return el("div", {}, [
    el("div", { class: "meta-label", text: label }),
    el("div", { class: "meta-value", text: value || "—" }),
  ]);
}

function field(label, control) {
  return el("label", { class: "field" }, [el("span", { text: label }), control]);
}

function appendMaybe(parent, node) {
  if (node) parent.appendChild(node);
}

function prettyPayload(payload) {
  try {
    return JSON.stringify(JSON.parse(payload), null, 2);
  } catch {
    return String(payload);
  }
}
