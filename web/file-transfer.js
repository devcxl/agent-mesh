// Attachment transfer helpers: MIME classification, byte formatting, browser
// SHA-256, progress-reporting PUT, and a hidden-anchor download trigger.
//
// Signed URLs and tokens stay inside this module; callers only see errors.

import { formatNumber } from "./i18n/index.js";

export function mimeOf(attachment) {
  return String(attachment?.mimeType || attachment?.mime_type || "").toLowerCase();
}

export function isPreviewable(attachment) {
  const mime = mimeOf(attachment);
  const name = String(attachment?.filename || "").toLowerCase();
  return mime.startsWith("image/") || mime === "application/pdf" || name.endsWith(".pdf");
}

export function formatBytes(value) {
  const bytes = Number(value);
  if (!Number.isFinite(bytes) || bytes <= 0) return formatNumber(0) + " B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let amount = bytes;
  let unit = 0;
  while (amount >= 1024 && unit < units.length - 1) {
    amount /= 1024;
    unit += 1;
  }
  const digits = unit === 0 || amount >= 100 ? 0 : amount >= 10 ? 1 : 2;
  try {
    return `${formatNumber(amount, { maximumFractionDigits: digits })} ${units[unit]}`;
  } catch {
    return `${amount.toFixed(digits)} ${units[unit]}`;
  }
}

export async function sha256Hex(file) {
  if (!globalThis.crypto?.subtle) throw new Error("SHA-256 is unavailable");
  const buffer = await file.arrayBuffer();
  const digest = await globalThis.crypto.subtle.digest("SHA-256", buffer);
  return [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

// putObject uploads the bytes with XHR so the UI can show real progress. Headers
// come from the Hub; Content-Length is set by the browser and must not be
// replayed manually.
export function putObject(url, headers, file, onProgress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", url, true);
    for (const [name, value] of Object.entries(headers || {})) {
      const lower = name.toLowerCase();
      if (lower === "content-length" || lower === "host") continue;
      try {
        xhr.setRequestHeader(name, String(value));
      } catch {
        // Forbidden headers are ignored; the signed URL still carries the
        // required length and digest in its query string.
      }
    }
    xhr.upload.addEventListener("progress", (event) => {
      if (event.lengthComputable && event.total > 0) onProgress(event.loaded / event.total);
    });
    xhr.addEventListener("load", () => {
      if (xhr.status >= 200 && xhr.status < 300) resolve();
      else reject(new Error(`upload failed (${xhr.status})`));
    });
    xhr.addEventListener("error", () => reject(new Error("upload failed")));
    xhr.addEventListener("abort", () => reject(new Error("upload cancelled")));
    xhr.send(file);
  });
}

export function triggerDownload(url, filename) {
  const anchor = document.createElement("a");
  anchor.href = url;
  if (filename) anchor.download = filename;
  anchor.rel = "noopener noreferrer";
  anchor.hidden = true;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
}
