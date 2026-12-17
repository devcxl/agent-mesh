// Admin console dialogs: create workspace, add member, enroll a device, and
// the shared destructive-action confirmation. Native <dialog> supplies focus
// trapping; every dialog renders server errors inline and keeps secrets in
// text nodes only.

import { describeError } from "./api.js";
import { dialogHead, field, mountDialog, openDialog } from "./dialog-kit.js";
import { el } from "./dom.js";
import { t } from "./i18n/index.js";

export function errorNode(testId) {
  return el("p", {
    class: "inline-error",
    attrs: { "data-testid": testId, role: "alert" },
    hidden: true,
  });
}

export function showError(node, err) {
  if (!node) return;
  // Locally thrown validation Errors carry catalog copy; Connect errors go
  // through describeError so the code mapping stays consistent.
  node.textContent = err && err.name === "Error" ? err.message : describeError(err);
  node.hidden = false;
}

export function clearError(node) {
  if (!node) return;
  node.textContent = "";
  node.hidden = true;
}

export function submitButton(text, testId) {
  return el("button", {
    class: "btn btn--primary",
    type: "submit",
    text,
    attrs: { "data-testid": testId },
  });
}

export function cancelButton(close, testId) {
  return el("button", {
    class: "btn",
    type: "button",
    text: t("common.cancel"),
    attrs: { "data-testid": testId },
    onClick: () => close(),
  });
}

export function foot(cancel, submit) {
  return el("div", { class: "dialog-foot" }, [el("span", { class: "spacer" }), cancel, submit]);
}

export function openCreateWorkspace(view) {
  const { dialog, close } = mountDialog("workspace-create-dialog");
  const name = el("input", {
    class: "input",
    type: "text",
    maxlength: 128,
    autocomplete: "off",
    attrs: { "data-testid": "workspace-create-name", required: "" },
  });
  const description = el("input", {
    class: "input",
    type: "text",
    maxlength: 1000,
    autocomplete: "off",
    attrs: { "data-testid": "workspace-create-description" },
  });
  const mode = el(
    "select",
    { class: "select", attrs: { "data-testid": "workspace-create-mode" } },
    [
      el("option", { value: "team", text: t("admin.workspaces.mode.team") }),
      el("option", { value: "personal", text: t("admin.workspaces.mode.personal") }),
    ],
  );
  const budget = el("input", {
    class: "input",
    type: "text",
    inputmode: "decimal",
    autocomplete: "off",
    placeholder: "100.000000",
    attrs: { "data-testid": "workspace-create-budget" },
  });
  const sessions = el("input", {
    class: "input",
    type: "number",
    min: 1,
    max: 200,
    step: 1,
    value: "10",
    attrs: { "data-testid": "workspace-create-sessions" },
  });
  const error = errorNode("workspace-create-error");
  const submit = submitButton(t("admin.workspaces.create.submit"), "workspace-create-submit");

  const form = el(
    "form",
    {
      class: "dialog-form",
      novalidate: true,
      onSubmit: async (event) => {
        event.preventDefault();
        clearError(error);
        submit.disabled = true;
        try {
          await view.createWorkspace({
            name: name.value.trim(),
            description: description.value.trim(),
            mode: mode.value,
            monthlyBudgetUsd: budget.value.trim(),
            maxConcurrentSessions: Number(sessions.value || 0),
          });
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.workspaces.create.title"), "workspace-create-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.workspaces.create.sub") }),
        field(t("admin.workspaces.create.name"), name),
        field(t("admin.workspaces.create.description"), description),
        field(t("admin.workspaces.create.mode"), mode),
        field(t("admin.workspaces.create.budget"), budget),
        field(t("admin.workspaces.create.sessions"), sessions),
        error,
      ]),
      foot(cancelButton(close, "workspace-create-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, name);
}

export function openAddMember(view) {
  const { dialog, close } = mountDialog("member-add-dialog");
  const identity = el("input", {
    class: "input",
    type: "text",
    maxlength: 320,
    autocomplete: "off",
    placeholder: t("admin.members.add.identityPlaceholder"),
    attrs: { "data-testid": "member-add-identity" },
  });
  const role = el(
    "select",
    { class: "select", attrs: { "data-testid": "member-add-role" } },
    ["admin", "member", "viewer", "owner"].map((value) =>
      el("option", {
        value,
        text: t(`enum.workspace_role_${value}`),
        selected: value === "member",
      }),
    ),
  );
  const error = errorNode("member-add-error");
  const submit = submitButton(t("admin.members.add.submit"), "member-add-submit");

  const form = el(
    "form",
    {
      class: "dialog-form",
      novalidate: true,
      onSubmit: async (event) => {
        event.preventDefault();
        clearError(error);
        submit.disabled = true;
        try {
          await view.addMember({ identity: identity.value.trim(), role: role.value });
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.members.add.title"), "member-add-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.members.add.sub") }),
        field(t("admin.members.add.identity"), identity),
        el("p", { class: "set-note", text: t("admin.members.add.identityHint") }),
        field(t("admin.members.add.role"), role),
        error,
      ]),
      foot(cancelButton(close, "member-add-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, identity);
}

export function openEnrollment(view) {
  const { dialog, close } = mountDialog("enroll-dialog");
  const role = el(
    "select",
    { class: "select", attrs: { "data-testid": "enroll-role" } },
    [
      el("option", { value: "worker_node", text: t("admin.devices.role.worker") }),
      el("option", { value: "mobile_client", text: t("admin.devices.role.mobile") }),
      el("option", { value: "readonly_client", text: t("admin.devices.role.readonly") }),
    ],
  );
  const ttl = el(
    "select",
    { class: "select", attrs: { "data-testid": "enroll-ttl" } },
    [
      ["900", t("admin.devices.enroll.ttl15")],
      ["3600", t("admin.devices.enroll.ttl60")],
      ["86400", t("admin.devices.enroll.ttl1440")],
      ["604800", t("admin.devices.enroll.ttl10080")],
    ].map(([value, text]) => el("option", { value, text })),
  );
  const note = el("input", {
    class: "input",
    type: "text",
    maxlength: 255,
    autocomplete: "off",
    attrs: { "data-testid": "enroll-note" },
  });
  const workspaceList = el("div", {
    class: "admin-checks",
    attrs: { "data-testid": "enroll-workspaces" },
  });
  const fallbackWorkspaces = (typeof view.getState === "function" && view.getState()?.workspaces) || [];
  const rawWorkspaces = view.workspaces && view.workspaces.length ? view.workspaces : fallbackWorkspaces;
  const selectableWorkspaces = rawWorkspaces.filter((ws) => ws.statusKey !== "archived");
  if (selectableWorkspaces.length === 0) {
    workspaceList.appendChild(el("p", { class: "set-note", text: t("admin.workspaces.empty") }));
  }
  for (const ws of selectableWorkspaces) {
    const checkbox = el("input", {
      type: "checkbox",
      value: ws.id,
      checked: ws.id === view.workspaceId,
      attrs: { "data-testid": "enroll-workspace" },
    });
    workspaceList.appendChild(
      el("label", { class: "admin-check" }, [
        checkbox,
        el("span", { text: ws.name || ws.id }),
      ]),
    );
  }
  const error = errorNode("enroll-error");
  const submit = submitButton(t("admin.devices.enroll.submit"), "enroll-submit");

  const form = el(
    "form",
    {
      class: "dialog-form",
      novalidate: true,
      onSubmit: async (event) => {
        event.preventDefault();
        clearError(error);
        const workspaceIds = [
          ...workspaceList.querySelectorAll('input[type="checkbox"]:checked'),
        ].map((node) => node.value);
        if (workspaceIds.length === 0) {
          error.textContent = t("admin.devices.enroll.workspaceRequired");
          error.hidden = false;
          return;
        }
        submit.disabled = true;
        try {
          await view.createEnrollment({
            aclRole: role.value,
            workspaceIds,
            ttlSeconds: Number(ttl.value || 0),
            note: note.value.trim(),
          });
          close();
        } catch (err) {
          showError(error, err);
          submit.disabled = false;
        }
      },
    },
    [
      dialogHead(t("admin.devices.enroll.title"), "enroll-close", close),
      el("div", { class: "dialog-body" }, [
        el("p", { class: "small muted", text: t("admin.devices.enroll.sub") }),
        field(t("admin.devices.enroll.role"), role),
        el("div", { class: "field" }, [
          el("span", { text: t("admin.devices.enroll.workspaces") }),
          workspaceList,
        ]),
        field(t("admin.devices.enroll.ttl"), ttl),
        field(t("admin.devices.enroll.note"), note),
        error,
      ]),
      foot(cancelButton(close, "enroll-cancel"), submit),
    ],
  );

  dialog.appendChild(form);
  openDialog(dialog, role);
}

// confirmAction is the single destructive-action dialog. onConfirm may throw;
// the error stays visible so the user can correct or cancel.
export function confirmAction(view, options) {
  const {
    title,
    body,
    confirmLabel,
    danger = true,
    testId = "confirm-dialog",
    confirmTestId = "confirm-accept",
    onConfirm,
  } = options;
  const { dialog, close } = mountDialog(testId);
  const error = errorNode("confirm-error");
  const accept = el("button", {
    class: `btn ${danger ? "btn--danger" : "btn--primary"}`,
    type: "button",
    text: confirmLabel,
    attrs: { "data-testid": confirmTestId },
    onClick: async (event) => {
      const button = event.currentTarget;
      button.disabled = true;
      clearError(error);
      try {
        await onConfirm();
        close();
      } catch (err) {
        showError(error, err);
        button.disabled = false;
      }
    },
  });

  dialog.appendChild(
    el("div", { class: "dialog-head" }, [
      el("h2", { text: title, attrs: { tabindex: "-1" } }),
      el("button", {
        class: "icon-btn",
        type: "button",
        attrs: { "data-testid": "confirm-close-x", "aria-label": t("common.close") },
        onClick: () => close(),
      }, [
        el("svg", { width: 15, height: 15, attrs: { "aria-hidden": "true" } }, [
          el("use", { attrs: { href: "#i-close" } }),
        ]),
      ]),
    ]),
  );
  dialog.appendChild(el("div", { class: "dialog-body" }, [el("p", { text: body }), error]));
  dialog.appendChild(
    foot(
      cancelButton(close, "confirm-cancel"),
      accept,
    ),
  );

  openDialog(dialog, accept);
}
