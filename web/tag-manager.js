// Workspace tag manager: list, create, edit, archive, and restore tags. The
// board's filter chips and the inspector's picker both read the same vocabulary,
// which is reloaded after every mutation.

import { describeError } from "./api.js";
import { dialogHead, field, mountDialog, openDialog } from "./dialog-kit.js";
import { colorDot, el } from "./dom.js";
import { t } from "./i18n/index.js";
import { loadTagVocabulary, setTagArchived, upsertTag } from "./task-actions.js";

const DEFAULT_COLOR = "#64748b";

export class TagManager {
  constructor({ view, showToast }) {
    this.view = view;
    this.showToast = showToast || (() => {});
    this.editingId = "";
    this.editingParentId = "";
    this.dialog = null;
    this.refs = {};
  }

  open() {
    if (this.dialog) {
      this.dialog.close();
      this.dialog = null;
    }
    const { dialog, close } = mountDialog("tag-manager-dialog");
    this.dialog = dialog;

    const form = el("form", {
      class: "dialog-form",
      attrs: { novalidate: "", "data-testid": "tag-manager-form" },
    });
    form.appendChild(dialogHead(t("tags.manager.title"), "tag-manager-close", close));

    const body = el("div", { class: "dialog-body" });
    body.appendChild(
      el("p", { class: "muted small", text: t("tags.manager.archivedHint") }),
    );

    this.refs.list = el("div", {
      class: "tag-manager-list",
      attrs: { "data-testid": "tag-manager-list" },
    });
    body.appendChild(this.refs.list);
    body.appendChild(el("h3", { class: "tag-form-title", text: t("tags.manager.new") }));

    this.refs.name = el("input", {
      class: "input",
      id: "tag-manager-name",
      type: "text",
      maxlength: "64",
      autocomplete: "off",
      attrs: { "data-testid": "tag-manager-name" },
    });
    body.appendChild(field(t("tags.manager.name"), this.refs.name));

    this.refs.color = el("input", {
      class: "input input--color",
      id: "tag-manager-color",
      type: "color",
      value: DEFAULT_COLOR,
      attrs: { "data-testid": "tag-manager-color" },
    });
    body.appendChild(field(t("tags.manager.color"), this.refs.color));

    this.refs.description = el("textarea", {
      class: "textarea",
      id: "tag-manager-description",
      rows: "2",
      attrs: { "data-testid": "tag-manager-description" },
    });
    body.appendChild(field(t("tags.manager.description"), this.refs.description));

    this.refs.parent = el("select", {
      class: "input",
      id: "tag-manager-parent",
      attrs: { "data-testid": "tag-manager-parent" },
    });
    body.appendChild(field(t("tags.manager.parent"), this.refs.parent));

    this.refs.error = el("p", {
      class: "inline-error",
      role: "alert",
      attrs: { "data-testid": "tag-manager-error", hidden: "" },
    });
    body.appendChild(this.refs.error);
    form.appendChild(body);

    this.refs.submit = el("button", {
      class: "btn btn--primary",
      type: "submit",
      text: t("tags.manager.create"),
      attrs: { "data-testid": "tag-manager-save" },
    });
    form.appendChild(
      el("div", { class: "dialog-foot" }, [
        el("button", {
          class: "btn btn--ghost",
          type: "button",
          text: t("tags.manager.new"),
          attrs: { "data-testid": "tag-manager-reset" },
          onClick: () => {
            this.editingId = "";
            this.resetForm();
            this.render();
          },
        }),
        el("span", { class: "spacer" }),
        el("button", {
          class: "btn",
          type: "button",
          text: t("common.close"),
          attrs: { "data-testid": "tag-manager-cancel" },
          onClick: close,
        }),
        this.refs.submit,
      ]),
    );

    form.addEventListener("submit", (event) => {
      event.preventDefault();
      this.submit();
    });

    dialog.appendChild(form);
    this.editingId = "";
    this.resetForm();
    openDialog(dialog, this.refs.name);
    this.render();
    loadTagVocabulary(this.view)
      .then(() => this.render())
      .catch((err) => this.showError(err));
  }

  close() {
    if (this.dialog) {
      if (this.dialog.open) this.dialog.close();
      else this.dialog.remove();
      this.dialog = null;
    }
  }

  resetForm() {
    if (!this.refs.name) return;
    this.editingParentId = "";
    this.refs.name.value = "";
    this.refs.color.value = DEFAULT_COLOR;
    this.refs.description.value = "";
    this.refs.parent.value = "";
    this.refs.error.hidden = true;
    this.refs.submit.textContent = t("tags.manager.create");
  }

  render() {
    if (!this.refs.list) return;
    const tags = [...(this.view.tags || [])].sort((a, b) =>
      String(a.name).localeCompare(String(b.name)),
    );
    this.refs.list.replaceChildren();
    if (tags.length === 0) {
      this.refs.list.appendChild(
        el("p", { class: "muted small", text: t("tags.manager.empty") }),
      );
    } else {
      for (const tag of tags) this.refs.list.appendChild(this.row(tag, tags));
    }

    this.refs.parent.replaceChildren(
      el("option", { value: "", text: t("tags.manager.parentNone") }),
    );
    for (const tag of tags) {
      if (tag.id === this.editingId || tag.isArchived) continue;
      this.refs.parent.appendChild(el("option", { value: tag.id, text: tag.name }));
    }
    this.refs.parent.value = this.editingParentId || "";
  }

  row(tag, tags) {
    const parent = tags.find((item) => item.id === tag.parentTagId);
    const row = el("div", {
      class: "tag-row" + (tag.isArchived ? " is-archived" : ""),
      dataset: { tagId: tag.id || "" },
      attrs: { "data-testid": "tag-manager-item" },
    });
    row.appendChild(colorDot(tag.color || DEFAULT_COLOR));
    row.appendChild(
      el("span", { class: "tag-row-main" }, [
        el("span", { class: "tag-row-name", text: tag.name }),
        tag.isArchived
          ? el("span", { class: "chip chip--accent", text: t("tags.manager.archived") })
          : null,
        el("span", {
          class: "tag-row-desc muted small",
          text: tag.description || parent?.name || t("tags.manager.noDescription"),
        }),
      ]),
    );
    row.appendChild(
      el("span", { class: "tag-row-actions" }, [
        el("button", {
          class: "btn btn--sm",
          type: "button",
          text: t("tags.manager.edit"),
          attrs: { "data-testid": "tag-manager-edit" },
          onClick: () => this.edit(tag),
        }),
        el("button", {
          class: "btn btn--sm",
          type: "button",
          text: tag.isArchived ? t("tags.manager.restore") : t("tags.manager.archive"),
          attrs: {
            "data-testid": tag.isArchived ? "tag-manager-restore" : "tag-manager-archive",
          },
          onClick: () => this.toggleArchive(tag),
        }),
      ]),
    );
    return row;
  }

  edit(tag) {
    this.editingId = tag.id;
    this.editingParentId = tag.parentTagId || "";
    this.refs.name.value = tag.name || "";
    this.refs.color.value = /^#[0-9a-f]{6}$/i.test(tag.color || "") ? tag.color : DEFAULT_COLOR;
    this.refs.description.value = tag.description || "";
    this.refs.parent.value = this.editingParentId;
    this.refs.error.hidden = true;
    this.refs.submit.textContent = t("tags.manager.save");
    this.render();
    this.refs.name.focus();
  }

  async toggleArchive(tag) {
    try {
      await setTagArchived(this.view, tag.id, !tag.isArchived);
      this.showToast(
        tag.isArchived ? t("tags.manager.restored") : t("tags.manager.archivedToast"),
      );
      if (this.editingId === tag.id) {
        this.editingId = "";
        this.resetForm();
      }
      this.render();
    } catch (err) {
      this.showError(err);
    }
  }

  async submit() {
    if (!this.refs.name) return;
    const name = this.refs.name.value.trim();
    const color = this.refs.color.value.trim();
    if (!name) {
      this.showError(new Error(t("tags.manager.nameRequired")));
      this.refs.name.focus();
      return;
    }
    if (!/^#[0-9a-f]{6}$/i.test(color)) {
      this.showError(new Error(t("tags.manager.invalidColor")));
      this.refs.color.focus();
      return;
    }
    this.refs.submit.disabled = true;
    try {
      await upsertTag(this.view, {
        tagId: this.editingId,
        name,
        color,
        description: this.refs.description.value,
        parentTagId: this.refs.parent.value,
      });
      this.showToast(t("tags.manager.saved"));
      this.editingId = "";
      this.resetForm();
      this.render();
    } catch (err) {
      this.showError(err);
    } finally {
      this.refs.submit.disabled = false;
    }
  }

  showError(err) {
    if (!this.refs.error) return;
    this.refs.error.textContent = describeError(err);
    this.refs.error.hidden = false;
  }
}
