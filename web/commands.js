// Command palette command list. Pure-ish: every action is injected so the
// palette itself stays a keyboard/focus component.

import { shortID } from "./dom.js";
import { t } from "./i18n/index.js";
import { VIEWS } from "./views.js";

export function buildCommands({ state, getLocale, getThemeChoice, actions, canAdmin = false }) {
  const commands = [];
  for (const [name, meta] of Object.entries(VIEWS)) {
    if (name === "admin" && !canAdmin) continue;
    commands.push({
      id: `view.${name}`,
      group: t("palette.navigate"),
      label: t(meta.label),
      icon: meta.icon,
      keywords: name,
      hint: name === "inbox" && state.approvals > 0 ? String(state.approvals) : "",
      run: () => actions.switchView(name, { autoWorkspace: true }),
    });
  }
  commands.push({
    id: "action.newTask",
    group: t("palette.actions"),
    label: t("board.newTask"),
    icon: "#i-board",
    keywords: "task create new",
    run: () => actions.createTask?.(),
  });
  commands.push({
    id: "action.refresh",
    group: t("palette.actions"),
    label: t("palette.refresh"),
    icon: "#i-refresh",
    run: () => actions.refreshAll(),
  });
  commands.push({
    id: "action.theme",
    group: t("palette.actions"),
    label: t("palette.theme"),
    icon: "#i-sun",
    hint: t(`settings.${getThemeChoice()}`),
    run: () => actions.toggleTheme(),
  });
  commands.push({
    id: "action.language",
    group: t("palette.actions"),
    label: t("palette.language"),
    icon: "#i-globe",
    hint: getLocale() === "zh-CN" ? "中文" : "English",
    run: () => actions.setLocaleChoice(getLocale() === "en" ? "zh-CN" : "en"),
  });
  commands.push({
    id: "action.signout",
    group: t("palette.actions"),
    label: t("palette.signOut"),
    icon: "#i-lock",
    run: () => actions.signOut(),
  });
  for (const workspace of state.workspaces) {
    const current = workspace.id === state.workspaceId;
    commands.push({
      id: `workspace.${workspace.id}`,
      group: t("palette.workspaces"),
      label: workspace.name || shortID(workspace.id, 10),
      hint: current ? t("palette.current") : shortID(workspace.id, 8),
      dot: current ? "is-accent" : "is-idle",
      run: () => actions.switchWorkspace(workspace.id),
    });
  }
  return commands;
}
