// Inspector dependency surface backed by TaskGraphService. The graph is the
// authority for ready/blocked state, the override token used by Run, and the
// edges the picker can add or remove.

import { describeError } from "./api.js";
import { el, humanizeEnum } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import { addDependencies, loadGraph, removeDependency } from "./task-actions.js";
import { isArchivedTask } from "./task-api.js";

function refLabel(ref) {
  return ref?.title || ref?.taskId || ref?.task_id || t("board.detail.titleFallback");
}

function depId(ref) {
  return ref?.taskId || ref?.task_id || "";
}

export function renderDependencySection(view, task) {
  const state = view.inspectorState;
  const section = el("section", { class: "insp-section" });
  section.appendChild(
    el("div", { class: "section-head" }, [
      el("h3", { text: t("insp.deps"), attrs: { "data-testid": "task-deps" } }),
    ]),
  );

  if (state.graphLoading) {
    section.appendChild(el("p", { class: "muted small", text: t("insp.deps.loading") }));
    return section;
  }
  if (state.graphError) {
    section.appendChild(
      el("p", { class: "muted small", text: describeError(state.graphError) }),
    );
    section.appendChild(
      el("button", {
        class: "btn btn--sm",
        type: "button",
        text: t("common.retry"),
        onClick: () => loadGraph(view, task.id),
      }),
    );
    return section;
  }

  const graph = state.graph;
  const error = el("p", {
    class: "inline-error small",
    role: "alert",
    attrs: { "data-testid": "task-dep-error", hidden: "" },
  });
  const showError = (err) => {
    error.textContent = describeError(err);
    error.hidden = false;
  };

  if (graph) {
    // protojson omits false booleans, so an absent startAllowed means blocked.
    const allowed = graph.startAllowed === true;
    section.appendChild(
      el("p", { class: "dep-status " + (allowed ? "is-ready" : "is-blocked") }, [
        el("span", {
          class: "dot " + (allowed ? "is-success" : "is-waiting"),
          attrs: { "aria-hidden": "true" },
        }),
        el("span", {
          attrs: {
            "data-testid": "task-dep-status",
            "data-allowed": allowed ? "true" : "false",
          },
          text: allowed
            ? t("insp.deps.ready")
            : tn("insp.deps.blocked", (graph.unfinishedDependencies || []).length),
        }),
      ]),
    );
    if (!allowed && graph.startReason) {
      section.appendChild(
        el("p", { class: "muted small", text: t("insp.deps.reason", { reason: graph.startReason }) }),
      );
    }

    const deps = Array.isArray(graph.dependencies) ? graph.dependencies : [];
    if (deps.length === 0) {
      section.appendChild(el("p", { class: "muted small", text: t("insp.deps.none") }));
    } else {
      const list = el("div", { class: "dep-list" });
      for (const dep of deps) {
        const id = depId(dep);
        list.appendChild(
          el("div", {
            class: "dep-item" + (dep.archived ? " is-archived" : ""),
            dataset: { taskId: id },
            attrs: { "data-testid": "task-dep-item" },
          }, [
            el("span", { class: "dep-title", text: refLabel(dep) }),
            el("span", {
              class: "dep-cat mono small muted",
              text: humanizeEnum(dep.columnCategory, "COLUMN_CATEGORY_") || "",
            }),
            el("button", {
              class: "btn btn--sm",
              type: "button",
              text: t("insp.deps.remove"),
              attrs: {
                "data-testid": "task-dep-remove",
                "aria-label": t("insp.deps.removeAria", { name: refLabel(dep) }),
              },
              onClick: async () => {
                error.hidden = true;
                try {
                  await removeDependency(view, task.id, id);
                  view.showToast(t("insp.deps.removed"));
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

    appendRefs(section, t("insp.deps.dependents"), graph.dependents);
    appendRefs(section, t("insp.deps.parent"), graph.parent ? [graph.parent] : []);
    appendRefs(section, t("insp.deps.subtasks"), graph.subtasks);
  } else {
    section.appendChild(el("p", { class: "muted small", text: t("insp.deps.none") }));
  }

  const existing = new Set(
    (graph?.dependencies || []).map(depId).concat([task.id]),
  );
  const candidates = view.tasks
    .filter((item) => !existing.has(item.id) && !isArchivedTask(item))
    .sort((a, b) => String(a.title || "").localeCompare(String(b.title || "")));
  if (candidates.length > 0) {
    const select = el("select", {
      class: "input input--sm",
      attrs: { "data-testid": "task-dep-select", "aria-label": t("insp.deps.add") },
    });
    select.appendChild(el("option", { value: "", text: t("insp.deps.pick") }));
    for (const candidate of candidates) {
      select.appendChild(el("option", { value: candidate.id, text: candidate.title || candidate.id }));
    }
    const add = el("button", {
      class: "btn btn--sm",
      type: "button",
      text: t("insp.deps.add"),
      attrs: { "data-testid": "task-dep-add" },
      onClick: async () => {
        error.hidden = true;
        if (!select.value) return;
        add.disabled = true;
        try {
          await addDependencies(view, task.id, [select.value]);
          view.showToast(t("insp.deps.added"));
        } catch (err) {
          showError(err);
        } finally {
          add.disabled = false;
        }
      },
    });
    section.appendChild(el("div", { class: "inline-form" }, [select, add]));
  } else {
    section.appendChild(
      el("p", { class: "muted small", text: t("insp.deps.noneAvailable") }),
    );
  }
  section.appendChild(error);
  return section;
}

function appendRefs(section, label, refs) {
  if (!Array.isArray(refs) || refs.length === 0) return;
  section.appendChild(
    el("div", { class: "dep-refs" }, [
      el("span", { class: "meta-label", text: label }),
      el("span", { class: "dep-ref-list" }, refs.map((ref) =>
        el("span", { class: "dep-ref", text: refLabel(ref) }),
      )),
    ]),
  );
}
