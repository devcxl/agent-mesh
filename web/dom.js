// Small DOM helpers. Untrusted strings always go through text nodes.

import {
  enumLabel,
  formatDate,
  formatRelativeTime,
  t,
} from "./i18n/index.js";

const SVG_TAGS = new Set([
  "svg",
  "use",
  "g",
  "path",
  "circle",
  "rect",
  "line",
  "polyline",
  "polygon",
  "symbol",
  "defs",
  "title",
]);

export function el(tag, props = {}, children = []) {
  // document.createElement() does not apply the HTML parser's foreign-content
  // rules, so dynamically created SVG tags would stay in the HTML namespace and
  // never render. Use createElementNS for the handful of SVG tags we build.
  const node = SVG_TAGS.has(tag)
    ? document.createElementNS("http://www.w3.org/2000/svg", tag)
    : document.createElement(tag);
  // SVG elements expose read-only animated properties (width, className, …),
  // so property assignment must be replaced by setAttribute for them.
  const isSVG = node.namespaceURI === "http://www.w3.org/2000/svg";
  for (const [key, value] of Object.entries(props || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "class") {
      if (isSVG) node.setAttribute("class", String(value));
      else node.className = String(value);
    } else if (key === "text") {
      node.textContent = String(value);
    } else if (key === "dataset") {
      for (const [dataKey, dataValue] of Object.entries(value)) {
        if (dataValue !== undefined && dataValue !== null) {
          node.dataset[dataKey] = String(dataValue);
        }
      }
    } else if (key === "attrs") {
      for (const [attr, attrValue] of Object.entries(value)) {
        if (attrValue !== undefined && attrValue !== null && attrValue !== false) {
          node.setAttribute(attr, String(attrValue));
        }
      }
    } else if (key.startsWith("on") && typeof value === "function") {
      node.addEventListener(key.slice(2).toLowerCase(), value);
    } else if (isSVG) {
      node.setAttribute(key, String(value));
    } else if (key in node) {
      node[key] = value;
    } else {
      node.setAttribute(key, String(value));
    }
  }
  appendChildren(node, children);
  return node;
}

export function appendChildren(node, children) {
  const list = Array.isArray(children) ? children : [children];
  for (const child of list) {
    if (child === undefined || child === null || child === false) continue;
    if (Array.isArray(child)) appendChildren(node, child);
    else if (child instanceof Node) node.appendChild(child);
    else node.appendChild(document.createTextNode(String(child)));
  }
}

export function clear(node) {
  if (node) node.replaceChildren();
}

export function prettyJSON(value) {
  if (value === undefined || value === null || value === "") return "{}";
  if (typeof value === "string") {
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

export function parseJSONObject(text) {
  const parsed = JSON.parse(text);
  if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(t("inbox.error.argumentsObject"));
  }
  return parsed;
}

export function shortID(value, length = 8) {
  const text = String(value || "");
  if (text.length <= length) return text || "—";
  return text.slice(0, length) + "…";
}

// formatTime / relativeTime delegate to the i18n runtime so locale switches and
// Intl formatting stay in one place.
export function formatTime(value) {
  return formatDate(value);
}

export function relativeTime(value) {
  return formatRelativeTime(value);
}

export function enumName(value, prefix) {
  if (value === undefined || value === null) return "";
  if (typeof value === "number") return `${prefix}${value}`;
  return String(value);
}

export function humanizeEnum(value, prefix) {
  const raw = enumName(value, prefix);
  if (!raw) return "";
  const localized = enumLabel(raw);
  if (localized) return localized;
  const stripped = prefix && raw.startsWith(prefix) ? raw.slice(prefix.length) : raw;
  return stripped
    .toLowerCase()
    .split("_")
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

// colorDot renders a tag swatch without an inline style attribute: the app's
// CSP allows only same-origin styles, and SVG fill is a presentation attribute
// rather than a blocked inline style.
export function colorDot(color, className = "tag-dot") {
  return el("span", { class: className, attrs: { "aria-hidden": "true" } }, [
    el("svg", { width: 8, height: 8, viewBox: "0 0 8 8" }, [
      el("circle", {
        cx: 4,
        cy: 4,
        r: 3.5,
        fill: color || "currentColor",
      }),
    ]),
  ]);
}

export function isUUID(value) {
  return /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(
    String(value || ""),
  );
}
