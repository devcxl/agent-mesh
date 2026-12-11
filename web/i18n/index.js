// Runtime internationalization for the Agent Mesh web light client.
//
// Dependency-free ES module: locale resolution, flat-key catalogs, plural
// selection, locale-aware date/number formatting, and application of
// `data-i18n` / `data-i18n-attr` markers on the static shell.
//
// Locale resolution order:
//   1. localStorage["agentmesh.locale"]
//   2. navigator.languages / navigator.language (zh* → zh-CN, en* → en)
//   3. "en"
//
// `resolveLocale()` accepts injected storage/languages so it can be exercised
// by Node tests without a browser (see catalog_test.mjs).

import en from "./en.js";
import zhCN from "./zh-CN.js";

export const SUPPORTED_LOCALES = ["zh-CN", "en"];
export const DEFAULT_LOCALE = "en";
export const LOCALE_STORAGE_KEY = "agentmesh.locale";
// LOCALE_PREF_KEY stores the *choice* rather than the resolved locale, so
// "system" can keep following the browser without pinning a language.
export const LOCALE_PREF_KEY = "agentmesh.locale.pref";
export const SYSTEM_LOCALE = "system";

const CATALOGS = { "zh-CN": zhCN, en };

const warnedKeys = new Set();
const listeners = new Set();
const pluralRulesCache = new Map();
const numberFormatCache = new Map();
const dateFormatCache = new Map();
const relativeFormatCache = new Map();

let currentLocale = DEFAULT_LOCALE;
let bootstrapped = false;

// ---------------------------------------------------------------------------
// Locale resolution

// normalizeLocale maps any BCP-47-ish tag onto a supported locale, or "" when
// the tag is not one we ship.
function normalizeLocale(value) {
  const raw = String(value || "")
    .trim()
    .toLowerCase();
  if (!raw) return "";
  if (raw === "zh" || raw.startsWith("zh-") || raw.startsWith("zh_")) return "zh-CN";
  if (raw === "en" || raw.startsWith("en-") || raw.startsWith("en_")) return "en";
  return "";
}

function readNavigatorLanguages() {
  if (typeof navigator === "undefined") return [];
  const languages = Array.isArray(navigator.languages) ? navigator.languages : [];
  const language = navigator.language ? [navigator.language] : [];
  return [...languages, ...language];
}

function safeStorage() {
  try {
    return typeof localStorage !== "undefined" ? localStorage : null;
  } catch {
    return null;
  }
}

function readStoredLocale(storage) {
  try {
    if (!storage || typeof storage.getItem !== "function") return "";
    return storage.getItem(LOCALE_STORAGE_KEY) || "";
  } catch {
    return "";
  }
}

function readStoredPref(storage) {
  try {
    if (!storage || typeof storage.getItem !== "function") return "";
    const value = String(storage.getItem(LOCALE_PREF_KEY) || "").trim();
    if (value === SYSTEM_LOCALE) return SYSTEM_LOCALE;
    return normalizeLocale(value);
  } catch {
    return "";
  }
}

function writeStoredPref(storage, value) {
  try {
    if (!storage || typeof storage.setItem !== "function") return;
    if (value) storage.setItem(LOCALE_PREF_KEY, value);
    else storage.removeItem(LOCALE_PREF_KEY);
  } catch {
    // Storage can be disabled (private mode); the in-memory choice still works.
  }
}

function localeFromLanguages(languages, language) {
  const list = Array.isArray(languages) ? languages : [languages];
  for (const candidate of list) {
    const normalized = normalizeLocale(candidate);
    if (normalized) return normalized;
  }
  if (language !== undefined) {
    const normalized = normalizeLocale(language);
    if (normalized) return normalized;
  }
  return "";
}

/**
 * resolveLocale picks the locale to boot with. A stored explicit choice wins;
 * an explicit "system" preference follows the browser; the legacy locale key is
 * still honoured for older clients. Every input is injectable so the function
 * is testable outside a browser.
 */
export function resolveLocale(options = {}) {
  const storage = options.storage !== undefined ? options.storage : safeStorage();
  const pref = readStoredPref(storage);
  if (pref === SYSTEM_LOCALE) {
    const fromBrowser = localeFromLanguages(
      options.languages !== undefined ? options.languages : readNavigatorLanguages(),
      options.language,
    );
    return fromBrowser || DEFAULT_LOCALE;
  }
  if (pref) return pref;

  const stored = normalizeLocale(readStoredLocale(storage));
  if (stored) return stored;

  const fromBrowser = localeFromLanguages(
    options.languages !== undefined ? options.languages : readNavigatorLanguages(),
    options.language,
  );
  if (fromBrowser) return fromBrowser;
  return DEFAULT_LOCALE;
}

export function getLocale() {
  return currentLocale;
}

export function isSupportedLocale(value) {
  return Boolean(normalizeLocale(value));
}

// ---------------------------------------------------------------------------
// Catalog lookup

function lookup(key, locale) {
  const catalog = CATALOGS[locale];
  if (!catalog || !key) return undefined;
  const value = catalog[key];
  return typeof value === "string" ? value : undefined;
}

function warnOnce(key, message) {
  if (warnedKeys.has(key)) return;
  warnedKeys.add(key);
  console.warn(`[i18n] ${message}`);
}

function resolveKey(key, locale) {
  const local = lookup(key, locale);
  if (local !== undefined) return local;
  const fallback = lookup(key, DEFAULT_LOCALE);
  if (fallback !== undefined) {
    if (locale !== DEFAULT_LOCALE) {
      warnOnce(key, `${key} is missing in ${locale}; using ${DEFAULT_LOCALE}.`);
    }
    return fallback;
  }
  return undefined;
}

function interpolate(template, params) {
  if (!params) return template;
  return template.replace(/\{(\w+)\}/g, (match, name) => {
    const value = params[name];
    return value === undefined || value === null ? match : String(value);
  });
}

export function hasKey(key, locale = currentLocale) {
  return lookup(key, locale) !== undefined || lookup(key, DEFAULT_LOCALE) !== undefined;
}

/** t returns the localized string for `key`, falling back to English then the key. */
export function t(key, params) {
  const template = resolveKey(key, currentLocale);
  if (template === undefined) {
    warnOnce(key, `${key} is not defined in any catalog.`);
    return String(key);
  }
  return interpolate(template, params);
}

function pluralRules(locale) {
  let rules = pluralRulesCache.get(locale);
  if (!rules) {
    rules = new Intl.PluralRules(locale);
    pluralRulesCache.set(locale, rules);
  }
  return rules;
}

/**
 * tn selects the plural form for `count` (Intl.PluralRules) and interpolates
 * `{count}`. Chinese has a single form, so its `.one` and `.other` entries match.
 */
export function tn(key, count, params = {}) {
  const numeric = Number(count);
  const value = Number.isFinite(numeric) ? numeric : 0;
  const category = pluralRules(intlLocale()).select(value);
  const withCount = { ...params, count: formatNumber(value) };
  for (const candidate of [`${key}.${category}`, `${key}.other`, `${key}.one`]) {
    const template = resolveKey(candidate, currentLocale);
    if (template !== undefined) return interpolate(template, withCount);
  }
  return t(key, withCount);
}

/** enumLabel localizes a proto enum value (e.g. "TASK_EVENT_TYPE_MOVED"). */
export function enumLabel(value) {
  const raw = String(value || "")
    .trim()
    .toLowerCase();
  if (!raw) return "";
  const key = `enum.${raw}`;
  return lookup(key, currentLocale) ?? lookup(key, DEFAULT_LOCALE) ?? "";
}

// ---------------------------------------------------------------------------
// Formatting

function intlLocale() {
  return currentLocale;
}

function cached(formatterCache, locale, options, build) {
  const cacheKey = `${locale}|${JSON.stringify(options || {})}`;
  let formatter = formatterCache.get(cacheKey);
  if (!formatter) {
    formatter = build(locale, options);
    formatterCache.set(cacheKey, formatter);
  }
  return formatter;
}

const DATE_OPTIONS = { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" };

export function formatDate(value, options = DATE_OPTIONS) {
  if (!value) return "—";
  const date = value instanceof Date ? value : new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  const formatter = cached(dateFormatCache, intlLocale(), options, (locale, opts) =>
    new Intl.DateTimeFormat(locale, opts),
  );
  return formatter.format(date);
}

export function formatNumber(value, options) {
  const numeric = Number(value);
  if (!Number.isFinite(numeric)) return value === undefined || value === null ? "" : String(value);
  const formatter = cached(numberFormatCache, intlLocale(), options, (locale, opts) =>
    new Intl.NumberFormat(locale, opts),
  );
  return formatter.format(numeric);
}

export function formatRelativeTime(value) {
  if (!value) return "";
  const date = value instanceof Date ? value : new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const delta = date.getTime() - Date.now();
  const abs = Math.abs(delta);
  if (abs < 60000) return t("time.justNow");
  const formatter = cached(
    relativeFormatCache,
    intlLocale(),
    { numeric: "auto" },
    (locale, opts) => new Intl.RelativeTimeFormat(locale, opts),
  );
  const units = [
    ["day", 86400000],
    ["hour", 3600000],
    ["minute", 60000],
  ];
  for (const [unit, ms] of units) {
    if (abs >= ms) return formatter.format(Math.round(delta / ms), unit);
  }
  return t("time.justNow");
}

// ---------------------------------------------------------------------------
// Static shell application

function parseAttrSpec(spec) {
  const pairs = [];
  for (const entry of String(spec || "").split(";")) {
    const separator = entry.indexOf(":");
    if (separator <= 0) continue;
    const attr = entry.slice(0, separator).trim();
    const key = entry.slice(separator + 1).trim();
    if (attr && key) pairs.push([attr, key]);
  }
  return pairs;
}

/** applyStaticTranslations re-renders every data-i18n marker and document metadata. */
export function applyStaticTranslations() {
  if (typeof document === "undefined") return;
  const root = document.documentElement;
  if (root) root.lang = currentLocale;

  for (const node of document.querySelectorAll("[data-i18n]")) {
    const key = node.dataset.i18n;
    if (key) node.textContent = t(key);
  }
  for (const node of document.querySelectorAll("[data-i18n-attr]")) {
    for (const [attr, key] of parseAttrSpec(node.dataset.i18nAttr)) {
      node.setAttribute(attr, t(key));
    }
  }

  const titleKey = root?.dataset.docTitle;
  if (titleKey) document.title = t(titleKey);

  for (const select of document.querySelectorAll("[data-locale-select]")) {
    select.value = currentLocale;
  }
}

/** setDocumentTitle records the active view title key and renders it. */
export function setDocumentTitle(key) {
  if (typeof document === "undefined") return;
  document.documentElement.dataset.docTitle = key;
  document.title = t(key);
}

// ---------------------------------------------------------------------------
// Locale switching

function persistLocale(locale) {
  const storage = safeStorage();
  try {
    storage?.setItem(LOCALE_STORAGE_KEY, locale);
  } catch {
    // Storage can be disabled (private mode); the in-memory locale still works.
  }
}

function persistLocalePref(value) {
  writeStoredPref(safeStorage(), value);
}

/** getLocaleChoice returns "system" or an explicit supported locale. */
export function getLocaleChoice() {
  const pref = readStoredPref(safeStorage());
  if (pref === SYSTEM_LOCALE) return SYSTEM_LOCALE;
  if (pref) return pref;
  return currentLocale;
}

function applyLocale(next) {
  const changed = next !== currentLocale;
  currentLocale = next;
  applyStaticTranslations();
  if (changed) {
    for (const listener of [...listeners]) {
      try {
        listener(next);
      } catch (error) {
        console.error("[i18n] listener failed", error);
      }
    }
  }
  return currentLocale;
}

export function setLocale(locale) {
  const next = normalizeLocale(locale) || DEFAULT_LOCALE;
  persistLocale(next);
  persistLocalePref(next);
  return applyLocale(next);
}

/**
 * setLocaleChoice accepts "system" or a supported locale. "system" resolves the
 * browser language now and re-resolves whenever the browser language changes.
 */
export function setLocaleChoice(choice) {
  if (String(choice || "").toLowerCase() === SYSTEM_LOCALE) {
    persistLocalePref(SYSTEM_LOCALE);
    try {
      safeStorage()?.removeItem(LOCALE_STORAGE_KEY);
    } catch {
      // Ignore storage failures.
    }
    const resolved = resolveLocale({ storage: null });
    return applyLocale(resolved);
  }
  return setLocale(choice);
}

/** onLocaleChange subscribes to locale changes and returns an unsubscribe fn. */
export function onLocaleChange(handler) {
  if (typeof handler !== "function") return () => {};
  listeners.add(handler);
  return () => listeners.delete(handler);
}

function bootstrap() {
  if (bootstrapped) return;
  bootstrapped = true;
  currentLocale = resolveLocale();
  if (typeof document === "undefined") return;
  // When the user follows the browser ("system"), a browser-language change
  // should re-localize without a reload.
  if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
    window.addEventListener("languagechange", () => {
      if (getLocaleChoice() !== SYSTEM_LOCALE) return;
      applyLocale(resolveLocale({ storage: null }));
    });
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", applyStaticTranslations, { once: true });
    return;
  }
  applyStaticTranslations();
}

bootstrap();
