// Attachment uploader: hash -> CreateUploadURL -> signed PUT -> ConfirmUpload
// with real per-file progress. The Hub verifies the digest, so the browser and
// the stored object cannot disagree silently.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { el } from "./dom.js";
import { putObject, sha256Hex } from "./file-transfer.js";
import { t } from "./i18n/index.js";

const CREATE_UPLOAD = "/hub.v1.StorageService/CreateUploadURL";
const CONFIRM_UPLOAD = "/hub.v1.StorageService/ConfirmUpload";
const KIND_USER_UPLOAD = "ATTACHMENT_KIND_USER_UPLOAD";

export class AttachmentUploader {
  constructor(options = {}) {
    this.getWorkspaceId = options.getWorkspaceId || (() => "");
    // getSessionId scopes an upload to an interactive session (composer).
    // Workspace files leave it empty so the attachment is only workspace-owned.
    this.getSessionId = options.getSessionId || (() => "");
    this.onUploaded = options.onUploaded || null;
    this.showToast = options.showToast || (() => {});
    this.progress = options.progress || null;
    this.input = options.input || null;
    this.busy = false;
  }

  // uploadFiles uploads sequentially so progress rows stay readable, then
  // returns the number of files the Hub verified.
  async uploadFiles(files) {
    if (!files || files.length === 0) return 0;
    const workspaceId = this.getWorkspaceId();
    if (!workspaceId) {
      this.showToast(t("files.error.noWorkspace"), "warn");
      return 0;
    }
    if (this.busy) {
      this.showToast(t("files.error.busy"), "warn");
      return 0;
    }
    this.busy = true;
    if (this.input) this.input.disabled = true;
    let uploaded = 0;
    try {
      for (const file of files) {
        if (await this.uploadOne(file, workspaceId)) uploaded += 1;
      }
    } finally {
      this.busy = false;
      if (this.input) this.input.disabled = false;
    }
    return uploaded;
  }

  async uploadOne(file, workspaceId) {
    const row = this.uploadRow(file);
    const state = row.querySelector('[data-testid="files-upload-state"]');
    const bar = row.querySelector('[data-testid="files-upload-progress"]');
    const setProgress = (fraction, text) => {
      if (bar) bar.value = Math.round(fraction * 100);
      if (text !== undefined && state) state.textContent = text;
    };

    try {
      const sha256 = await sha256Hex(file);
      setProgress(0.05, t("files.upload.preparing"));
      const sessionId = String(this.getSessionId() || "");
      const body = {
        workspaceId,
        filename: file.name,
        mimeType: file.type || "application/octet-stream",
        sizeBytes: file.size,
        sha256,
        kind: KIND_USER_UPLOAD,
        idempotencyKey: newIdempotencyKey(),
      };
      if (sessionId) body.sessionId = sessionId;
      const created = await rpc(CREATE_UPLOAD, body, { workspaceId });
      if (!created.attachmentId) throw new Error("missing attachment id");
      if (!created.alreadyVerified) {
        if (!created.uploadUrl) throw new Error("missing upload url");
        await putObject(created.uploadUrl, created.uploadHeaders || {}, file, (fraction) => {
          setProgress(fraction, t("files.upload.uploading", { percent: Math.round(fraction * 100) }));
        });
        setProgress(0.95, t("files.upload.confirming"));
        await rpc(
          CONFIRM_UPLOAD,
          {
            workspaceId,
            attachmentId: created.attachmentId,
            idempotencyKey: newIdempotencyKey(),
          },
          { workspaceId },
        );
      }
      setProgress(1, t("files.upload.done"));
      row.dataset.state = "done";
      setTimeout(() => row.remove(), 3000);
      if (typeof this.onUploaded === "function") {
        this.onUploaded(file, created.attachmentId);
      }
      return created.attachmentId;
    } catch (err) {
      row.dataset.state = "error";
      if (state) state.textContent = t("files.upload.failed", { message: describeError(err) });
      return "";
    }
  }

  uploadRow(file) {
    const row = el("div", {
      class: "upload-row",
      dataset: { state: "active" },
      attrs: { "data-testid": "files-upload-row" },
    });
    row.appendChild(
      el("span", { class: "file-ico", attrs: { "aria-hidden": "true" } }, [
        el("svg", { width: 14, height: 14 }, [el("use", { attrs: { href: "#i-paperclip" } })]),
      ]),
    );
    row.appendChild(
      el("div", { class: "file-main" }, [
        el("div", {
          class: "file-name",
          text: file.name,
          attrs: { "data-testid": "files-upload-name" },
        }),
        el("div", { class: "upload-track" }, [
          el("progress", {
            class: "upload-fill",
            max: 100,
            value: 0,
            attrs: {
              "data-testid": "files-upload-progress",
              "aria-label": t("files.upload.progress"),
            },
          }),
        ]),
        el("div", {
          class: "file-meta",
          text: t("files.upload.preparing"),
          attrs: { "data-testid": "files-upload-state" },
        }),
      ]),
    );
    row.appendChild(
      el("button", {
        class: "icon-btn",
        type: "button",
        attrs: { "aria-label": t("common.close") },
        onClick: () => row.remove(),
      }, [el("svg", { width: 12, height: 12, attrs: { "aria-hidden": "true" } }, [el("use", { attrs: { href: "#i-close" } })])]),
    );
    this.progress?.prepend(row);
    return row;
  }
}
