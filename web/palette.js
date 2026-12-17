// Command palette: fuzzy search over navigation, actions and workspaces.
// Keyboard: Up/Down move, Enter runs, Esc closes, Tab stays trapped inside.

import { el } from "./dom.js";
import { t } from "./i18n/index.js";

export class CommandPalette {
  constructor(options = {}) {
    this.getCommands = options.getCommands || (() => []);
    this.refs = {
      layer: document.getElementById("palette"),
      body: document.getElementById("palette-body"),
      input: document.getElementById("palette-input"),
      count: document.getElementById("palette-count"),
    };
    this.returnFocus = null;
    this.commands = [];
    this.activeIndex = 0;
    this.bind();
  }

  bind() {
    this.refs.input?.addEventListener("input", () => this.render(this.refs.input.value));
    this.refs.layer?.addEventListener("click", (event) => {
      if (event.target === this.refs.layer) this.close();
    });
    this.refs.layer?.addEventListener("keydown", (event) => this.onKeydown(event));
  }

  get isOpen() {
    return Boolean(this.refs.layer && !this.refs.layer.hidden);
  }

  open() {
    if (!this.refs.layer) return;
    this.returnFocus = document.activeElement;
    this.refs.layer.hidden = false;
    if (this.refs.input) this.refs.input.value = "";
    this.render("");
    this.refs.input?.focus();
  }

  close() {
    if (!this.refs.layer || this.refs.layer.hidden) return;
    this.refs.layer.hidden = true;
    if (this.returnFocus && document.contains(this.returnFocus)) {
      try {
        this.returnFocus.focus();
      } catch {
        // The trigger may have been removed; focus can stay where it is.
      }
    }
    this.returnFocus = null;
  }

  toggle() {
    if (this.isOpen) this.close();
    else this.open();
  }

  render(query) {
    const body = this.refs.body;
    if (!body) return;
    const commands = this.getCommands() || [];
    const q = String(query || "").trim().toLowerCase();
    const matched = commands
      .map((command, index) => ({
        command,
        index,
        score: fuzzyScore(`${command.label} ${command.hint || ""} ${command.keywords || ""}`, q),
      }))
      .filter((entry) => entry.score >= 0)
      .sort((a, b) => (a.score === b.score ? a.index - b.index : a.score - b.score))
      .map((entry) => entry.command);

    this.commands = matched;
    this.activeIndex = 0;
    body.replaceChildren();

    if (matched.length === 0) {
      body.appendChild(el("p", { class: "palette-empty muted small", text: t("palette.empty") }));
      if (this.refs.count) this.refs.count.textContent = "0";
      return;
    }

    let group = "";
    matched.forEach((command, index) => {
      if (command.group !== group) {
        group = command.group;
        body.appendChild(el("div", { class: "palette-group-label", text: group }));
      }
      const button = el("button", {
        class: "palette-item" + (index === 0 ? " is-active" : ""),
        type: "button",
        dataset: { index: String(index) },
        onClick: () => this.run(index),
        onMouseenter: () => this.setActive(index, { scroll: false }),
      });
      if (command.icon) {
        const svg = el("svg", { class: "p-ico", width: 15, height: 15, attrs: { "aria-hidden": "true" } });
        svg.appendChild(el("use", { attrs: { href: command.icon } }));
        button.appendChild(svg);
      } else if (command.dot) {
        button.appendChild(
          el("span", { class: "dot " + command.dot, attrs: { "aria-hidden": "true" } }),
        );
      }
      button.appendChild(el("span", { class: "p-label", text: command.label }));
      if (command.hint) button.appendChild(el("span", { class: "p-meta", text: command.hint }));
      body.appendChild(button);
    });
    if (this.refs.count) this.refs.count.textContent = String(matched.length);
  }

  setActive(index, options = {}) {
    const items = [...(this.refs.body?.querySelectorAll(".palette-item") || [])];
    if (items.length === 0) return;
    this.activeIndex = (index + items.length) % items.length;
    items.forEach((item, i) => item.classList.toggle("is-active", i === this.activeIndex));
    if (options.scroll !== false) items[this.activeIndex].scrollIntoView({ block: "nearest" });
  }

  move(delta) {
    this.setActive(this.activeIndex + delta);
  }

  run(index = this.activeIndex) {
    const command = this.commands[index];
    if (!command) return;
    this.close();
    try {
      command.run();
    } catch (error) {
      console.error("[palette] command failed", error);
    }
  }

  onKeydown(event) {
    if (event.key === "Escape") {
      event.preventDefault();
      this.close();
      return;
    }
    if (event.key === "ArrowDown") {
      event.preventDefault();
      this.move(1);
      return;
    }
    if (event.key === "ArrowUp") {
      event.preventDefault();
      this.move(-1);
      return;
    }
    if (event.key === "Enter") {
      event.preventDefault();
      const focused = document.activeElement;
      if (focused && focused.classList?.contains("palette-item")) {
        const index = Number(focused.dataset.index);
        if (Number.isInteger(index) && index >= 0) {
          this.activeIndex = index;
        }
      }
      this.run();
      return;
    }
    if (event.key === "Tab") {
      const focusables = [...(this.refs.layer?.querySelectorAll("input, button, [tabindex]:not([tabindex='-1'])") || [])].filter(
        (node) => !node.hidden && node.offsetParent !== null,
      );
      if (focusables.length === 0) return;
      const current = focusables.indexOf(document.activeElement);
      event.preventDefault();
      const next =
        event.shiftKey
          ? (current <= 0 ? focusables.length : current) - 1
          : (current + 1) % focusables.length;
      focusables[next].focus();
    }
  }
}

// fuzzyScore returns a lower score for better matches, -1 for no match.
// Substring matches beat subsequence matches; gaps cost a little so "set" ranks
// "Settings" above unrelated long labels.
function fuzzyScore(text, query) {
  const haystack = String(text || "").toLowerCase();
  if (!query) return 0;
  const direct = haystack.indexOf(query);
  if (direct >= 0) return direct;

  let qi = 0;
  let gaps = 0;
  let last = -1;
  for (let i = 0; i < haystack.length && qi < query.length; i += 1) {
    if (haystack[i] !== query[qi]) continue;
    if (last >= 0) gaps += i - last - 1;
    last = i;
    qi += 1;
  }
  if (qi !== query.length) return -1;
  return 40 + gaps;
}
