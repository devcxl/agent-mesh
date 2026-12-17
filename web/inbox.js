// Cross-workspace approval inbox in the flight-console layout: a dense list on
// the left, the selected request and its actions on the right. Every mutation
// carries a fresh idempotency key; the Hub stays authoritative.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { clear, el, formatTime, isUUID, prettyJSON, relativeTime, shortID } from "./dom.js";
import { t } from "./i18n/index.js";

const LIST_PATH = "/hub.v1.ApprovalService/ListPendingApprovals";
const RESOLVE_PATH = "/hub.v1.ApprovalService/ResolveApproval";

export class InboxView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onResolved = options.onResolved || (() => {});
    this.onCount = options.onCount || (() => {});
    this.onOpenSession = options.onOpenSession || (() => {});
    this.workspaceLabel = options.workspaceLabel || ((id) => id);

    this.refs = {
      list: document.getElementById("approvals-list"),
      rows: document.getElementById("approvals-rows"),
      detail: document.getElementById("approval-detail"),
      waiting: document.getElementById("approvals-waiting"),
      count: document.getElementById("inbox-count"),
      mobileCount: document.getElementById("bn-inbox-count"),
      dialog: document.getElementById("modify-dialog"),
      form: document.getElementById("modify-form"),
      tool: document.getElementById("modify-tool"),
      arguments: document.getElementById("modify-arguments"),
      note: document.getElementById("modify-note"),
      error: document.getElementById("modify-error"),
      submit: document.getElementById("modify-submit"),
      cancel: document.getElementById("modify-cancel"),
      closeX: document.querySelector('[data-testid="modify-close-x"]'),
    };

    this.workspaceId = "";
    this.approvals = [];
    this.selectedId = "";
    this.dialogApproval = null;
    this.loadSeq = 0;
    this.bind();
  }

  bind() {
    this.refs.form?.addEventListener("submit", (event) => {
      event.preventDefault();
      this.submitModify();
    });
    this.refs.cancel?.addEventListener("click", () => this.closeDialog());
    this.refs.closeX?.addEventListener("click", () => this.closeDialog());
    this.refs.dialog?.addEventListener("click", (event) => {
      if (event.target === this.refs.dialog) this.closeDialog();
    });
  }

  refresh() {
    this.render();
    if (this.refs.submit && !this.refs.submit.disabled) {
      this.refs.submit.textContent = t("approval.modify.apply");
    }
  }

  async load(workspaceId, options = {}) {
    this.workspaceId = workspaceId || "";
    const seq = ++this.loadSeq;
    if (!options.silent) this.renderLoading();

    try {
      const approvals = await fetchPending(this.workspaceId);
      if (seq !== this.loadSeq) return;
      this.approvals = approvals;
      if (options.pendingApprovalId) this.selectedId = options.pendingApprovalId;
      if (!this.approvals.some((item) => item.id === this.selectedId)) {
        this.selectedId = this.approvals[0]?.id || "";
      }
      this.render();
      if (options.pendingApprovalId) this.revealApproval(options.pendingApprovalId);
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.renderError(err);
      if (!options.silent) this.showToast(describeError(err), "error");
    }
  }

  renderLoading() {
    clear(this.refs.rows);
    this.updateCounts(0);
    this.refs.rows?.appendChild(
      el("div", { class: "session-empty", attrs: { "data-testid": "inbox-loading" } }, [
        el("p", { class: "state-title", text: t("inbox.loading.title") }),
        el("p", { class: "state-desc", text: t("inbox.loading.body") }),
      ]),
    );
    clear(this.refs.detail);
  }

  renderError(err) {
    clear(this.refs.rows);
    this.updateCounts(0);
    this.refs.rows?.appendChild(
      el("div", { class: "sessions-error", attrs: { "data-testid": "inbox-error" } }, [
        el("p", { class: "state-title", text: t("inbox.error.title") }),
        el("p", { class: "state-desc", text: describeError(err) }),
        el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("common.retry"),
          onClick: () => this.load(this.workspaceId),
        }),
      ]),
    );
    clear(this.refs.detail);
  }

  render() {
    if (!this.refs.rows || !this.refs.detail) return;
    clear(this.refs.rows);
    clear(this.refs.detail);
    this.updateCounts(this.approvals.length);

    if (this.approvals.length === 0) {
      this.refs.rows.appendChild(
        el("div", { class: "session-empty", attrs: { "data-testid": "inbox-empty-rows" } }, [
          el("p", { class: "state-title", text: t("inbox.empty.title") }),
        ]),
      );
      this.refs.detail.appendChild(this.emptyState());
      return;
    }

    const fragment = document.createDocumentFragment();
    for (const approval of this.approvals) fragment.appendChild(this.row(approval));
    this.refs.rows.appendChild(fragment);

    const selected =
      this.approvals.find((item) => item.id === this.selectedId) || this.approvals[0];
    this.selectedId = selected?.id || "";
    this.refs.detail.appendChild(this.detail(selected));
  }

  emptyState() {
    return el("div", { class: "approval-empty", attrs: { "data-testid": "inbox-empty" } }, [
      el("div", { class: "state" }, [
        el("span", { class: "state-mark", attrs: { "aria-hidden": "true" } }, [
          el("svg", { width: 16, height: 16, attrs: { "aria-hidden": "true" } }, [
            el("use", { attrs: { href: "#i-inbox" } }),
          ]),
        ]),
        el("p", { class: "state-title", text: t("inbox.empty.title") }),
        el("p", {
          class: "state-desc",
          text: this.workspaceId ? t("inbox.empty.workspace") : t("inbox.empty.all"),
        }),
      ]),
    ]);
  }

  row(approval) {
    const active = approval.id === this.selectedId;
    const risk = approval.riskReason || approval.risk_reason || t("inbox.card.riskFallback");
    const button = el("button", {
      class: "approval-row" + (active ? " is-active" : ""),
      type: "button",
      dataset: { approvalId: approval.id || "" },
      attrs: { "data-testid": "approval-row", "aria-current": active ? "true" : "false" },
      onClick: () => {
        this.selectedId = approval.id;
        this.render();
        this.revealApproval(approval.id);
      },
    });
    button.appendChild(
      el("span", { class: "ar-top" }, [
        el("span", { class: "dot is-waiting is-live", attrs: { "aria-hidden": "true" } }),
        el("span", {
          class: "ar-tool",
          text: approval.toolName || approval.tool_name || t("inbox.card.toolFallback"),
        }),
      ]),
    );
    button.appendChild(el("span", { class: "ar-title", text: risk }));
    const workspaceId = approval.workspaceId || approval.workspace_id || "";
    const created = approval.createdAt || approval.created_at;
    button.appendChild(
      el("span", { class: "ar-meta" }, [
        el("span", { text: this.workspaceLabel(workspaceId) || shortID(workspaceId) }),
        el("span", { text: "/" }),
        el("span", { text: "#" + shortID(approval.sessionId || approval.session_id, 8) }),
        el("span", { text: "/" }),
        el("span", { text: created ? relativeTime(created) : t("time.justNow") }),
      ]),
    );
    return button;
  }

  detail(approval) {
    const workspaceId = approval.workspaceId || approval.workspace_id || "";
    const sessionId = approval.sessionId || approval.session_id || "";
    const deviceId = approval.requestedByDeviceId || approval.requested_by_device_id || "";
    const args = approval.argumentsSnapshotJson ?? approval.arguments_snapshot_json ?? "";
    const risk = approval.riskReason || approval.risk_reason || t("inbox.card.riskFallback");
    const expires = approval.expiresAt || approval.expires_at;
    const card = el("article", {
      class: "ad-body approval-detail-card",
      attrs: {
        "data-testid": "approval-card",
        "data-approval-id": approval.id || "",
        "aria-labelledby": `approval-title-${approval.id || "unknown"}`,
      },
    });

    card.appendChild(
      el("div", { class: "ad-kicker" }, [
        el("span", {
          class: "chip chip--warn",
          text: t("approval.status.pending"),
          attrs: { "data-testid": "approval-status", "data-status": "pending" },
        }),
        el("span", { class: "ctx-spacer" }),
        el("span", {
          class: "set-note",
          text: expires ? formatTime(expires) : t("inbox.meta.noExpiry"),
        }),
      ]),
    );

    card.appendChild(
      el("h2", {
        id: `approval-title-${approval.id || "unknown"}`,
        class: "ad-title",
        text: approval.toolName || approval.tool_name || t("inbox.card.toolFallback"),
      }),
    );
    card.appendChild(
      el("p", {
        class: "ad-sub",
        text: `${this.workspaceLabel(workspaceId) || shortID(workspaceId)} · #${shortID(sessionId, 8)} · ${shortID(deviceId, 12)}`,
      }),
    );

    const sessionItem = el("div", { class: "ad-meta" }, [
      el("dt", { text: t("inbox.meta.session") }),
      el("dd", {}, [
        sessionId
          ? el("button", {
              class: "btn-link mono",
              type: "button",
              text: "#" + shortID(sessionId, 8),
              onClick: () => this.onOpenSession(sessionId, workspaceId),
            })
          : el("span", { text: "—" }),
      ]),
    ]);
    card.appendChild(
      el("div", { class: "ad-grid" }, [
        metaItem(t("inbox.meta.workspace"), this.workspaceLabel(workspaceId) || shortID(workspaceId)),
        sessionItem,
        metaItem(t("inbox.meta.device"), shortID(deviceId, 14)),
      ]),
    );

    card.appendChild(
      el("div", { class: "codeblock" }, [
        el("div", { class: "codeblock-head" }, [
          el("span", { text: t("inbox.args.summary") }),
          el("span", { class: "ctx-spacer" }),
          el("button", {
            class: "btn-link",
            type: "button",
            text: t("common.copy"),
            onClick: () => this.copyArgs(args),
          }),
        ]),
        el("pre", { text: prettyJSON(args) || "{}" }),
      ]),
    );

    card.appendChild(
      el("div", { class: "ad-note" }, [
        el("svg", { width: 14, height: 14, attrs: { "aria-hidden": "true" } }, [
          el("use", { attrs: { href: "#i-alert" } }),
        ]),
        el("span", { text: risk }),
      ]),
    );

    if (workspaceId && !isUUID(workspaceId)) {
      card.appendChild(el("p", { class: "inline-error", text: t("inbox.invalidWorkspace") }));
    }

    card.appendChild(
      el("div", { class: "actionbar" }, [
        el("button", {
          class: "btn btn--primary",
          type: "button",
          text: t("inbox.button.approve"),
          attrs: { "data-testid": "approval-approve" },
          onClick: () => this.resolve(approval, "APPROVAL_DECISION_APPROVED"),
        }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("inbox.button.modify"),
          attrs: { "data-testid": "approval-modify" },
          onClick: () => this.openDialog(approval),
        }),
        el("button", {
          class: "btn btn--danger",
          type: "button",
          text: t("inbox.button.reject"),
          attrs: { "data-testid": "approval-reject" },
          onClick: () => this.resolve(approval, "APPROVAL_DECISION_REJECTED"),
        }),
        el("span", { class: "hint", text: t("inbox.lede") }),
      ]),
    );
    return card;
  }

  async copyArgs(args) {
    const text = prettyJSON(args);
    try {
      await navigator.clipboard.writeText(text);
      this.showToast(t("toast.copied"));
    } catch (err) {
      this.showToast(describeError(err) || t("error.clipboard"), "error");
    }
  }

  revealApproval(approvalId) {
    const rows = this.refs.rows?.querySelectorAll(".approval-row") || [];
    for (const row of rows) {
      if (row.dataset.approvalId !== approvalId) continue;
      row.classList.add("is-target");
      row.scrollIntoView({ block: "nearest", behavior: "smooth" });
      return;
    }
  }

  async resolve(approval, decision, modifiedJson = "", note = "") {
    const workspaceId = approval.workspaceId || approval.workspace_id || "";
    if (!workspaceId) {
      this.showToast(t("inbox.toast.noWorkspace"), "error");
      return false;
    }
    this.setBusy(true);
    try {
      await rpc(
        RESOLVE_PATH,
        {
          workspaceId,
          approvalId: approval.id,
          decision,
          modifiedArgumentsJson: modifiedJson,
          decisionNote: note,
          idempotencyKey: newIdempotencyKey(),
        },
        { workspaceId },
      );
      this.approvals = this.approvals.filter((item) => item.id !== approval.id);
      this.selectedId = this.approvals[0]?.id || "";
      this.render();
      this.showToast(
        t(decision === "APPROVAL_DECISION_REJECTED" ? "inbox.toast.rejected" : "inbox.toast.resolved"),
      );
      this.onResolved(approval);
      this.load(this.workspaceId, { silent: true });
      return true;
    } catch (err) {
      this.showToast(describeError(err), "error");
      this.setBusy(false);
      return false;
    }
  }

  setBusy(busy) {
    for (const button of this.refs.detail?.querySelectorAll("button") || []) {
      button.disabled = busy;
    }
  }

  openDialog(approval) {
    if (!this.refs.dialog || !this.refs.form) return;
    this.dialogApproval = approval;
    if (this.refs.tool) {
      this.refs.tool.textContent =
        approval.toolName || approval.tool_name || t("inbox.card.toolFallback");
    }
    if (this.refs.arguments) {
      this.refs.arguments.value = prettyJSON(
        approval.argumentsSnapshotJson ?? approval.arguments_snapshot_json ?? "{}",
      );
    }
    if (this.refs.note) this.refs.note.value = "";
    this.setDialogError("");
    if (this.refs.submit) {
      this.refs.submit.disabled = false;
      this.refs.submit.textContent = t("approval.modify.apply");
    }
    if (typeof this.refs.dialog.showModal === "function") this.refs.dialog.showModal();
    else this.refs.dialog.setAttribute("open", "");
    this.refs.arguments?.focus();
  }

  closeDialog() {
    if (!this.refs.dialog) return;
    if (typeof this.refs.dialog.close === "function") this.refs.dialog.close();
    else this.refs.dialog.removeAttribute("open");
    this.dialogApproval = null;
  }

  setDialogError(message) {
    if (!this.refs.error) return;
    this.refs.error.textContent = message || "";
    this.refs.error.hidden = !message;
  }

  async submitModify() {
    const approval = this.dialogApproval;
    if (!approval) return;
    let parsed;
    try {
      parsed = JSON.parse(this.refs.arguments.value);
      if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
        throw new Error(t("inbox.error.argumentsObject"));
      }
    } catch (err) {
      this.setDialogError(t("inbox.error.invalidJson", { message: err.message }));
      return;
    }

    this.setDialogError("");
    if (this.refs.submit) {
      this.refs.submit.disabled = true;
      this.refs.submit.textContent = t("approval.modify.applying");
    }
    const note = (this.refs.note?.value || "").trim();
    const ok = await this.resolve(
      approval,
      "APPROVAL_DECISION_MODIFIED_APPROVED",
      JSON.stringify(parsed),
      note,
    );
    if (ok) {
      this.closeDialog();
      return;
    }
    if (this.refs.submit) {
      this.refs.submit.disabled = false;
      this.refs.submit.textContent = t("approval.modify.apply");
    }
  }

  updateCounts(count) {
    if (this.refs.count) this.refs.count.textContent = String(count);
    if (this.refs.waiting) this.refs.waiting.textContent = String(count);
    if (this.refs.mobileCount) {
      this.refs.mobileCount.textContent = String(count);
      this.refs.mobileCount.hidden = count === 0;
    }
    this.onCount(count);
  }

  reset() {
    this.approvals = [];
    this.workspaceId = "";
    this.selectedId = "";
    this.loadSeq += 1;
    this.updateCounts(0);
    clear(this.refs.rows);
    clear(this.refs.detail);
  }
}

async function fetchPending(workspaceId) {
  const all = [];
  let pageToken = "";
  for (let page = 0; page < 20; page += 1) {
    const body = { pageSize: 200 };
    if (workspaceId) body.workspaceId = workspaceId;
    if (pageToken) body.pageToken = pageToken;
    const response = await rpc(LIST_PATH, body, { workspaceId });
    const approvals = Array.isArray(response.approvals) ? response.approvals : [];
    all.push(...approvals);
    pageToken = response.nextPageToken || "";
    if (!pageToken) break;
  }
  return all;
}

function metaItem(label, value) {
  return el("div", {}, [
    el("div", { class: "meta-label", text: label }),
    el("div", { class: "meta-value mono", text: value || "—" }),
  ]);
}
