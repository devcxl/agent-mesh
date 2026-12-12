// Shared DOM primitives for the admin console and its catalog sections. Kept
// separate so admin-render.js and admin-catalog-render.js build identical rows,
// facts, states, and inline errors without duplicating markup.

import { describeError } from "./api.js";
import { el } from "./dom.js";
import { t } from "./i18n/index.js";

export const STATUS_TONES = {
  active: "chip--success",
  archived: "chip--warn",
  online: "chip--success",
  offline: "",
  busy: "chip--accent",
  revoked: "chip--danger",
};

export function chip(text, tone = "") {
  return el("span", { class: `chip ${tone}`.trim(), text });
}

export function detailState(title, desc) {
  return el("div", { class: "admin-state" }, [
    el("p", { class: "state-title", text: title }),
    el("p", { class: "state-desc", text: desc }),
  ]);
}

export function listState(kind, { title, desc, action } = {}) {
  const node = el("div", { class: "admin-state", attrs: { "data-testid": `admin-state-${kind}` } });
  if (kind === "loading") {
    node.appendChild(el("p", { class: "state-desc", text: t("admin.loading") }));
    return node;
  }
  node.appendChild(el("p", { class: "state-title", text: title || t("admin.empty.title") }));
  node.appendChild(el("p", { class: "state-desc", text: desc || "" }));
  if (action) node.appendChild(el("div", { class: "state-actions" }, [action]));
  return node;
}

export function rowButton(view, testId, id, onClick, children) {
  const selected = view.selectedId === id;
  return el(
    "button",
    {
      class: `admin-row${selected ? " is-active" : ""}`,
      type: "button",
      attrs: {
        "data-testid": testId,
        "aria-pressed": selected ? "true" : "false",
        "data-id": id,
      },
      onClick,
    },
    children,
  );
}

export function rowHead(title, chips = []) {
  return el("span", { class: "admin-row-head" }, [
    el("span", { class: "admin-row-name", text: title }),
    ...chips,
  ]);
}

export function rowMeta(parts) {
  return el(
    "span",
    { class: "admin-row-meta" },
    parts.filter(Boolean).map((part) => el("span", { text: part })),
  );
}

export function fact(label, value, testId) {
  return el("div", { class: "admin-fact" }, [
    el("span", { class: "admin-fact-label", text: label }),
    el("span", {
      class: "admin-fact-value",
      text: value || "—",
      attrs: testId ? { "data-testid": testId } : undefined,
    }),
  ]);
}

export function fieldInput(label, control) {
  return el("label", { class: "field" }, [el("span", { text: label }), control]);
}

export function textInput(testId, value, extra = {}) {
  return el("input", {
    class: "input",
    type: "text",
    autocomplete: "off",
    value: value || "",
    attrs: { "data-testid": testId },
    ...extra,
  });
}

export function textArea(testId, value) {
  return el("textarea", {
    class: "textarea",
    rows: 4,
    spellcheck: false,
    value: value || "",
    attrs: { "data-testid": testId },
  });
}

export function errorLine(testId) {
  return el("p", {
    class: "inline-error",
    attrs: { "data-testid": testId, role: "alert" },
    hidden: true,
  });
}

export function inlineError(node, err) {
  if (!node) return;
  node.textContent = err && err.name === "Error" ? err.message : describeError(err);
  node.hidden = false;
}

export function countLine(text, testId = "admin-count") {
  return el("span", { class: "set-note", attrs: { "data-testid": testId }, text });
}
