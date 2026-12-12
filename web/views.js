// Single source of truth for the working views: panel/testid, nav label,
// document title, and palette icon. Adding a view means adding an entry here
// plus a panel in index.html.

export const VIEWS = {
  board: {
    panel: "view-board",
    tab: "tab-board",
    title: "app.title.board",
    label: "nav.board",
    icon: "#i-board",
  },
  session: {
    panel: "view-session",
    tab: "tab-session",
    title: "app.title.sessions",
    label: "nav.sessions",
    icon: "#i-session",
  },
  inbox: {
    panel: "view-inbox",
    tab: "tab-inbox",
    title: "app.title.inbox",
    label: "nav.inbox",
    icon: "#i-approval",
  },
  files: {
    panel: "view-files",
    tab: "tab-files",
    title: "app.title.files",
    label: "nav.files",
    icon: "#i-file",
  },
  settings: {
    panel: "view-settings",
    tab: "tab-settings",
    title: "app.title.settings",
    label: "nav.settings",
    icon: "#i-settings",
  },
  admin: {
    panel: "view-admin",
    tab: "tab-admin",
    title: "app.title.admin",
    label: "nav.admin",
    icon: "#i-admin",
  },
};
