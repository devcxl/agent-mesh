// Catalog integrity + runtime unit tests for web/i18n.
//
// Run with: node --test web/i18n/catalog_test.mjs
//
// The catalogs are plain ES modules, and web/i18n/package.json marks the
// directory as ESM, so Node can import them directly without a bundler.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import en from "./en.js";
import zhCN from "./zh-CN.js";
import {
  DEFAULT_LOCALE,
  LOCALE_STORAGE_KEY,
  formatDate,
  formatNumber,
  formatRelativeTime,
  getLocale,
  hasKey,
  resolveLocale,
  setLocale,
  t,
  tn,
} from "./index.js";

const HERE = dirname(fileURLToPath(import.meta.url));
const CATALOGS = { en, "zh-CN": zhCN };

function keysOf(catalog) {
  return Object.keys(catalog);
}

function readCatalogSource(name) {
  return readFileSync(join(HERE, name), "utf8");
}

// duplicateKeys scans the source text for top-level `"key":` entries. Object
// literals silently keep the last duplicate, so the text is the only place the
// mistake is observable.
function duplicateKeys(source) {
  const seen = new Set();
  const duplicates = [];
  for (const line of source.split("\n")) {
    const match = line.match(/^\s*"([^"]+)"\s*:/);
    if (!match) continue;
    const key = match[1];
    if (seen.has(key)) duplicates.push(key);
    else seen.add(key);
  }
  return duplicates;
}

test("catalogs expose the same key set", () => {
  const enKeys = new Set(keysOf(en));
  const zhKeys = new Set(keysOf(zhCN));
  const missingInZh = [...enKeys].filter((key) => !zhKeys.has(key));
  const missingInEn = [...zhKeys].filter((key) => !enKeys.has(key));
  assert.deepEqual(missingInZh, [], `keys missing in zh-CN.js: ${missingInZh.join(", ")}`);
  assert.deepEqual(missingInEn, [], `keys missing in en.js: ${missingInEn.join(", ")}`);
  assert.equal(enKeys.size, zhKeys.size);
  assert.ok(enKeys.size > 100, `expected a full catalog, got ${enKeys.size} keys`);
});

test("catalogs contain no empty values", () => {
  for (const [locale, catalog] of Object.entries(CATALOGS)) {
    for (const [key, value] of Object.entries(catalog)) {
      assert.equal(typeof value, "string", `${locale}:${key} must be a string`);
      assert.notEqual(value.trim(), "", `${locale}:${key} must not be empty`);
    }
  }
});

test("catalogs contain no duplicate keys", () => {
  for (const file of ["en.js", "zh-CN.js"]) {
    assert.deepEqual(duplicateKeys(readCatalogSource(file)), [], `${file} has duplicate keys`);
  }
});

test("plural entries declare both forms", () => {
  const pluralBases = new Set();
  for (const key of keysOf(en)) {
    const match = key.match(/^(.*)\.(one|other)$/);
    if (match) pluralBases.add(match[1]);
  }
  assert.ok(pluralBases.size >= 2, "expected plural bases such as board.stats.tasks");
  for (const base of pluralBases) {
    for (const locale of Object.keys(CATALOGS)) {
      assert.ok(`${base}.one` in CATALOGS[locale], `${locale} is missing ${base}.one`);
      assert.ok(`${base}.other` in CATALOGS[locale], `${locale} is missing ${base}.other`);
    }
  }
});

test("resolveLocale follows storage, then navigator languages, then en", () => {
  const storageWith = (value) => ({ getItem: (key) => (key === LOCALE_STORAGE_KEY ? value : null) });

  assert.equal(resolveLocale({ storage: storageWith("zh-CN"), languages: ["en-US"] }), "zh-CN");
  assert.equal(resolveLocale({ storage: storageWith("en"), languages: ["zh-CN"] }), "en");
  assert.equal(resolveLocale({ storage: storageWith(null), languages: ["zh-Hans-CN"] }), "zh-CN");
  assert.equal(resolveLocale({ storage: storageWith(null), languages: ["zh-TW", "en"] }), "zh-CN");
  assert.equal(resolveLocale({ storage: storageWith(null), languages: ["en-GB"] }), "en");
  assert.equal(resolveLocale({ storage: storageWith(null), languages: ["fr-FR"] }), DEFAULT_LOCALE);
  assert.equal(resolveLocale({ storage: storageWith(null), languages: [] }), DEFAULT_LOCALE);
  assert.equal(
    resolveLocale({ storage: storageWith(null), languages: [], language: "zh-CN" }),
    "zh-CN",
  );
  // A browser with storage disabled (getItem throws) must not break boot.
  const throwingStorage = {
    getItem() {
      throw new Error("storage disabled");
    },
  };
  assert.equal(resolveLocale({ storage: throwingStorage, languages: ["zh-CN"] }), "zh-CN");
  assert.equal(resolveLocale({ storage: null, languages: ["en-US"] }), "en");
});

test("t interpolates, falls back to en, and returns the key when unknown", () => {
  setLocale("en");
  assert.equal(t("nav.board"), "Board");
  assert.equal(t("board.stats.tasks.one", { count: "1" }), "1 task");

  setLocale("zh-CN");
  assert.equal(getLocale(), "zh-CN");
  assert.equal(t("nav.board"), "看板");

  const originalWarn = console.warn;
  const warnings = [];
  console.warn = (message) => warnings.push(String(message));
  try {
    assert.equal(t("does.not.exist"), "does.not.exist");
    assert.equal(t("does.not.exist"), "does.not.exist");
  } finally {
    console.warn = originalWarn;
  }
  assert.equal(warnings.length, 1, "unknown keys warn exactly once");

  setLocale("en");
  assert.equal(getLocale(), "en");
});

test("tn selects English plural forms and the single Chinese form", () => {
  setLocale("en");
  assert.equal(tn("board.stats.tasks", 1), "1 task");
  assert.equal(tn("board.stats.tasks", 2), "2 tasks");
  assert.equal(tn("board.stats.columns", 5), "5 columns");

  setLocale("zh-CN");
  assert.equal(tn("board.stats.tasks", 1), "1 个任务");
  assert.equal(tn("board.stats.tasks", 3), "3 个任务");

  setLocale("en");
});

test("hasKey and formatters use the loaded locale", () => {
  setLocale("en");
  assert.equal(hasKey("nav.inbox"), true);
  assert.equal(hasKey("nav.nope"), false);
  assert.equal(formatNumber(1234.5, { maximumFractionDigits: 0 }), "1,235");
  assert.match(formatDate("2026-01-02T03:04:00Z"), /\d/);
  assert.equal(formatRelativeTime(new Date().toISOString()), "just now");
  assert.equal(formatRelativeTime(""), "");

  setLocale("zh-CN");
  assert.equal(tn("board.stats.tasks", 2), "2 个任务");
  setLocale("en");
});
