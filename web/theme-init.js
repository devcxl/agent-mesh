/* Applies the persisted theme before first paint. Classic (not module) script so
 * it runs ahead of deferred modules and avoids a light flash on dark devices.
 * The full controller lives in theme.js. */
(function () {
  "use strict";
  var choice = "system";
  try {
    var stored = window.localStorage.getItem("agentmesh.theme");
    if (stored === "light" || stored === "dark" || stored === "system") choice = stored;
  } catch (error) {
    /* Storage disabled; follow the device. */
  }
  var dark = choice === "dark";
  if (choice === "system" && window.matchMedia) {
    dark = window.matchMedia("(prefers-color-scheme: dark)").matches;
  }
  document.documentElement.dataset.theme = dark ? "dark" : "light";
  document.documentElement.dataset.themeChoice = choice;
})();
