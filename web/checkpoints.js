// Session checkpoint panel for the shared inspector: list real checkpoints,
// restore a conversation branch with confirmation, and create a manual
// checkpoint at the transcript's current head.
//
// Worktree file restore is out of scope for the web client; the copy says so.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { mountDialog } from "./dialog-kit.js";
import { clear, el, formatTime, shortID } from "./dom.js";
import { t } from "./i18n/index.js";

const LIST_CHECKPOINTS = "/hub.v1.CheckpointService/ListCheckpoints";
const RESTORE_CHECKPOINT = "/hub.v1.CheckpointService/RestoreCheckpoint";
const CREATE_CHECKPOINT = "/hub.v1.CheckpointService/CreateCheckpoint";
const PAGE_SIZE = 50;

export class CheckpointPanel {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.getWorkspaceId = options.getWorkspaceId || (() => "");
    this.getHeadMessageId = options.getHeadMessageId || (() => "");
    this.onRestored = options.onRestored || (() => {});
    this.sectionEl = null;
    this.sessionId = "";
    this.session = null;
    this.checkpoints = [];
    this.state = "loading";
    this.error = "";
    this.seq = 0;
  }

  section(session) {
    this.sessionId = session.id;
    this.session = session;
    this.checkpoints = [];
    this.state = "loading";

    const section = el("section", { class: "insp-section checkpoints" }, [
      el("div", { class: "section-head" }, [
        el("h3", { text: t("checkpoints.title") }),
        el("span", {
          class: "section-link mono",
          text: "",
          attrs: { "data-testid": "checkpoints-count" },
        }),
      ]),
      el("p", { class: "insp-desc muted", text: t("checkpoints.desc") }),
      el("form", {
        class: "checkpoint-form",
        onSubmit: (event) => {
          event.preventDefault();
          this.create();
        },
      }, [
        el("label", { class: "sr-only", text: t("checkpoints.label"), attrs: { for: "checkpoint-label" } }),
        el("input", {
          class: "input",
          type: "text",
          id: "checkpoint-label",
          maxlength: "128",
          autocomplete: "off",
          placeholder: t("checkpoints.labelPlaceholder"),
          attrs: { "data-testid": "checkpoint-label", "aria-label": t("checkpoints.label") },
        }),
        el("button", {
          class: "btn btn--sm btn--primary",
          type: "submit",
          text: t("checkpoints.create"),
          attrs: { "data-testid": "checkpoint-create" },
        }),
      ]),
      el("div", {
        class: "checkpoint-list",
        attrs: { "data-testid": "checkpoints-list", "aria-live": "polite" },
      }),
      el("p", { class: "insp-desc muted checkpoints-note", text: t("checkpoints.worktreeNote") }),
    ]);
    this.sectionEl = section;
    this.load().catch(() => {});
    return section;
  }

  close() {
    this.sessionId = "";
    this.session = null;
    this.sectionEl = null;
    this.seq += 1;
  }

  async load() {
    const sessionId = this.sessionId;
    if (!sessionId) return;
    const seq = (this.seq += 1);
    this.render("loading");
    try {
      const response = await rpc(
        LIST_CHECKPOINTS,
        {
          workspaceId: this.getWorkspaceId(),
          sessionId,
          pageSize: PAGE_SIZE,
          includeSafetySnapshots: true,
        },
        { workspaceId: this.getWorkspaceId() },
      );
      if (seq !== this.seq || this.sessionId !== sessionId) return;
      this.checkpoints = Array.isArray(response.checkpoints) ? response.checkpoints : [];
      this.state = "ready";
      this.render();
    } catch (err) {
      if (seq !== this.seq || this.sessionId !== sessionId) return;
      this.state = "error";
      this.error = describeError(err);
      this.render();
    }
  }

  render(loadingState) {
    const list = this.sectionEl?.querySelector('[data-testid="checkpoints-list"]');
    const count = this.sectionEl?.querySelector('[data-testid="checkpoints-count"]');
    if (!list) return;
    if (loadingState === "loading") {
      clear(list);
      list.appendChild(el("p", { class: "insp-desc muted", text: t("checkpoints.loading") }));
      if (count) count.textContent = "";
      return;
    }
    clear(list);
    if (this.state === "error") {
      list.appendChild(
        el("div", { class: "checkpoint-empty", attrs: { "data-testid": "checkpoints-error" } }, [
          el("p", { class: "insp-desc muted", text: this.error || t("checkpoints.error") }),
          el("button", {
            class: "btn btn--sm",
            type: "button",
            text: t("common.retry"),
            attrs: { "data-testid": "checkpoints-retry" },
            onClick: () => this.load(),
          }),
        ]),
      );
      if (count) count.textContent = "";
      return;
    }
    if (this.checkpoints.length === 0) {
      list.appendChild(
        el("p", {
          class: "insp-desc muted",
          text: t("checkpoints.empty"),
          attrs: { "data-testid": "checkpoints-empty" },
        }),
      );
      if (count) count.textContent = "0";
      return;
    }
    if (count) count.textContent = String(this.checkpoints.length);
    const fragment = document.createDocumentFragment();
    for (const checkpoint of this.checkpoints) fragment.appendChild(this.row(checkpoint));
    list.appendChild(fragment);
  }

  row(checkpoint) {
    const id = String(checkpoint.id || "");
    const label = checkpoint.label || t("checkpoints.fallback", { id: shortID(id, 6) });
    const message = checkpoint.messageId || checkpoint.message_id || "";
    const branch = checkpoint.gitBranchName || checkpoint.git_branch_name || "";
    const created = checkpoint.createdAt || checkpoint.created_at;
    const safety = Boolean(checkpoint.isSafetySnapshot ?? checkpoint.is_safety_snapshot);

    const row = el("div", {
      class: "checkpoint-row",
      dataset: { checkpointId: id },
      attrs: { "data-testid": "checkpoint-row" },
    });
    row.appendChild(
      el("div", { class: "checkpoint-main" }, [
        el("div", {
          class: "checkpoint-label",
          text: label,
          attrs: { "data-testid": "checkpoint-row-label" },
        }),
        el("div", { class: "checkpoint-meta mono" }, [
          el("span", { text: "#" + shortID(message, 8) }),
          el("span", { text: "·" }),
          el("span", { text: branch || t("checkpoints.noBranch") }),
          el("span", { text: "·" }),
          el("span", { text: formatTime(created) }),
        ]),
      ]),
    );

    if (safety) {
      row.appendChild(
        el("span", {
          class: "chip chip--warn",
          text: t("checkpoints.safety"),
          attrs: { "data-testid": "checkpoint-safety" },
        }),
      );
    }
    row.appendChild(
      el("button", {
        class: "btn btn--sm btn--ghost",
        type: "button",
        text: t("checkpoints.restore"),
        attrs: {
          "data-testid": "checkpoint-restore",
          "aria-label": t("checkpoints.restoreAria", { name: label }),
        },
        onClick: () => this.confirmRestore(checkpoint),
      }),
    );
    return row;
  }

  confirmRestore(checkpoint) {
    const sessionId = this.sessionId;
    const label = checkpoint.label || t("checkpoints.fallback", { id: shortID(checkpoint.id, 6) });
    const { dialog, close } = mountDialog("checkpoint-restore-dialog");
    dialog.appendChild(
      el("div", { class: "dialog-head" }, [
        el("h2", { text: t("checkpoints.restoreTitle"), attrs: { tabindex: "-1" } }),
        el("button", {
          class: "icon-btn",
          type: "button",
          attrs: { "data-testid": "checkpoint-restore-cancel-x", "aria-label": t("common.close") },
          onClick: () => close(),
        }, [
          el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
            el("use", { attrs: { href: "#i-close" } }),
          ]),
        ]),
      ]),
    );
    dialog.appendChild(
      el("div", { class: "dialog-body" }, [
        el("p", { class: "state-desc", text: t("checkpoints.restoreBody", { name: label }) }),
        el("p", { class: "state-desc muted", text: t("checkpoints.worktreeNote") }),
      ]),
    );
    dialog.appendChild(
      el("div", { class: "dialog-foot" }, [
        el("span", { class: "spacer" }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("common.cancel"),
          attrs: { "data-testid": "checkpoint-restore-cancel" },
          onClick: () => close(),
        }),
        el("button", {
          class: "btn btn--primary",
          type: "button",
          text: t("checkpoints.restoreConfirm"),
          attrs: { "data-testid": "checkpoint-restore-confirm" },
          onClick: async (event) => {
            event.currentTarget.disabled = true;
            try {
              const restored = await rpc(
                RESTORE_CHECKPOINT,
                {
                  workspaceId: this.getWorkspaceId(),
                  sessionId,
                  checkpointId: checkpoint.id,
                  createSafetySnapshot: true,
                  idempotencyKey: newIdempotencyKey(),
                },
                { workspaceId: this.getWorkspaceId() },
              );
              close();
              this.showToast(t("checkpoints.restored"), "success");
              this.onRestored({
                sessionId,
                session: this.session,
                headMessageId:
                  restored?.newHeadMessageId || restored?.new_head_message_id || "",
              });
              await this.load();
            } catch (err) {
              event.currentTarget.disabled = false;
              this.showToast(describeError(err), "error");
            }
          },
        }),
      ]),
    );
    if (typeof dialog.showModal === "function") dialog.showModal();
    else dialog.setAttribute("open", "");
    dialog.querySelector("h2")?.focus();
  }

  async create() {
    const messageId = this.getHeadMessageId();
    if (!messageId) {
      this.showToast(t("checkpoints.noHead"), "warn");
      return;
    }
    const input = this.sectionEl?.querySelector('[data-testid="checkpoint-label"]');
    const button = this.sectionEl?.querySelector('[data-testid="checkpoint-create"]');
    const label = String(input?.value || "").trim() || t("checkpoints.defaultLabel");
    if (button) button.disabled = true;
    try {
      await rpc(
        CREATE_CHECKPOINT,
        {
          workspaceId: this.getWorkspaceId(),
          sessionId: this.sessionId,
          messageId,
          label,
          idempotencyKey: newIdempotencyKey(),
        },
        { workspaceId: this.getWorkspaceId() },
      );
      if (input) input.value = "";
      this.showToast(t("checkpoints.created"));
      await this.load();
    } catch (err) {
      this.showToast(describeError(err), "error");
    } finally {
      if (button) button.disabled = false;
    }
  }
}
