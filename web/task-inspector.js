// Task inspector drawer: renders one task plus its real ListTaskEvents feed.
// Kept separate from the board grid so the drawer can evolve (files, tags,
// checkpoints) without growing board.js.

import { describeError } from "./api.js";
import { clear, el, formatTime, humanizeEnum, relativeTime, shortID } from "./dom.js";
import { t } from "./i18n/index.js";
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
  const priority = humanizeEnum(task.priority, "TASK_PRIORITY_") || t("board.priority.none");

  container.appendChild(
    el("header", { class: "insp-head" }, [
      el("span", { class: "insp-id", text: shortID(task.id, 8) }),
      el(
        "span",
        { class: "chip " + (activeSessionId ? "chip--success" : "chip--accent") },
        [
          el("span", {
            class: "dot " + (activeSessionId ? "is-running is-live" : "is-accent"),
            attrs: { "aria-hidden": "true" },
          }),
          el("span", {
            text: activeSessionId
              ? t("board.detail.activeSession")
              : column?.name || t("board.detail.columnFallback"),
          }),
        ],
      ),
      el(
        "button",
        {
          class: "icon-btn",
          type: "button",
          attrs: { "data-testid": "task-detail-close", "aria-label": t("board.detail.closeAria") },
          onClick: () => view.closeInspector(),
        },
        [
          el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
            el("use", { attrs: { href: "#i-close" } }),
          ]),
        ],
      ),
    ]),
  );

  const body = el("div", { class: "insp-body" });
  body.appendChild(
    el("h2", { class: "insp-title", text: task.title || t("board.detail.titleFallback") }),
  );
  body.appendChild(
    el("div", { class: "insp-statusline" }, [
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
          [
            shortID(task.preferredDeviceId || task.preferred_device_id, 14),
            shortID(task.worktreeId || task.worktree_id, 12),
          ]
            .filter(Boolean)
            .join(" · ") || t("board.descriptionFallback"),
      }),
      el("span", { class: "ctx-spacer" }),
      el("span", { class: "set-note", text: relativeTime(task.updatedAt || task.updated_at) }),
    ]),
  );

  body.appendChild(
    el("div", { class: "insp-meta" }, [
      metaItem(t("insp.column"), column?.name || t("board.detail.columnFallback"), true),
      metaItem(t("insp.priority"), priority, true),
      metaItem(t("board.meta.worktree"), shortID(task.worktreeId || task.worktree_id, 14), true),
      metaItem(t("insp.updated"), formatTime(task.updatedAt || task.updated_at), true),
    ]),
  );

  if (task.description) {
    body.appendChild(
      el("section", { class: "insp-section" }, [
        el("div", { class: "section-head" }, [el("h3", { text: t("insp.about") })]),
        el("pre", { class: "task-description", text: task.description }),
      ]),
    );
  }

  if (activeSessionId) {
    body.appendChild(
      el("section", { class: "insp-section" }, [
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
      ]),
    );
  }

  const activity = el("section", { class: "insp-section" }, [
    el("div", { class: "section-head" }, [
      el("h3", { text: t("board.activity"), attrs: { "data-testid": "task-activity" } }),
    ]),
  ]);
  if (view.eventsLoading) {
    activity.appendChild(el("p", { class: "muted small", text: t("board.activity.loading") }));
  } else if (view.eventsError) {
    activity.appendChild(
      el("p", { class: "muted small", text: describeError(view.eventsError) }),
    );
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
  body.appendChild(activity);
  container.appendChild(body);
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

function metaItem(label, value, mono = false) {
  return el("div", {}, [
    el("div", { class: "meta-label", text: label }),
    el("div", { class: "meta-value" + (mono ? " mono" : ""), text: value || "—" }),
  ]);
}

function prettyPayload(payload) {
  try {
    return JSON.stringify(JSON.parse(payload), null, 2);
  } catch {
    return String(payload);
  }
}
