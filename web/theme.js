// Theme controller: explicit light/dark or "system" (follows the device).
//
// The resolved value lands on <html data-theme="light|dark">; the choice itself
// lands on data-theme-choice so settings can render the right segment. The
// early theme-init.js script applies the same resolution before first paint.

export const THEME_STORAGE_KEY = "agentmesh.theme";
export const THEME_CHOICES = ["system", "light", "dark"];

let choice = "system";
let query = null;
let booted = false;

function readStoredChoice() {
  try {
    const value = window.localStorage.getItem(THEME_STORAGE_KEY) || "";
    return THEME_CHOICES.includes(value) ? value : "system";
  } catch {
    return "system";
  }
}

function persist(value) {
  try {
    window.localStorage.setItem(THEME_STORAGE_KEY, value);
  } catch {
    // Private mode still gets the in-memory theme.
  }
}

export function getThemeChoice() {
  return choice;
}

export function getResolvedTheme() {
  if (choice === "system") {
    return query && query.matches ? "dark" : "light";
  }
  return choice;
}

export function setTheme(next) {
  choice = THEME_CHOICES.includes(next) ? next : "system";
  persist(choice);
  apply();
  return choice;
}

export function toggleTheme() {
  return setTheme(getResolvedTheme() === "dark" ? "light" : "dark");
}

export function onThemeChange(handler) {
  if (typeof handler !== "function") return () => {};
  const listener = (event) => {
    if (event && event.type === "agentmesh:theme") handler(event.detail);
  };
  document.addEventListener("agentmesh:theme", listener);
  return () => document.removeEventListener("agentmesh:theme", listener);
}

function apply() {
  const resolved = getResolvedTheme();
  const root = document.documentElement;
  root.dataset.theme = resolved;
  root.dataset.themeChoice = choice;
  const colors = { light: "#eef1f4", dark: "#0d1117" };
  document.querySelectorAll('meta[name="theme-color"]').forEach((node) => {
    node.setAttribute("content", colors[resolved] || colors.light);
  });
  document.dispatchEvent(
    new CustomEvent("agentmesh:theme", { detail: { choice, resolved } }),
  );
}

export function initTheme() {
  if (booted) return choice;
  booted = true;
  choice = readStoredChoice();
  if (typeof window.matchMedia === "function") {
    query = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = () => {
      if (choice === "system") apply();
    };
    if (typeof query.addEventListener === "function") {
      query.addEventListener("change", onChange);
    } else if (typeof query.addListener === "function") {
      query.addListener(onChange);
    }
  }
  apply();
  return choice;
}
