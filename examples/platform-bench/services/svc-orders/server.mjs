#!/usr/bin/env node
// Orders: verify a bearer token with auth, price the line from Postgres, write
// the order, then announce it on NATS. The announcement is what the two
// portless workers consume; nothing polls for it.

import { randomUUID } from "node:crypto";

import { natsInfo, natsPublish, pgQuery, pgQuote } from "../../libs/js/clients.mjs";
import {
  fetchJSON,
  healthOf,
  log,
  logError,
  readJSON,
  sendJSON,
  startServer,
} from "../../libs/js/http.mjs";

// A named constant on purpose: a change to the default order priority is a
// one-line diff, and everything that reads it (health, new rows) agrees.
const DEFAULT_ORDER_PRIORITY = "standard";
const BUILD_TAG = process.env.ORDERS_BUILD_TAG || "v2";

const service = "svc-orders";

function required(name) {
  const value = process.env[name];
  if (!value) {
    logError(`FATAL: ${service} requires ${name} in the environment`);
    process.exit(2);
  }
  return value.replace(/\/$/, "");
}

const AUTH_URL = required("AUTH_URL");
const CATALOG_URL = required("CATALOG_URL");
const PG = {
  host: process.env.PG_HOST ?? "127.0.0.1",
  port: Number(process.env.PG_PORT ?? 5432),
  user: "plat",
  database: process.env.PG_DB ?? "plat_main",
  timeoutMs: 2000,
};
const NATS = {
  host: process.env.NATS_HOST ?? "127.0.0.1",
  port: Number(process.env.NATS_PORT ?? 4222),
  timeoutMs: 2000,
};

function bearer(req) {
  const header = req.headers.authorization ?? "";
  const [scheme, value] = header.split(" ");
  return scheme?.toLowerCase() === "bearer" && value ? value : "";
}

async function tokenValid(token) {
  const answer = await fetchJSON(`${AUTH_URL}/verify?token=${encodeURIComponent(token)}`, {
    timeoutMs: 2000,
  });
  return answer.status === 200 && answer.body.valid === true;
}

async function health() {
  const deps = {};
  try {
    await pgQuery(PG, "SELECT 1");
    deps.postgres = { ok: true };
  } catch (error) {
    deps.postgres = { ok: false, detail: `${error.name}: ${error.message}` };
  }
  deps.auth = await healthOf(AUTH_URL);
  deps.catalog = await healthOf(CATALOG_URL);
  try {
    const info = await natsInfo(NATS);
    deps.nats = { ok: true, detail: `server ${info.server_id ?? "unknown"}` };
  } catch (error) {
    deps.nats = { ok: false, detail: `${error.name}: ${error.message}` };
  }
  const failing = Object.entries(deps).filter(([, value]) => !value.ok).map(([name]) => name);
  return {
    status: failing.length === 0 ? 200 : 503,
    payload: {
      ok: failing.length === 0,
      service,
      build_tag: BUILD_TAG,
      default_priority: DEFAULT_ORDER_PRIORITY,
      deps,
      ...(failing.length === 0 ? {} : { failing }),
    },
  };
}

async function createOrder(req) {
  const token = bearer(req);
  if (!token) {
    return { status: 401, payload: { ok: false, service, error: "missing bearer token" } };
  }
  let verified;
  try {
    verified = await tokenValid(token);
  } catch (error) {
    return {
      status: 503,
      payload: { ok: false, service, error: `svc-auth unreachable: ${error.message}` },
    };
  }
  if (!verified) {
    return { status: 401, payload: { ok: false, service, error: "token is not valid" } };
  }

  let body;
  try {
    body = await readJSON(req);
  } catch (error) {
    return { status: 400, payload: { ok: false, service, error: `invalid JSON: ${error.message}` } };
  }
  const sku = typeof body.sku === "string" ? body.sku.trim() : "";
  const qty = Number(body.qty ?? 1);
  const priority =
    typeof body.priority === "string" && body.priority.trim()
      ? body.priority.trim()
      : DEFAULT_ORDER_PRIORITY;
  if (!sku) {
    return { status: 400, payload: { ok: false, service, error: "sku is required" } };
  }
  if (!Number.isInteger(qty) || qty <= 0) {
    return { status: 400, payload: { ok: false, service, error: "qty must be a positive integer" } };
  }

  const priced = await pgQuery(
    PG,
    `SELECT sku, price_cents FROM catalog_items WHERE sku = ${pgQuote(sku)} AND active`,
  );
  if (priced.length === 0) {
    return { status: 404, payload: { ok: false, service, error: `unknown sku ${sku}` } };
  }
  const totalCents = Number(priced[0].price_cents) * qty;
  const id = `ord_${randomUUID().replaceAll("-", "").slice(0, 16)}`;
  await pgQuery(
    PG,
    "INSERT INTO orders (id, sku, qty, priority, total_cents) VALUES " +
      `(${pgQuote(id)}, ${pgQuote(sku)}, ${qty}, ${pgQuote(priority)}, ${totalCents})`,
  );
  await natsPublish(
    NATS,
    "orders.created",
    JSON.stringify({ order_id: id, sku, qty, priority }),
  );
  return {
    status: 201,
    payload: {
      id,
      sku,
      qty,
      priority,
      total_cents: totalCents,
      status: "created",
    },
  };
}

async function listOrders() {
  const rows = await pgQuery(
    PG,
    "SELECT o.id, o.sku, o.qty, o.priority, o.total_cents, o.status, " +
      "COALESCE(r.order_id IS NOT NULL, FALSE) AS fulfilled, o.created_at " +
      "FROM orders o LEFT JOIN fulfillment_receipts r ON r.order_id = o.id " +
      "ORDER BY o.created_at DESC, o.id DESC LIMIT 20",
  );
  return rows.map((row) => ({
    id: row.id,
    sku: row.sku,
    qty: Number(row.qty),
    priority: row.priority,
    total_cents: Number(row.total_cents),
    status: row.status,
    fulfilled: row.fulfilled === "t",
    created_at: row.created_at,
  }));
}

startServer(service, async (req, res, url) => {
  if (req.method === "GET" && url.pathname === "/health") {
    const { status, payload } = await health();
    sendJSON(res, status, payload);
    return;
  }
  if (req.method === "POST" && url.pathname === "/orders") {
    const { status, payload } = await createOrder(req);
    sendJSON(res, status, payload);
    return;
  }
  if (req.method === "GET" && url.pathname === "/orders") {
    try {
      sendJSON(res, 200, { ok: true, service, orders: await listOrders() });
    } catch (error) {
      sendJSON(res, 503, { ok: false, service, error: `postgres: ${error.message}` });
    }
    return;
  }
  sendJSON(res, 404, { ok: false, service, path: url.pathname });
});

log(`${service} default priority ${DEFAULT_ORDER_PRIORITY}`);
