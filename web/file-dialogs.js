// Attachment dialogs: same-origin image/PDF preview from a signed download URL
// and a delete confirmation. Both use the shared native <dialog> helper so
// focus is trapped and returned to the opener.

import { mountDialog } from "./dialog-kit.js";
import { el } from "./dom.js";
import { mimeOf } from "./file-transfer.js";
import { t } from "./i18n/index.js";

export function previewAttachment(attachment, downloadUrl) {
  const { dialog, close } = mountDialog("files-preview-dialog");
  let objectUrl = "";
  const revoke = () => {
    if (objectUrl) URL.revokeObjectURL(objectUrl);
    objectUrl = "";
  };
  dialog.addEventListener("close", revoke, { once: true });

  dialog.appendChild(
    el("div", { class: "dialog-head" }, [
      el("h2", { text: attachment.filename || t("files.unnamed"), attrs: { tabindex: "-1" } }),
      el("button", {
        class: "icon-btn",
        type: "button",
        attrs: { "data-testid": "files-preview-close", "aria-label": t("common.close") },
        onClick: () => close(),
      }, [
        el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
          el("use", { attrs: { href: "#i-close" } }),
        ]),
      ]),
    ]),
  );

  const body = el("div", { class: "dialog-body files-preview-body" });
  const loading = el("p", {
    class: "state-desc",
    text: t("files.preview.loading"),
    attrs: { "data-testid": "files-preview-loading" },
  });
  const fallback = el("p", {
    class: "state-desc",
    text: t("files.preview.blocked"),
    attrs: { "data-testid": "files-preview-fallback", hidden: "hidden" },
  });
  const openLink = el("a", {
    class: "btn btn--sm",
    text: t("files.preview.open"),
    attrs: {
      href: downloadUrl,
      target: "_blank",
      rel: "noopener noreferrer",
      "data-testid": "files-preview-open",
    },
  });

  body.appendChild(loading);
  body.appendChild(fallback);
  body.appendChild(
    el("div", { class: "dialog-foot files-preview-foot" }, [
      el("span", { class: "spacer" }),
      openLink,
      el("button", {
        class: "btn btn--primary btn--sm",
        type: "button",
        text: t("common.close"),
        attrs: { "data-testid": "files-preview-done" },
        onClick: () => close(),
      }),
    ]),
  );
  dialog.appendChild(body);
  if (typeof dialog.showModal === "function") dialog.showModal();
  else dialog.setAttribute("open", "");
  dialog.querySelector("h2")?.focus();

  showPreviewContent({
    body,
    loading,
    fallback,
    attachment,
    downloadUrl,
    isOpen: () => dialog.open,
    setObjectUrl: (url) => {
      objectUrl = url;
    },
  });
}

async function showPreviewContent({
  body,
  loading,
  fallback,
  attachment,
  downloadUrl,
  isOpen,
  setObjectUrl,
}) {
  try {
    const response = await fetch(downloadUrl, { credentials: "same-origin", cache: "no-store" });
    if (!response.ok) throw new Error("preview fetch failed");
    const blob = await response.blob();
    const objectUrl = URL.createObjectURL(blob);
    if (!isOpen()) {
      URL.revokeObjectURL(objectUrl);
      return;
    }
    setObjectUrl(objectUrl);
    const node =
      mimeOf(attachment) === "application/pdf" || attachment.filename?.toLowerCase().endsWith(".pdf")
        ? el("iframe", {
            class: "files-preview-frame",
            attrs: {
              src: objectUrl,
              title: attachment.filename || t("files.preview.title"),
              "data-testid": "files-preview-frame",
            },
          })
        : el("img", {
            class: "files-preview-image",
            attrs: {
              src: objectUrl,
              alt: attachment.filename || t("files.preview.title"),
              "data-testid": "files-preview-image",
            },
          });
    body.insertBefore(node, loading);
    loading.remove();
  } catch {
    loading.remove();
    fallback.hidden = false;
  }
}

export function confirmDeleteAttachment(attachment, onConfirm) {
  const { dialog, close } = mountDialog("files-delete-dialog");
  dialog.appendChild(
    el("div", { class: "dialog-head" }, [
      el("h2", { text: t("files.delete.title"), attrs: { tabindex: "-1" } }),
      el("button", {
        class: "icon-btn",
        type: "button",
        attrs: { "data-testid": "files-delete-cancel-x", "aria-label": t("common.close") },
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
      el("p", {
        class: "state-desc",
        text: t("files.delete.body", { name: attachment.filename || t("files.unnamed") }),
      }),
    ]),
  );
  dialog.appendChild(
    el("div", { class: "dialog-foot" }, [
      el("span", { class: "spacer" }),
      el("button", {
        class: "btn",
        type: "button",
        text: t("common.cancel"),
        attrs: { "data-testid": "files-delete-cancel" },
        onClick: () => close(),
      }),
      el("button", {
        class: "btn btn--danger",
        type: "button",
        text: t("files.delete.confirm"),
        attrs: { "data-testid": "files-delete-confirm" },
        onClick: async (event) => {
          event.currentTarget.disabled = true;
          try {
            await onConfirm();
            close();
          } catch {
            event.currentTarget.disabled = false;
          }
        },
      }),
    ]),
  );
  if (typeof dialog.showModal === "function") dialog.showModal();
  else dialog.setAttribute("open", "");
  dialog.querySelector("h2")?.focus();
}
