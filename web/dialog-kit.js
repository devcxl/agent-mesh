// Small accessible dialog helpers shared by the board dialogs. Native <dialog>
// supplies focus trapping and the top layer; these helpers only build the
// flight-console chrome and restore focus to the opener on close.

import { el } from "./dom.js";
import { t } from "./i18n/index.js";

export function field(label, control) {
  return el("label", { class: "field" }, [
    el("span", { text: label }),
    control,
  ]);
}

export function dialogHead(title, testId, onClose) {
  return el("div", { class: "dialog-head" }, [
    el("h2", { text: title, attrs: { tabindex: "-1" } }),
    el("button", {
      class: "icon-btn",
      type: "button",
      attrs: { "data-testid": testId, "aria-label": t("common.close") },
      onClick: onClose,
    }, [
      el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
        el("use", { attrs: { href: "#i-close" } }),
      ]),
    ]),
  ]);
}

export function mountDialog(testId) {
  const previousFocus = document.activeElement;
  const dialog = el("dialog", {
    class: "dialog board-dialog",
    attrs: { "data-testid": testId },
  });
  const close = () => {
    if (dialog.open) dialog.close();
    else dialog.remove();
    if (previousFocus && typeof previousFocus.focus === "function") {
      previousFocus.focus();
    }
  };
  dialog.addEventListener("cancel", (event) => {
    event.preventDefault();
    close();
  });
  dialog.addEventListener("click", (event) => {
    if (event.target === dialog) close();
  });
  dialog.addEventListener("close", () => dialog.remove(), { once: true });
  document.body.appendChild(dialog);
  return { dialog, close };
}

export function openDialog(dialog, focusTarget) {
  if (typeof dialog.showModal === "function") dialog.showModal();
  else dialog.setAttribute("open", "");
  window.setTimeout(() => focusTarget?.focus(), 0);
}
