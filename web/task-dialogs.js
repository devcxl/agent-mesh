// Task dialogs: create, run, and the WIP override confirmation. Built on the
// native <dialog> element so focus trapping, Escape, and the top layer come from
// the platform rather than a hand-rolled modal.

import { describeError } from "./api.js";
import { dialogHead, field, mountDialog, openDialog } from "./dialog-kit.js";
import { colorDot, el, humanizeEnum, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import { createTask, startTaskSession } from "./task-actions.js";
import { comparePosition } from "./task-api.js";

const PRIORITIES = ["P0", "P1", "P2", "P3"];

export class TaskDialogs {
  constructor({ view, showToast }) {
    this.view = view;
    this.showToast = showToast || (() => {});
  }

  openCreate(options = {}) {
    const columns = [...(options.columns || this.view.columns)].sort(comparePosition);
    const tags = (options.tags || this.view.tags || []).filter((tag) => !tag.isArchived);
    const defaultColumnId =
      options.defaultColumnId ||
      this.view.tasks.find((task) => task.id === this.view.selectedTaskId)?.columnId ||
      columns.find((column) => String(column.category).includes("BACKLOG"))?.id ||
      columns[0]?.id ||
      "";

    const { dialog, close } = mountDialog("create-task-dialog");
    const form = el("form", {
      class: "dialog-form",
      attrs: { novalidate: "", "data-testid": "create-task-form" },
    });
    form.appendChild(
      dialogHead(t("board.create.title"), "create-task-close", close),
    );

    const body = el("div", { class: "dialog-body" });
    if (columns.length === 0) {
      body.appendChild(el("p", { class: "inline-error", text: t("board.create.noColumns") }));
    }

    const columnSelect = el("select", {
      class: "input",
      id: "create-task-column",
      attrs: { "data-testid": "create-task-column" },
    });
    for (const column of columns) {
      columnSelect.appendChild(
        el("option", { value: column.id, text: column.name || humanizeEnum(column.category) }),
      );
    }
    if (defaultColumnId) columnSelect.value = defaultColumnId;
    body.appendChild(field(t("board.create.column"), columnSelect));

    const titleInput = el("input", {
      class: "input",
      id: "create-task-title",
      type: "text",
      maxlength: "255",
      autocomplete: "off",
      attrs: { "data-testid": "create-task-title" },
    });
    body.appendChild(field(t("board.create.name"), titleInput));

    const description = el("textarea", {
      class: "textarea",
      id: "create-task-description",
      rows: "3",
      attrs: { "data-testid": "create-task-description" },
    });
    body.appendChild(field(t("board.create.description"), description));

    const priority = el("select", {
      class: "input",
      id: "create-task-priority",
      attrs: { "data-testid": "create-task-priority" },
    });
    priority.appendChild(el("option", { value: "", text: t("board.priority.default") }));
    for (const value of PRIORITIES) {
      priority.appendChild(el("option", { value, text: value }));
    }
    body.appendChild(field(t("board.create.priority"), priority));

    const checklist = el("div", {
      class: "tag-checklist",
      attrs: { "data-testid": "create-task-tags" },
    });
    if (tags.length === 0) {
      checklist.appendChild(el("p", { class: "muted small", text: t("insp.tags.empty") }));
    }
    for (const tag of tags) {
      const input = el("input", { type: "checkbox", value: tag.id });
      input.dataset.tagId = tag.id;
      input.dataset.testid = "create-task-tag";
      checklist.appendChild(
        el("label", { class: "tag-check" }, [
          input,
          colorDot(tag.color),
          el("span", { text: tag.name }),
        ]),
      );
    }
    body.appendChild(field(t("board.create.tags"), checklist));

    const error = el("p", {
      class: "inline-error",
      role: "alert",
      attrs: { "data-testid": "create-task-error", hidden: "" },
    });
    body.appendChild(error);
    form.appendChild(body);

    const submit = el("button", {
      class: "btn btn--primary",
      type: "submit",
      text: t("board.create.submit"),
      attrs: { "data-testid": "create-task-submit" },
    });
    form.appendChild(
      el("div", { class: "dialog-foot" }, [
        el("span", { class: "spacer" }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("common.cancel"),
          attrs: { "data-testid": "create-task-cancel" },
          onClick: close,
        }),
        submit,
      ]),
    );

    form.addEventListener("submit", async (event) => {
      event.preventDefault();
      error.hidden = true;
      const title = titleInput.value.trim();
      if (!title) {
        error.textContent = t("board.create.titleRequired");
        error.hidden = false;
        titleInput.focus();
        return;
      }
      const tagIds = [...checklist.querySelectorAll("input:checked")].map(
        (input) => input.dataset.tagId,
      );
      submit.disabled = true;
      try {
        await createTask(this.view, {
          columnId: columnSelect.value,
          title,
          description: description.value,
          priority: priority.value,
          tagIds,
        });
        this.showToast(t("board.create.success"));
        close();
      } catch (err) {
        error.textContent = describeError(err);
        error.hidden = false;
      } finally {
        submit.disabled = false;
      }
    });

    dialog.appendChild(form);
    openDialog(dialog, titleInput);
  }

  openRun(task) {
    const graph = this.view.inspectorState.graph;
    // protojson omits false booleans, so a present graph without startAllowed
    // means the Hub reported the task as blocked.
    const blocked = Boolean(graph && graph.startAllowed !== true);
    const overrideToken = graph?.overrideToken || "";
    const unfinished = graph?.unfinishedDependencies || [];

    const { dialog, close } = mountDialog("run-task-dialog");
    const form = el("form", {
      class: "dialog-form",
      attrs: { novalidate: "", "data-testid": "run-task-form" },
    });
    form.appendChild(dialogHead(t("insp.run.title"), "run-task-close", close));

    const body = el("div", { class: "dialog-body" });
    body.appendChild(
      el("p", { class: "muted small", text: task.title || t("board.detail.titleFallback") }),
    );

    const budget = el("input", {
      class: "input mono",
      id: "run-task-budget",
      type: "text",
      inputmode: "decimal",
      value: "5.000000",
      attrs: { "data-testid": "run-task-budget" },
    });
    body.appendChild(field(t("insp.run.budget"), budget));

    let overrideToggle = null;
    if (blocked) {
      overrideToggle = el("input", { type: "checkbox" });
      overrideToggle.dataset.testid = "run-task-override";
      body.appendChild(
        el("label", { class: "tag-check run-override" }, [
          overrideToggle,
          el("span", {
            text: tn("insp.run.override", unfinished.length),
          }),
        ]),
      );
      if (unfinished.length > 0) {
        body.appendChild(
          el("p", {
            class: "muted small",
            text: unfinished
              .map((dep) => dep.title || dep.taskId)
              .filter(Boolean)
              .join(" · "),
          }),
        );
      }
    }

    const result = el("div", {
      class: "run-result",
      attrs: { "data-testid": "run-task-result", hidden: "" },
    });
    body.appendChild(result);
    const error = el("p", {
      class: "inline-error",
      role: "alert",
      attrs: { "data-testid": "run-task-error", hidden: "" },
    });
    body.appendChild(error);
    form.appendChild(body);

    const submit = el("button", {
      class: "btn btn--primary",
      type: "submit",
      text: t("insp.run.submit"),
      attrs: { "data-testid": "run-task-submit" },
    });
    form.appendChild(
      el("div", { class: "dialog-foot" }, [
        el("span", { class: "spacer" }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("common.cancel"),
          attrs: { "data-testid": "run-task-cancel" },
          onClick: close,
        }),
        submit,
      ]),
    );

    form.addEventListener("submit", async (event) => {
      event.preventDefault();
      error.hidden = true;
      result.hidden = true;
      if (blocked && overrideToggle && !overrideToggle.checked) {
        error.textContent = t("insp.run.blocked");
        error.hidden = false;
        overrideToggle.focus();
        return;
      }
      submit.disabled = true;
      try {
        const response = await startTaskSession(this.view, task, {
          maxBudgetUsd: budget.value.trim() || "5.000000",
          dependencyOverride: Boolean(blocked && overrideToggle?.checked),
          dependencyOverrideToken: overrideToken,
        });
        const existingSessionId =
          response.existingSessionId || response.existing_session_id || "";
        const queuedSessionId =
          response.queuedSessionId ||
          response.queued_session_id ||
          (response.queued ? response.sessionId : "") ||
          "";
        const reused = Boolean(response.reused || existingSessionId);
        const queued = Boolean(response.queued);
        const sessionId = response.sessionId || queuedSessionId || existingSessionId || "";
        result.replaceChildren();
        result.hidden = false;
        if (reused) {
          result.dataset.state = "reused";
          result.appendChild(
            el("p", {
              attrs: { "data-testid": "run-task-notice", "data-state": "reused" },
              text: t("insp.run.reused"),
            }),
          );
          if (existingSessionId) {
            result.appendChild(
              el("p", {
                class: "muted small mono",
                attrs: { "data-testid": "run-task-existing-session" },
                text: t("insp.run.reusedSession", { id: shortID(existingSessionId, 8) }),
              }),
            );
          }
          result.appendChild(
            el("button", {
              class: "btn btn--sm",
              type: "button",
              text: t("insp.run.openExisting"),
              attrs: { "data-testid": "run-task-open-existing-session" },
              onClick: () => {
                close();
                if (existingSessionId) {
                  this.view.onOpenSession(existingSessionId, this.view.workspaceId);
                }
              },
            }),
          );
          this.showToast(t("insp.run.reusedToast"));
          // Open the existing session once; the notice stays visible in the
          // dialog so the user can read what happened before dismissing it.
          if (existingSessionId) {
            this.view.onOpenSession(existingSessionId, this.view.workspaceId);
          }
        } else if (queued) {
          result.dataset.state = "queued";
          result.appendChild(
            el("p", {
              attrs: { "data-testid": "run-task-notice", "data-state": "queued" },
              text: t("insp.run.queued"),
            }),
          );
          result.appendChild(
            el("p", {
              class: "muted small mono",
              attrs: { "data-testid": "run-task-queue-reason" },
              text: response.queueReason
                ? t("insp.run.queuedReason", { reason: response.queueReason })
                : t("insp.run.queuedReasonUnknown"),
            }),
          );
          if (queuedSessionId) {
            result.appendChild(
              el("button", {
                class: "btn btn--sm",
                type: "button",
                text: t("insp.run.openQueuedSession"),
                attrs: { "data-testid": "run-task-open-queued-session" },
                onClick: () => {
                  close();
                  this.view.onOpenSession(queuedSessionId, this.view.workspaceId);
                },
              }),
            );
          }
          result.appendChild(
            el("button", {
              class: "btn btn--sm",
              type: "button",
              text: t("insp.run.openSessions"),
              attrs: { "data-testid": "run-task-open-sessions" },
              onClick: () => {
                close();
                this.view.onOpenSessions({ status: "QUEUED" });
              },
            }),
          );
          this.showToast(t("insp.run.queuedToast"), "warn");
        } else {
          result.dataset.state = "started";
          result.appendChild(
            el("p", {
              attrs: { "data-testid": "run-task-notice", "data-state": "started" },
              text: t("insp.run.started"),
            }),
          );
          this.showToast(t("insp.run.startedToast"));
          close();
          if (sessionId) this.view.onOpenSession(sessionId, this.view.workspaceId);
        }
      } catch (err) {
        error.textContent = describeError(err);
        error.hidden = false;
        this.showToast(describeError(err), "error");
        // The dependency view may have changed; refresh it for the next attempt.
        this.view.loadGraphFor(task.id);
      } finally {
        submit.disabled = false;
      }
    });

    dialog.appendChild(form);
    openDialog(dialog, budget);
    budget.select();
  }

  closeAll() {
    for (const dialog of document.querySelectorAll("dialog.board-dialog")) {
      if (dialog.open) dialog.close();
      else dialog.remove();
    }
  }

  confirmWip({ columnName, limit }) {
    return new Promise((resolve) => {
      const { dialog, close } = mountDialog("wip-dialog");
      let settled = false;
      const finish = (value) => {
        if (settled) return;
        settled = true;
        resolve(value);
        close();
      };

      const form = el("form", { class: "dialog-form" });
      form.appendChild(dialogHead(t("wip.title"), "wip-close", () => finish(false)));
      form.appendChild(
        el("div", { class: "dialog-body" }, [
          el("p", {
            text: t("wip.body", { column: columnName || "", limit: limit ?? "—" }),
          }),
        ]),
      );
      form.appendChild(
        el("div", { class: "dialog-foot" }, [
          el("span", { class: "spacer" }),
          el("button", {
            class: "btn",
            type: "button",
            text: t("wip.cancel"),
            attrs: { "data-testid": "wip-cancel" },
            onClick: () => finish(false),
          }),
          el("button", {
            class: "btn btn--primary",
            type: "submit",
            text: t("wip.confirm"),
            attrs: { "data-testid": "wip-confirm" },
          }),
        ]),
      );
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        finish(true);
      });
      dialog.addEventListener("close", () => {
        if (!settled) {
          settled = true;
          resolve(false);
        }
      });
      dialog.appendChild(form);
      openDialog(dialog, dialog.querySelector('[data-testid="wip-cancel"]'));
    });
  }
}


