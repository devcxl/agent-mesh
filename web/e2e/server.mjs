// Minimal static server for the Web Push browser E2E.
//
// Serves the real `web/` app on http://127.0.0.1:<port> (a trustworthy origin,
// so service workers and Notifications are available) with an SPA fallback and
// a runtime `config.json` carrying a throwaway VAPID *public* key. The matching
// private key is never generated, stored, or used: real push encryption is
// covered by the Hub's Go tests, not this browser suite.

import { createReadStream } from "node:fs";
import { stat } from "node:fs/promises";
import { createServer } from "node:http";
import { dirname, extname, join, normalize, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const WEB_ROOT = resolve(HERE, "..");
const PORT = Number(process.env.WEB_E2E_PORT || 4173);
const HOST = process.env.WEB_E2E_HOST || "127.0.0.1";

// Fixed, well-known P-256 generator point used only as a dummy VAPID public
// key. It is a valid 65-byte uncompressed point so the browser/client key
// checks pass, but this suite never holds a matching private key, never signs a
// VAPID JWT, and never contacts a push service. Real encryption is covered by
// the Hub's Go tests.
const VAPID_PUBLIC_KEY =
  "BGsX0fLhLEJH-Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT-NC4v4af5uO5-tKfA-eFivOM1drMV7Oy7ZAaDe_UfU";

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".webmanifest": "application/manifest+json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
  ".map": "application/json; charset=utf-8",
  ".txt": "text/plain; charset=utf-8",
};

function send(res, status, headers, body) {
  res.writeHead(status, headers);
  if (body !== undefined) res.end(body);
  else res.end();
}

function serveFile(res, pathname, filePath, stats) {
  const type = MIME[extname(filePath).toLowerCase()] || "application/octet-stream";
  const noStore = pathname === "/sw.js" || pathname === "/index.html";
  res.writeHead(200, {
    "Content-Type": type,
    "Content-Length": stats.size,
    "Cache-Control": noStore ? "no-cache" : "public, max-age=60",
    "X-Content-Type-Options": "nosniff",
    "Service-Worker-Allowed": "/",
  });
  createReadStream(filePath).pipe(res);
}

async function handle(req, res) {
  const method = req.method || "GET";
  if (method !== "GET" && method !== "HEAD") {
    send(res, 405, { Allow: "GET, HEAD" });
    return;
  }

  const url = new URL(req.url || "/", `http://${req.headers.host || HOST}`);
  const pathname = decodeURIComponent(url.pathname);

  if (pathname === "/healthz") {
    send(res, 200, { "Content-Type": "application/json" }, JSON.stringify({ ok: true }));
    return;
  }

  if (pathname === "/config.json") {
    const body = `${JSON.stringify({ vapidPublicKey: VAPID_PUBLIC_KEY }, null, 2)}\n`;
    send(
      res,
      200,
      { "Content-Type": MIME[".json"], "Cache-Control": "no-store" },
      method === "HEAD" ? undefined : body,
    );
    return;
  }

  const relative = normalize(pathname).replace(/^([/\\])+/, "");
  const filePath = resolve(join(WEB_ROOT, relative || "index.html"));
  if (filePath !== WEB_ROOT && !filePath.startsWith(WEB_ROOT + sep)) {
    send(res, 403, { "Content-Type": "text/plain; charset=utf-8" }, "forbidden");
    return;
  }

  try {
    const stats = await stat(filePath);
    if (stats.isFile()) {
      serveFile(res, pathname, filePath, stats);
      return;
    }
  } catch {
    // Fall through to the SPA fallback / 404 below.
  }

  // Unknown paths with an extension are missing assets, not deep links.
  if (extname(pathname)) {
    send(res, 404, { "Content-Type": "text/plain; charset=utf-8" }, "not found");
    return;
  }

  const index = join(WEB_ROOT, "index.html");
  const indexStats = await stat(index);
  serveFile(res, "/index.html", index, indexStats);
}

const server = createServer((req, res) => {
  handle(req, res).catch((err) => {
    console.error("e2e server error:", err);
    if (!res.headersSent) send(res, 500, { "Content-Type": "text/plain" }, "internal error");
    else res.end();
  });
});

server.listen(PORT, HOST, () => {
  console.log(`web push e2e server listening on http://${HOST}:${PORT}`);
  console.log(`vapid public key (test-only): ${VAPID_PUBLIC_KEY}`);
});

for (const signal of ["SIGINT", "SIGTERM"]) {
  process.on(signal, () => server.close(() => process.exit(0)));
}
