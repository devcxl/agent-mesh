// Cross-workspace approval inbox: list, inspect redacted args, approve,
// modify-and-approve, or reject. Every mutation carries an idempotency key.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { clear, el, formatTime, isUUID, prettyJSON, relativeTime, shortID } from "./dom.js";

const LIST_PATH = "/hub.v1.ApprovalService/ListPendingApprovals";
const RESOLVE_PATH = "/hub.v1.ApprovalService/ResolveApproval";

export class InboxView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.onResolved = options.onResolved || (() => {});
    this.workspaceLabel = options.workspaceLabel || ((id) => id);

    this.refs = {
      list: document.getElementById("approvals-list"),
      count: document.getElementById("inbox-count"),
      dialog: document.getElementById("modify-dialog"),
      form: document.getElementById("modify-form"),
      tool: document.getElementById("modify-tool"),
      arguments: document.getElementById("modify-arguments"),
      note: document.getElementById("modify-note"),
      error: document.getElementById("modify-error"),
      submit: document.getElementById("modify-submit"),
      cancel: document.getElementById("modify-cancel"),
    };

    this.workspaceId = "";
    this.approvals = [];
    this.dialogApproval = null;
    this.loadSeq = 0;
    this.bind();
  }

  bind() {
    if (this.refs.form) {
      this.refs.form.addEventListener("submit", (event) => {
        event.preventDefault();
        this.submitModify();
      });
    }
    if (this.refs.cancel) {
      this.refs.cancel.addEventListener("click", () => this.closeDialog());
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
      this.render();
      if (options.pendingApprovalId) this.revealApproval(options.pendingApprovalId);
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.renderError(err);
      if (!options.silent) this.showToast(describeError(err), "error");
    }
  }

  renderLoading() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "state-card" }, [
        el("p", { class: "state-title", text: "Loading approvals…" }),
        el("p", { class: "muted", text: "Checking every workspace you can access." }),
      ]),
    );
  }

  renderError(err) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    const retry = el("button", {
      class: "button button-secondary",
      type: "button",
      text: "Retry",
      onClick: () => this.load(this.workspaceId),
    });
    this.refs.list.appendChild(
      el("div", { class: "state-card state-error" }, [
        el("p", { class: "state-title", text: "Approvals are unavailable" }),
        el("p", { class: "muted", text: describeError(err) }),
        retry,
      ]),
    );
    this.updateCount();
  }

  render() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.updateCount();

    if (this.approvals.length === 0) {
      this.refs.list.appendChild(
        el("div", { class: "state-card" }, [
          el("p", { class: "state-title", text: "Inbox clear" }),
          el("p", {
            class: "muted",
            text: this.workspaceId
              ? "No approvals are waiting in this workspace."
              : "No approvals are waiting across your workspaces.",
          }),
        ]),
      );
      return;
    }

    const fragment = document.createDocumentFragment();
    for (const approval of this.approvals) {
      fragment.appendChild(this.approvalCard(approval));
    }
    this.refs.list.appendChild(fragment);
  }

  approvalCard(approval) {
    const workspaceId = approval.workspaceId || approval.workspace_id || "";
    const args = approval.argumentsSnapshotJson ?? approval.arguments_snapshot_json ?? "";
    const card = el("article", {
      class: "approval-card",
      dataset: { approvalId: approval.id || "" },
      tabIndex: -1,
      attrs: { "aria-labelledby": `approval-title-${approval.id || "unknown"}` },
    });

    const title = el("h3", {
      id: `approval-title-${approval.id || "unknown"}`,
      text: approval.toolName || approval.tool_name || "Tool request",
    });
    const risk = approval.riskReason || approval.risk_reason || "Review required";
    card.appendChild(
      el("div", { class: "card-head" }, [
        el("div", { class: "card-title" }, [
          title,
          el("span", { class: "badge badge-warn", text: risk }),
        ]),
        el("span", { class: "badge badge-pending", text: "Pending" }),
      ]),
    );

    const expires = approval.expiresAt || approval.expires_at;
    card.appendChild(
      el("dl", { class: "meta-grid" }, [
        metaItem("Workspace", this.workspaceLabel(workspaceId) || shortID(workspaceId)),
        metaItem("Session", shortID(approval.sessionId || approval.session_id)),
        metaItem("Device", shortID(approval.requestedByDeviceId || approval.requested_by_device_id)),
        metaItem(
          "Expires",
          expires ? `${formatTime(expires)} (${relativeTime(expires)})` : "No expiry",
        ),
      ]),
    );

    const argsText = prettyJSON(args);
    card.appendChild(
      el("details", { class: "args-block", open: true }, [
        el("summary", { text: "Redacted arguments" }),
        el("pre", { class: "code", text: argsText || "{}" }),
      ]),
    );

    if (workspaceId && !isUUID(workspaceId)) {
      card.appendChild(
        el("p", { class: "inline-error", text: "This approval has an invalid workspace id." }),
      );
    }

    const approve = el("button", {
      class: "button button-primary",
      type: "button",
      text: "Approve",
      onClick: () => this.resolve(approval, "APPROVAL_DECISION_APPROVED"),
    });
    const modify = el("button", {
      class: "button button-secondary",
      type: "button",
      text: "Modify & approve",
      onClick: () => this.openDialog(approval),
    });
    const reject = el("button", {
      class: "button button-danger",
      type: "button",
      text: "Reject",
      onClick: () => this.resolve(approval, "APPROVAL_DECISION_REJECTED"),
    });
    for (const button of [approve, modify, reject]) {
      button.dataset.action = "resolve";
    }

    card.appendChild(el("div", { class: "card-actions" }, [approve, modify, reject]));
    return card;
  }

  revealApproval(approvalId) {
    if (!this.refs.list) return;
    const cards = this.refs.list.querySelectorAll(".approval-card");
    for (const card of cards) {
      if (card.dataset.approvalId !== approvalId) continue;
      card.classList.add("is-target");
      card.scrollIntoView({ block: "center", behavior: "smooth" });
      card.focus({ preventScroll: true });
      return;
    }
  }

  async resolve(approval, decision, modifiedJson = "", note = "") {
    const card = this.refs.list?.querySelector(
      `[data-approval-id="${cssEscape(approval.id || "")}"]`,
    );
    const workspaceId = approval.workspaceId || approval.workspace_id || "";
    if (!workspaceId) {
      this.showToast("Cannot resolve approval without a workspace id.", "error");
      return false;
    }

    this.setBusy(card, true);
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
      this.render();
      this.showToast(decision === "APPROVAL_DECISION_REJECTED" ? "Approval rejected." : "Approval resolved.");
      this.onResolved(approval);
      this.load(this.workspaceId, { silent: true });
      return true;
    } catch (err) {
      this.showToast(describeError(err), "error");
      this.setBusy(card, false);
      return false;
    }
  }

  setBusy(card, busy) {
    if (!card) return;
    card.classList.toggle("is-busy", busy);
    for (const button of card.querySelectorAll("button")) {
      button.disabled = busy;
    }
  }

  openDialog(approval) {
    if (!this.refs.dialog || !this.refs.form) return;
    this.dialogApproval = approval;
    if (this.refs.tool) {
      this.refs.tool.textContent = approval.toolName || approval.tool_name || "Tool request";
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
      this.refs.submit.textContent = "Apply changes";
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
        throw new Error("Arguments must be a JSON object.");
      }
    } catch (err) {
      this.setDialogError(`Invalid JSON: ${err.message}`);
      return;
    }

    this.setDialogError("");
    if (this.refs.submit) {
      this.refs.submit.disabled = true;
      this.refs.submit.textContent = "Applying…";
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
      this.refs.submit.textContent = "Apply changes";
    }
  }

  updateCount() {
    if (this.refs.count) this.refs.count.textContent = String(this.approvals.length);
  }

  reset() {
    this.approvals = [];
    this.workspaceId = "";
    this.loadSeq += 1;
    this.updateCount();
    if (this.refs.list) clear(this.refs.list);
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
  return el("div", { class: "meta-item" }, [
    el("dt", { text: label }),
    el("dd", { text: value || "—" }),
  ]);
}

function cssEscape(value) {
  if (window.CSS && typeof window.CSS.escape === "function") return window.CSS.escape(value);
  return String(value).replace(/["\\]/g, "\\$&");
}
