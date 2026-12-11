// Inspector tag surface: current links with their source, a manual picker,
// inline tag creation, and pending classifier suggestions.

import { describeError } from "./api.js";
import { colorDot, el, humanizeEnum } from "./dom.js";
import { t } from "./i18n/index.js";
import {
  acceptSuggestion,
  addTaskTag,
  dismissSuggestion,
  loadSuggestions,
  loadTagVocabulary,
  removeTaskTag,
  upsertTag,
} from "./task-actions.js";

function tagIdOf(link) {
  return link?.tagId || link?.tag_id || "";
}

function tagNameOf(link) {
  return link?.tagName || link?.tag_name || "";
}

function tagColorOf(link) {
  return link?.tagColor || link?.tag_color || "var(--text-muted)";
}

function sourceLabel(link) {
  const source = String(link?.source || "").toUpperCase();
  if (source.endsWith("USER")) return t("tags.source.user");
  if (source.endsWith("AGENT")) return t("tags.source.agent");
  if (source.endsWith("CLASSIFIER")) return t("tags.source.classifier");
  return humanizeEnum(link?.source, "TAG_SOURCE_") || t("tags.source.unknown");
}

export function renderTagSection(view, task) {
  const section = el("section", { class: "insp-section" });
  section.appendChild(
    el("div", { class: "section-head" }, [
      el("h3", { text: t("insp.tags"), attrs: { "data-testid": "task-tags" } }),
    ]),
  );

  const error = el("p", {
    class: "inline-error small",
    role: "alert",
    attrs: { "data-testid": "task-tag-error", hidden: "" },
  });
  const showError = (err) => {
    error.textContent = describeError(err);
    error.hidden = false;
  };

  const links = Array.isArray(task.tags) ? task.tags : [];
  if (links.length === 0) {
    section.appendChild(el("p", { class: "muted small", text: t("insp.tags.empty") }));
  } else {
    const list = el("div", { class: "tag-links" });
    for (const link of links) {
      const id = tagIdOf(link);
      list.appendChild(
        el("span", {
          class: "tag-chip",
          dataset: { tagId: id },
          attrs: { "data-testid": "task-tag-chip" },
        }, [
          colorDot(tagColorOf(link)),
          el("span", { text: tagNameOf(link) || id }),
          el("span", { class: "tag-source", text: sourceLabel(link) }),
          el("button", {
            class: "tag-remove",
            type: "button",
            text: "×",
            attrs: {
              "data-testid": "task-tag-remove",
              "aria-label": t("insp.tags.remove", { name: tagNameOf(link) || id }),
            },
            onClick: async () => {
              error.hidden = true;
              try {
                await removeTaskTag(view, task.id, id);
                view.showToast(t("insp.tags.removed"));
              } catch (err) {
                showError(err);
              }
            },
          }),
        ]),
      );
    }
    section.appendChild(list);
  }

  const vocabulary = (view.tags || []).filter((tag) => !tag.isArchived);
  const linkedIds = new Set(links.map(tagIdOf));
  const available = vocabulary.filter((tag) => !linkedIds.has(tag.id));

  if (available.length > 0) {
    const select = el("select", {
      class: "input input--sm",
      attrs: { "data-testid": "task-tag-add-select", "aria-label": t("insp.tags.add") },
    });
    select.appendChild(el("option", { value: "", text: t("insp.tags.pick") }));
    for (const tag of available) {
      select.appendChild(el("option", { value: tag.id, text: tag.name }));
    }
    const add = el("button", {
      class: "btn btn--sm",
      type: "button",
      text: t("insp.tags.add"),
      attrs: { "data-testid": "task-tag-add-submit" },
      onClick: async () => {
        error.hidden = true;
        if (!select.value) return;
        const tag = (view.tags || []).find((item) => item.id === select.value);
        if (tag?.isArchived) {
          error.textContent = t("insp.tags.archivedRejected");
          error.hidden = false;
          return;
        }
        try {
          await addTaskTag(view, task.id, select.value);
          view.showToast(t("insp.tags.added"));
        } catch (err) {
          if (err?.code === "failed_precondition" && /archiv/i.test(String(err.message || ""))) {
            error.textContent = t("insp.tags.archivedRejected");
            error.hidden = false;
          } else {
            showError(err);
          }
        }
      },
    });
    section.appendChild(
      el("div", { class: "inline-form" }, [select, add]),
    );
  }

  const newName = el("input", {
    class: "input input--sm",
    type: "text",
    maxlength: "64",
    autocomplete: "off",
    attrs: {
      "data-testid": "task-tag-new-name",
      "aria-label": t("insp.tags.createPlaceholder"),
      placeholder: t("insp.tags.createPlaceholder"),
    },
  });
  const create = el("button", {
    class: "btn btn--sm",
    type: "button",
    text: t("insp.tags.create"),
    attrs: { "data-testid": "task-tag-new-submit" },
    onClick: async () => {
      error.hidden = true;
      const name = newName.value.trim();
      if (!name) {
        newName.focus();
        return;
      }
      const existing = (view.tags || []).find(
        (tag) => String(tag.name).toLowerCase() === name.toLowerCase(),
      );
      if (existing?.isArchived) {
        error.textContent = t("insp.tags.archivedRejected");
        error.hidden = false;
        return;
      }
      try {
        let tag = existing;
        if (!tag) {
          const response = await upsertTag(view, { name, color: "#64748b" });
          tag = response.tag;
          await loadTagVocabulary(view);
        }
        await addTaskTag(view, task.id, tag.id);
        newName.value = "";
        view.showToast(t("insp.tags.added"));
      } catch (err) {
        if (err?.code === "failed_precondition" && /archiv/i.test(String(err.message || ""))) {
          error.textContent = t("insp.tags.archivedRejected");
          error.hidden = false;
        } else {
          showError(err);
        }
      }
    },
  });
  section.appendChild(el("div", { class: "inline-form" }, [newName, create]));
  section.appendChild(error);
  return section;
}

export function renderSuggestionSection(view, task) {
  const state = view.inspectorState;
  const hasContent =
    state.suggestionsLoading ||
    state.suggestionsError ||
    (Array.isArray(state.suggestions) && state.suggestions.length > 0);
  if (!hasContent) return null;

  const section = el("section", { class: "insp-section" });
  section.appendChild(
    el("div", { class: "section-head" }, [
      el("h3", {
        text: t("insp.suggestions"),
        attrs: { "data-testid": "task-suggestions" },
      }),
    ]),
  );

  if (state.suggestionsLoading) {
    section.appendChild(el("p", { class: "muted small", text: t("insp.suggestions.loading") }));
    return section;
  }
  if (state.suggestionsError) {
    section.appendChild(
      el("p", { class: "muted small", text: describeError(state.suggestionsError) }),
    );
    section.appendChild(
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("common.retry"),
        onClick: () => loadSuggestions(view, task.id),
      }),
    );
    return section;
  }

  const error = el("p", {
    class: "inline-error small",
    role: "alert",
    attrs: { "data-testid": "task-suggestion-error", hidden: "" },
  });
  const list = el("div", { class: "suggestion-list" });
  for (const suggestion of state.suggestions) {
    const name = suggestion.tagName || suggestion.proposedName || suggestion.tagId || "";
    const row = el("div", {
      class: "suggestion",
      dataset: {
        tagId: suggestion.tagId || "",
        runId: suggestion.classifierRunId || "",
      },
      attrs: { "data-testid": "tag-suggestion" },
    });
    row.appendChild(
      el("div", { class: "suggestion-main" }, [
        el("span", { class: "suggestion-name", text: name }),
        suggestion.confidence
          ? el("span", {
              class: "mono small muted",
              text: t("insp.suggestions.confidence", { value: suggestion.confidence }),
            })
          : null,
        suggestion.reason
          ? el("span", { class: "suggestion-reason muted small", text: suggestion.reason })
          : null,
      ]),
    );
    const accept = el("button", {
      class: "btn btn--sm btn--primary",
      type: "button",
      text: t("insp.suggestions.accept"),
      attrs: { "data-testid": "tag-suggestion-accept" },
      onClick: async () => {
        error.hidden = true;
        accept.disabled = true;
        try {
          await acceptSuggestion(view, suggestion);
          view.showToast(t("insp.suggestions.accepted"));
        } catch (err) {
          error.textContent = describeError(err);
          error.hidden = false;
          accept.disabled = false;
        }
      },
    });
    const dismiss = el("button", {
      class: "btn btn--sm",
      type: "button",
      text: t("insp.suggestions.dismiss"),
      attrs: { "data-testid": "tag-suggestion-dismiss" },
      onClick: async () => {
        error.hidden = true;
        dismiss.disabled = true;
        try {
          await dismissSuggestion(view, suggestion);
          view.showToast(t("insp.suggestions.dismissed"));
        } catch (err) {
          error.textContent = describeError(err);
          error.hidden = false;
          dismiss.disabled = false;
        }
      },
    });
    row.appendChild(el("div", { class: "suggestion-actions" }, [accept, dismiss]));
    list.appendChild(row);
  }
  section.appendChild(list);
  section.appendChild(error);
  return section;
}
