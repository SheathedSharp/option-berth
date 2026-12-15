#!/usr/bin/env node

import { access } from "node:fs/promises";
import { createReadStream } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { healthOf, proxyRequest, sendJSON, startServer } from "../../packages/js-kit/http.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));
const distDir = process.env.OUT_DIR ? path.resolve(process.env.OUT_DIR) : path.join(here, "dist");
const service = "web-admin";
const bff = process.env.BFF_ADMIN_URL;

if (!bff) {
  process.exit(2);
}

try {
  await access(path.join(distDir, "index.html"));
} catch {
  process.exit(1);
}

startServer(
  service,
  async (req, res, url) => {
    if (req.method === "GET" && url.pathname === "/health") {
      const dependency = await healthOf(bff);
      sendJSON(res, dependency.ok ? 200 : 503, { ok: dependency.ok, service });
      return;
    }
    if (req.method === "GET" && url.pathname === "/") {
      res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
      createReadStream(path.join(distDir, "index.html")).pipe(res);
      return;
    }
    if (req.method === "GET" && url.pathname === "/bundle.js") {
      res.writeHead(200, { "Content-Type": "text/javascript; charset=utf-8" });
      createReadStream(path.join(distDir, "bundle.js")).pipe(res);
      return;
    }
    if (req.method === "GET" && (url.pathname === "/manifest.json" || url.pathname === "/meta")) {
      res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
      createReadStream(path.join(distDir, "manifest.json")).pipe(res);
      return;
    }
    if (url.pathname.startsWith("/api/")) {
      await proxyRequest(req, res, bff, url);
      return;
    }
    sendJSON(res, 404, { ok: false, path: url.pathname });
  },
  { root: benchRoot },
);