#!/usr/bin/env node

import path from "node:path";
import { fileURLToPath } from "node:url";

import { redisCmd } from "../../packages/js-kit/clients.mjs";
import { fetchJSON, healthOf, readJSON, sendJSON, startServer } from "../../packages/js-kit/http.mjs";

const service = "bff-store";
const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));

function required(name) {
  const value = process.env[name];
  if (!value) {
    process.exit(2);
  }
  return value.replace(/\/$/, "");
}

const IDENTITY_URL = required("IDENTITY_URL");
const CATALOG_URL = required("CATALOG_URL");
const PRICING_URL = required("PRICING_URL");
const ORDERS_URL = required("ORDERS_URL");
const REDIS = {
  host: process.env.REDIS_HOST ?? "127.0.0.1",
  port: Number(process.env.REDIS_PORT ?? 6379),
  timeoutMs: 1500,
};

async function deps() {
  const out = {
    identity: await healthOf(IDENTITY_URL),
    catalog: await healthOf(CATALOG_URL),
    pricing: await healthOf(PRICING_URL),
    orders: await healthOf(ORDERS_URL),
  };
  try {
    out.redis = { ok: (await redisCmd(REDIS, "PING")) === "PONG" };
  } catch (error) {
    out.redis = { ok: false, detail: error.message };
  }
  return out;
}

startServer(
  service,
  async (req, res, url) => {
    if (req.method === "GET" && url.pathname === "/health") {
      const report = await deps();
      const failing = Object.entries(report).filter(([, v]) => !v.ok).map(([k]) => k);
      sendJSON(res, failing.length === 0 ? 200 : 503, { ok: failing.length === 0, service, deps: report });
      return;
    }
    if (req.method === "GET" && url.pathname === "/api/storefront") {
      const catalog = await fetchJSON(`${CATALOG_URL}/items`);
      const orders = await fetchJSON(`${ORDERS_URL}/orders`);
      if (catalog.status !== 200) {
        sendJSON(res, 502, { ok: false, service });
        return;
      }
      sendJSON(res, 200, {
        ok: true,
        items: catalog.body.items ?? [],
        recent_orders: orders.body.orders ?? [],
        flags: catalog.body.flags ?? {},
      });
      return;
    }
    if (req.method === "POST" && url.pathname === "/api/quote") {
      const body = await readJSON(req);
      const upstream = await fetchJSON(`${PRICING_URL}/quote`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      sendJSON(res, upstream.status, upstream.body);
      return;
    }
    if (req.method === "POST" && url.pathname === "/api/checkout") {
      const body = await readJSON(req);
      const upstream = await fetchJSON(`${ORDERS_URL}/orders`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      sendJSON(res, upstream.status, upstream.body);
      return;
    }
    if (req.method === "GET" && url.pathname === "/api/orders") {
      const upstream = await fetchJSON(`${ORDERS_URL}/orders`);
      sendJSON(res, upstream.status, upstream.body);
      return;
    }
    sendJSON(res, 404, { ok: false, path: url.pathname });
  },
  { root: benchRoot },
);