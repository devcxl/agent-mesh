// Workspace files: real StorageService attachments over the public plane.
//
// Upload path: CreateUploadURL -> PUT the bytes to the signed URL -> ConfirmUpload.
// The bytes are hashed locally (SHA-256 hex) so the Hub verifies exactly what the
// browser sent. Signed URLs and tokens are never logged.
//
// Download path: CreateDownloadURL, then either a direct anchor download or a
// blob-backed preview dialog for images and PDFs.

import { describeError, newIdempotencyKey, rpc } from "./api.js";
import { clear, el, formatTime, isUUID, shortID } from "./dom.js";
import { confirmDeleteAttachment, previewAttachment } from "./file-dialogs.js";
import { formatBytes, isPreviewable, mimeOf, triggerDownload } from "./file-transfer.js";
import { AttachmentUploader } from "./file-upload.js";
import { formatNumber, t, tn } from "./i18n/index.js";

const CREATE_DOWNLOAD = "/hub.v1.StorageService/CreateDownloadURL";
const LIST_ATTACHMENTS = "/hub.v1.StorageService/ListAttachments";
const DELETE_ATTACHMENT = "/hub.v1.StorageService/DeleteAttachment";
const STORAGE_USAGE = "/hub.v1.StorageService/GetStorageUsage";

const PAGE_SIZE = 50;

const STATUS_KEYS = {
  UPLOAD_STATUS_PENDING: "files.status.pending",
  UPLOAD_STATUS_UPLOADED: "files.status.uploaded",
  UPLOAD_STATUS_VERIFIED: "files.status.verified",
  UPLOAD_STATUS_FAILED: "files.status.failed",
};

const FILTERS = {
  all: () => true,
  images: (attachment) => mimeOf(attachment).startsWith("image/"),
  documents: (attachment) => {
    const mime = mimeOf(attachment);
    return !mime.startsWith("image/") && !mime.startsWith("video/") && !mime.startsWith("audio/");
  },
};

export class FilesView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.getWorkspaceId = options.getWorkspaceId || (() => "");
    this.onOpenSession = options.onOpenSession || (() => {});
    this.refs = {
      list: document.getElementById("files-list"),
      usage: document.getElementById("files-usage"),
      usageBar: document.getElementById("files-usage-bar"),
      usageText: document.getElementById("files-usage-text"),
      counts: document.getElementById("files-counts"),
      filters: document.getElementById("files-filters"),
      uploadButton: document.getElementById("files-upload-btn"),
      input: document.getElementById("files-input"),
      dropzone: document.getElementById("files-dropzone"),
      progress: document.getElementById("files-progress"),
      loadMore: document.getElementById("files-load-more"),
      status: document.getElementById("files-status"),
    };

    this.workspaceId = "";
    this.attachments = [];
    this.totalCount = 0;
    this.nextPageToken = "";
    this.filter = "all";
    this.loading = false;
    this.loadSeq = 0;
    this.usage = null;
    this.uploader = new AttachmentUploader({
      getWorkspaceId: () => this.workspaceId,
      showToast: this.showToast,
      progress: this.refs.progress,
      input: this.refs.input,
    });

    this.bind();
  }

  bind() {
    for (const button of this.refs.filters?.querySelectorAll("[data-files-filter]") || []) {
      button.addEventListener("click", () => this.setFilter(button.dataset.filesFilter || "all"));
    }
    this.refs.uploadButton?.addEventListener("click", () => this.openPicker());
    this.refs.dropzone?.addEventListener("click", (event) => {
      if (event.target.closest("[data-testid='files-upload-btn']")) return;
      this.openPicker();
    });
    this.refs.dropzone?.addEventListener("keydown", (event) => {
      if (event.key !== "Enter" && event.key !== " ") return;
      event.preventDefault();
      this.openPicker();
    });
    this.refs.input?.addEventListener("change", () => {
      const files = [...(this.refs.input.files || [])];
      if (this.refs.input) this.refs.input.value = "";
      this.uploadFiles(files);
    });
    this.refs.dropzone?.addEventListener("dragover", (event) => {
      event.preventDefault();
      this.refs.dropzone.classList.add("is-dragging");
    });
    this.refs.dropzone?.addEventListener("dragleave", () => {
      this.refs.dropzone.classList.remove("is-dragging");
    });
    this.refs.dropzone?.addEventListener("drop", (event) => {
      event.preventDefault();
      this.refs.dropzone.classList.remove("is-dragging");
      const files = [...(event.dataTransfer?.files || [])];
      this.uploadFiles(files);
    });
    this.refs.loadMore?.addEventListener("click", () => this.loadMore());
  }

  openPicker() {
    this.refs.input?.click();
  }

  setFilter(filter) {
    if (!FILTERS[filter] || this.filter === filter) return;
    this.filter = filter;
    for (const button of this.refs.filters?.querySelectorAll("[data-files-filter]") || []) {
      const active = (button.dataset.filesFilter || "all") === filter;
      button.classList.toggle("is-on", active);
      button.setAttribute("aria-pressed", String(active));
    }
    this.renderList();
  }

  async load(workspaceId, options = {}) {
    this.workspaceId = workspaceId || this.getWorkspaceId() || "";
    const seq = ++this.loadSeq;
    if (!this.workspaceId) {
      this.attachments = [];
      this.totalCount = 0;
      this.nextPageToken = "";
      this.usage = null;
      this.renderUsage();
      this.renderSelectWorkspace();
      return;
    }
    this.loading = true;
    if (!options.silent) this.renderLoading();
    try {
      const [page, usage] = await Promise.all([
        rpc(
          LIST_ATTACHMENTS,
          { workspaceId: this.workspaceId, pageSize: PAGE_SIZE },
          { workspaceId: this.workspaceId },
        ),
        rpc(STORAGE_USAGE, { workspaceId: this.workspaceId }, { workspaceId: this.workspaceId }).catch(
          () => null,
        ),
      ]);
      if (seq !== this.loadSeq) return;
      this.attachments = Array.isArray(page.attachments) ? page.attachments : [];
      this.totalCount = Number(page.totalCount || this.attachments.length);
      this.nextPageToken = page.nextPageToken || "";
      this.usage = usage;
      this.renderUsage();
      this.renderList();
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.renderError(err);
      if (!options.silent) this.showToast(describeError(err), "error");
    } finally {
      if (seq === this.loadSeq) this.loading = false;
    }
  }

  async loadMore() {
    if (this.loading || !this.nextPageToken) return;
    this.loading = true;
    this.syncLoadMore();
    try {
      const page = await rpc(
        LIST_ATTACHMENTS,
        {
          workspaceId: this.workspaceId,
          pageSize: PAGE_SIZE,
          pageToken: this.nextPageToken,
        },
        { workspaceId: this.workspaceId },
      );
      const seen = new Set(this.attachments.map((item) => item.id));
      for (const attachment of page.attachments || []) {
        if (!attachment.id || seen.has(attachment.id)) continue;
        seen.add(attachment.id);
        this.attachments.push(attachment);
      }
      this.totalCount = Number(page.totalCount || this.totalCount);
      this.nextPageToken = page.nextPageToken || "";
      this.renderList();
    } catch (err) {
      this.showToast(describeError(err), "error");
    } finally {
      this.loading = false;
      this.syncLoadMore();
    }
  }

  // refresh re-renders existing data after a locale change without refetching.
  refresh() {
    this.renderUsage();
    this.renderList();
    this.syncFilterButtons();
  }

  reset() {
    this.workspaceId = "";
    this.attachments = [];
    this.totalCount = 0;
    this.nextPageToken = "";
    this.usage = null;
    this.loadSeq += 1;
    this.loading = false;
    clear(this.refs.progress);
    clear(this.refs.list);
    this.renderUsage();
  }

  syncFilterButtons() {
    for (const button of this.refs.filters?.querySelectorAll("[data-files-filter]") || []) {
      const active = (button.dataset.filesFilter || "all") === this.filter;
      button.classList.toggle("is-on", active);
      button.setAttribute("aria-pressed", String(active));
    }
  }

  renderUsage() {
    const usage = this.usage || {};
    const total = Number(usage.totalBytes || 0);
    const quota = Number(usage.quotaBytes || 0);
    const verified = Number(usage.verifiedCount || 0);
    const pending = Number(usage.pendingCount || 0);
    const unlimited = quota <= 0;
    const percent = unlimited
      ? 0
      : total > 0
        ? Math.min(100, Math.max(1, Math.round((total / quota) * 100)))
        : 0;

    if (this.refs.usageBar) {
      this.refs.usageBar.dataset.state = unlimited ? "unlimited" : usage.overQuota ? "over" : "ok";
      this.refs.usageBar.max = 100;
      this.refs.usageBar.value = percent;
      this.refs.usageBar.setAttribute("aria-valuenow", String(percent));
      this.refs.usageBar.setAttribute(
        "aria-valuetext",
        unlimited
          ? t("files.usage.unlimitedAria", { used: formatBytes(total) })
          : t("files.usage.quotaAria", { used: formatBytes(total), quota: formatBytes(quota) }),
      );
    }
    if (this.refs.usageText) {
      this.refs.usageText.textContent = unlimited
        ? t("files.usage.unlimited", { used: formatBytes(total) })
        : t("files.usage.quota", { used: formatBytes(total), quota: formatBytes(quota) });
    }
    if (this.refs.counts) {
      const totalFiles = this.totalCount || this.attachments.length;
      this.refs.counts.textContent = tn("files.usage.counts", totalFiles, {
        verified: formatNumber(verified),
        pending: formatNumber(pending),
      });
    }
    if (this.refs.usage) {
      this.refs.usage.dataset.overQuota = usage.overQuota ? "true" : "false";
      this.refs.usage.dataset.totalBytes = String(total);
      this.refs.usage.dataset.quotaBytes = String(quota);
      this.refs.usage.dataset.verified = String(verified);
      this.refs.usage.dataset.pending = String(pending);
    }
  }

  visibleAttachments() {
    const predicate = FILTERS[this.filter] || FILTERS.all;
    return this.attachments.filter((attachment) => predicate(attachment));
  }

  renderLoading() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "state files-state", attrs: { "data-testid": "files-loading" } }, [
        el("p", { class: "state-title", text: t("files.loading.title") }),
        el("p", { class: "state-desc", text: t("files.loading.body") }),
      ]),
    );
  }

  renderSelectWorkspace() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "state files-state", attrs: { "data-testid": "files-select-workspace" } }, [
        el("p", { class: "state-title", text: t("files.selectWorkspace") }),
      ]),
    );
    this.syncLoadMore(true);
  }

  renderError(err) {
    if (!this.refs.list) return;
    clear(this.refs.list);
    this.refs.list.appendChild(
      el("div", { class: "state files-state", attrs: { "data-testid": "files-error" } }, [
        el("p", { class: "state-title", text: t("files.error.title") }),
        el("p", { class: "state-desc", text: describeError(err) }),
        el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("common.retry"),
          attrs: { "data-testid": "files-retry" },
          onClick: () => this.load(this.workspaceId),
        }),
      ]),
    );
    this.syncLoadMore(true);
  }

  renderList() {
    if (!this.refs.list) return;
    clear(this.refs.list);
    const visible = this.visibleAttachments();
    if (visible.length === 0) {
      const emptyKey =
        this.attachments.length === 0 ? "files.empty.body" : "files.empty.filtered";
      this.refs.list.appendChild(
        el("div", { class: "state files-state", attrs: { "data-testid": "files-empty" } }, [
          el("p", { class: "state-title", text: t("files.empty.title") }),
          el("p", { class: "state-desc", text: t(emptyKey) }),
        ]),
      );
      this.syncLoadMore();
      return;
    }
    const fragment = document.createDocumentFragment();
    for (const attachment of visible) fragment.appendChild(this.fileRow(attachment));
    this.refs.list.appendChild(fragment);
    this.syncLoadMore();
  }

  syncLoadMore(forceHide = false) {
    if (!this.refs.loadMore) return;
    const more = !forceHide && Boolean(this.nextPageToken);
    this.refs.loadMore.hidden = !more;
    this.refs.loadMore.disabled = this.loading;
    this.refs.loadMore.textContent = this.loading ? t("files.loadingMore") : t("files.loadMore");
  }

  fileRow(attachment) {
    const id = String(attachment.id || "");
    const filename = attachment.filename || t("files.unnamed");
    const mime = mimeOf(attachment) || t("files.mimeUnknown");
    const size = formatBytes(Number(attachment.sizeBytes || 0));
    const status = String(attachment.uploadStatus || "UPLOAD_STATUS_UNSPECIFIED");
    const created = formatTime(attachment.createdAt);
    const sessionId = attachment.sessionId || "";
    const previewable = isPreviewable(attachment);

    const row = el("div", {
      class: "file-row",
      dataset: { fileId: id, mime: mimeOf(attachment), status },
      attrs: { "data-testid": "files-row" },
    });

    row.appendChild(
      el("span", { class: "file-ico", attrs: { "aria-hidden": "true" } }, [
        el("svg", { width: 15, height: 15 }, [
          el("use", { attrs: { href: previewable ? "#i-paperclip" : "#i-file" } }),
        ]),
      ]),
    );

    const main = el("div", { class: "file-main" }, [
      el("div", { class: "file-name", text: filename, attrs: { "data-testid": "file-name", title: filename } }),
      el("div", { class: "file-meta" }, [
        el("span", { class: "mono", text: mime, attrs: { "data-testid": "file-mime" } }),
        el("span", { text: "·" }),
        el("span", { class: "mono", text: size, attrs: { "data-testid": "file-size" } }),
        el("span", { text: "·" }),
        el("span", { text: created, attrs: { "data-testid": "file-created" } }),
      ]),
    ]);
    if (isUUID(sessionId)) {
      main.appendChild(
        el("button", {
          class: "btn-link file-session",
          type: "button",
          text: t("files.session", { id: shortID(sessionId, 8) }),
          attrs: { "data-testid": "file-session-link" },
          onClick: () => this.onOpenSession(sessionId, this.workspaceId),
        }),
      );
    }
    row.appendChild(main);

    const statusKey = STATUS_KEYS[status] || "files.status.unknown";
    const chip = el("span", {
      class: "chip file-status",
      text: t(statusKey),
      attrs: { "data-testid": "file-status" },
    });
    chip.dataset.state = status.replace(/^UPLOAD_STATUS_/, "").toLowerCase();
    row.appendChild(chip);

    const actions = el("div", { class: "file-actions" });
    if (previewable) {
      actions.appendChild(
        this.actionButton("preview", t("files.action.preview"), () => this.preview(attachment)),
      );
    }
    actions.appendChild(
      this.actionButton("download", t("files.action.download"), () => this.download(attachment)),
    );
    actions.appendChild(
      this.actionButton("delete", t("files.action.delete"), () => this.confirmDelete(attachment), true),
    );
    row.appendChild(actions);
    return row;
  }

  actionButton(kind, label, onClick, danger = false) {
    return el("button", {
      class: "btn btn--sm btn--ghost" + (danger ? " btn--danger-ghost" : ""),
      type: "button",
      text: label,
      attrs: { "data-testid": `file-${kind}`, "aria-label": label },
      onClick,
    });
  }

  async download(attachment) {
    try {
      const target = await this.downloadTarget(attachment);
      triggerDownload(target.downloadUrl, attachment.filename || "");
      this.setStatus(t("files.toast.downloadStarted", { name: attachment.filename || "" }));
    } catch (err) {
      this.showToast(describeError(err), "error");
    }
  }

  async downloadTarget(attachment) {
    const response = await rpc(
      CREATE_DOWNLOAD,
      { workspaceId: this.workspaceId, attachmentId: attachment.id },
      { workspaceId: this.workspaceId },
    );
    if (!response.downloadUrl) throw new Error("download url missing");
    return response;
  }

  async preview(attachment) {
    let target;
    try {
      target = await this.downloadTarget(attachment);
    } catch (err) {
      this.showToast(describeError(err), "error");
      return;
    }
    previewAttachment(attachment, target.downloadUrl);
  }

  confirmDelete(attachment) {
    confirmDeleteAttachment(attachment, async () => {
      try {
        await rpc(
          DELETE_ATTACHMENT,
          {
            workspaceId: this.workspaceId,
            attachmentId: attachment.id,
            idempotencyKey: newIdempotencyKey(),
          },
          { workspaceId: this.workspaceId },
        );
        this.showToast(t("files.toast.deleted", { name: attachment.filename || "" }));
        await this.load(this.workspaceId, { silent: true });
      } catch (err) {
        this.showToast(describeError(err), "error");
        throw err;
      }
    });
  }

  async uploadFiles(files) {
    const uploaded = await this.uploader.uploadFiles(files);
    if (uploaded === 0) return;
    await this.load(this.workspaceId, { silent: true });
    this.showToast(tn("files.toast.uploaded", uploaded));
  }

  setStatus(message) {
    if (!this.refs.status) return;
    this.refs.status.textContent = message;
  }
}
