#!/usr/bin/env node
// Serve the built storefront and reverse-proxy /api/* to the store BFF.
// A missing build is a startup failure, not a 404 discovered by a user.

import { access, readFile } from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

import { healthOf, log, logError, proxyRequest, sendJSON, startServer } from "../../libs/js/http.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const distDir = resolve(here, process.env.OUT_DIR || process.env.DIST_DIR || "dist");
const service = "web-store";
const bff = process.env.BFF_STORE_URL;

if (!bff) {
  logError(`FATAL: ${service} requires BFF_STORE_URL in the environment`);
  process.exit(2);
}

let manifest;
try {
  manifest = JSON.parse(await readFile(join(distDir, "manifest.json"), "utf8"));
} catch (error) {
  logError(
    `FATAL: ${service} has no build in ${distDir} (${error.message}); ` +
      "run `node build.mjs` first",
  );
  process.exit(1);
}

try {
  await access(join(distDir, manifest.bundle));
} catch {
  logError(
    `FATAL: ${service} manifest names ${manifest.bundle}, which is not in ${distDir}; ` +
      "rerun `node build.mjs`",
  );
  process.exit(1);
}

const CONTENT_TYPES = new Map([
  [".html", "text/html; charset=utf-8"],
  [".js", "text/javascript; charset=utf-8"],
  [".json", "application/json"],
  [".css", "text/css; charset=utf-8"],
]);

async function sendFile(res, path) {
  const type = CONTENT_TYPES.get(path.slice(path.lastIndexOf("."))) ?? "application/octet-stream";
  try {
    const data = await readFile(path);
    res.writeHead(200, { "Content-Type": type, "Content-Length": data.length, "Cache-Control": "no-store" });
    res.end(data);
  } catch {
    sendJSON(res, 404, { ok: false, service, path });
  }
}

startServer(service, async (req, res, url) => {
  if (req.method === "GET" && url.pathname === "/health") {
    const dependency = await healthOf(bff);
    const payload = { ok: dependency.ok, service, hash: manifest.hash, banner: manifest.banner, bff };
    if (!dependency.ok) payload.error = `bff-store unhealthy (${dependency.detail})`;
    sendJSON(res, dependency.ok ? 200 : 503, payload);
    return;
  }
  if (req.method === "GET" && url.pathname === "/") {
    await sendFile(res, join(distDir, "index.html"));
    return;
  }
  if (req.method === "GET" && url.pathname === "/meta") {
    sendJSON(res, 200, manifest);
    return;
  }
  if (req.method === "GET" && url.pathname.startsWith("/assets/")) {
    const name = url.pathname.slice("/assets/".length);
    if (!/^[A-Za-z0-9._-]+$/.test(name)) {
      sendJSON(res, 404, { ok: false, service, path: url.pathname });
      return;
    }
    await sendFile(res, join(distDir, name));
    return;
  }
  if (url.pathname.startsWith("/api/")) {
    if (req.method !== "GET" && req.method !== "POST") {
      sendJSON(res, 405, { ok: false, service, error: `${req.method} is not proxied` });
      return;
    }
    await proxyRequest(req, res, bff, url);
    return;
  }
  sendJSON(res, 404, { ok: false, service, path: url.pathname });
});

log(`${service} proxying /api/* to ${bff}`);
