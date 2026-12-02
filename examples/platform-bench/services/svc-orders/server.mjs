#!/usr/bin/env node

import { randomUUID } from "node:crypto";
import path from "node:path";
import { fileURLToPath } from "node:url";

import {
  CONTRACT_VERSION,
  DEFAULT_CURRENCY,
  DEFAULT_PRIORITY,
  NATS_SUBJECTS,
} from "../../packages/js-contracts/generated.mjs";
import { natsInfo, pgQuery, pgQuote } from "../../packages/js-kit/clients.mjs";
import { fetchJSON, healthOf, readJSON, sendJSON, startServer } from "../../packages/js-kit/http.mjs";

const service = "svc-orders";
const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));
const BUILD_TAG = process.env.ORDERS_BUILD_TAG || "v2";

const SUPPORTED_PROMO_CODES = new Set(["", "PROMO_SAVE10"]);

function required(name) {
  const value = process.env[name];
  if (!value) {
    process.stderr.write(
      JSON.stringify({ level: "ERROR", service, msg: `${name} is required`, code: "missing_env" }) + "\n",
    );
    process.exit(2);
  }
  return value.replace(/\/$/, "");
}

const IDENTITY_URL = required("IDENTITY_URL");
const CATALOG_URL = required("CATALOG_URL");
const PRICING_URL = required("PRICING_URL");
const INVENTORY_URL = required("INVENTORY_URL");
const PAYMENTS_URL = required("PAYMENTS_URL");

const PG = {
  host: process.env.PG_HOST ?? "127.0.0.1",
  port: Number(process.env.PG_PORT ?? 5432),
  user: "plat",
  database: process.env.PG_DB ?? "plat_main",
  timeoutMs: 3000,
};
const NATS = {
  host: process.env.NATS_HOST ?? "127.0.0.1",
  port: Number(process.env.NATS_PORT ?? 4222),
  timeoutMs: 2000,
};

async function health() {
  const deps = {};
  try {
    await pgQuery(PG, "SELECT 1");
    deps.postgres = { ok: true };
  } catch (error) {
    deps.postgres = { ok: false, detail: error.message };
  }
  try {
    const info = await natsInfo(NATS);
    deps.nats = { ok: true, detail: info.server_id ?? "nats" };
  } catch (error) {
    deps.nats = { ok: false, detail: error.message };
  }
  for (const [name, base] of [
    ["identity", IDENTITY_URL],
    ["catalog", CATALOG_URL],
    ["pricing", PRICING_URL],
    ["inventory", INVENTORY_URL],
    ["payments", PAYMENTS_URL],
  ]) {
    deps[name] = await healthOf(base);
  }
  const failing = Object.entries(deps).filter(([, v]) => !v.ok).map(([k]) => k);
  return {
    status: failing.length === 0 ? 200 : 503,
    payload: {
      ok: failing.length === 0,
      service,
      contract_version: CONTRACT_VERSION,
      build_tag: BUILD_TAG,
      default_priority: DEFAULT_PRIORITY,
      deps,
    },
  };
}

async function placeOrder(body) {
  const promo = typeof body.promo_code === "string" ? body.promo_code.trim().toUpperCase() : "";
  if (!SUPPORTED_PROMO_CODES.has(promo)) {
    return { status: 400, payload: { ok: false, error: "unsupported promo code" } };
  }
  const sku = typeof body.sku === "string" ? body.sku.trim() : "";
  const qty = Number(body.qty ?? 1);
  const region = typeof body.region === "string" ? body.region.trim() : "";
  const priority =
    typeof body.priority === "string" && body.priority.trim() ? body.priority.trim() : DEFAULT_PRIORITY;
  if (!sku || !Number.isInteger(qty) || qty <= 0) {
    return { status: 400, payload: { ok: false, error: "invalid sku or qty" } };
  }

  const minted = await fetchJSON(`${IDENTITY_URL}/token`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sub: "checkout-saga" }),
    timeoutMs: 3000,
  });
  if (minted.status !== 200 || !minted.body?.token) {
    return { status: 503, payload: { ok: false, error: "identity unavailable" } };
  }
  const verified = await fetchJSON(`${IDENTITY_URL}/verify`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ token: minted.body.token }),
    timeoutMs: 3000,
  });
  if (verified.status !== 200 || !verified.body?.valid) {
    return { status: 503, payload: { ok: false, error: "identity token invalid" } };
  }

  const quoteRes = await fetchJSON(`${PRICING_URL}/quote`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sku, qty, promo_code: promo, region }),
    timeoutMs: 3000,
  });
  if (quoteRes.status !== 200) {
    return { status: quoteRes.status >= 400 ? quoteRes.status : 502, payload: quoteRes.body };
  }
  const quote = quoteRes.body;

  const orderId =
    typeof body.order_id === "string" && body.order_id.trim()
      ? body.order_id.trim()
      : `ord_${randomUUID().replaceAll("-", "").slice(0, 16)}`;

  const reserve = await fetchJSON(`${INVENTORY_URL}/reserve`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sku, qty, order_id: orderId }),
    timeoutMs: 3000,
  });
  if (reserve.status === 409) {
    return { status: 409, payload: reserve.body };
  }
  if (reserve.status !== 200) {
    return { status: 502, payload: { ok: false, error: "inventory reserve failed" } };
  }

  const payment = await fetchJSON(`${PAYMENTS_URL}/authorize`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      order_ref: orderId,
      amount_cents: quote.total_cents,
      currency: quote.currency || DEFAULT_CURRENCY,
      idempotency_key: `pay-${orderId}`,
    }),
    timeoutMs: 3000,
  });
  if (payment.status < 200 || payment.status >= 300) {
    return { status: 502, payload: { ok: false, error: "payment authorize failed" } };
  }

  await pgQuery(
    PG,
    "INSERT INTO orders (id, sku, qty, promo_code, subtotal_cents, discount_cents, tax_cents, total_cents, " +
      "currency, priority, status, contract_version, build_tag, payment_id) VALUES (" +
      `${pgQuote(orderId)}, ${pgQuote(sku)}, ${qty}, ${pgQuote(promo)}, ${Number(quote.subtotal_cents)}, ` +
      `${Number(quote.discount_cents)}, ${Number(quote.tax_cents)}, ${Number(quote.total_cents)}, ` +
      `${pgQuote(quote.currency || DEFAULT_CURRENCY)}, ${pgQuote(priority)}, 'created', ` +
      `${pgQuote(CONTRACT_VERSION)}, ${pgQuote(BUILD_TAG)}, ${pgQuote(payment.body.payment_id ?? "")})`,
  );

  const eventPayload = JSON.stringify({
    order_id: orderId,
    sku,
    qty,
    priority,
    total_cents: quote.total_cents,
    contract_version: CONTRACT_VERSION,
  });
  await pgQuery(
    PG,
    `INSERT INTO outbox_events (subject, payload) VALUES (${pgQuote(NATS_SUBJECTS.orders_created)}, ${pgQuote(eventPayload)})`,
  );

  return {
    status: 201,
    payload: {
      ok: true,
      id: orderId,
      order_id: orderId,
      sku,
      qty,
      promo_code: promo,
      subtotal_cents: Number(quote.subtotal_cents),
      discount_cents: Number(quote.discount_cents),
      tax_cents: Number(quote.tax_cents),
      total_cents: Number(quote.total_cents),
      currency: quote.currency || DEFAULT_CURRENCY,
      priority,
      status: "created",
      contract_version: CONTRACT_VERSION,
      build_tag: BUILD_TAG,
      payment_id: payment.body.payment_id,
    },
  };
}

async function listOrders() {
  const rows = await pgQuery(
    PG,
    "SELECT id, sku, qty, promo_code, subtotal_cents, discount_cents, tax_cents, total_cents, currency, " +
      "priority, status, payment_id, created_at FROM orders ORDER BY created_at DESC LIMIT 50",
  );
  return rows.map((row) => ({
    id: row.id,
    order_id: row.id,
    sku: row.sku,
    qty: Number(row.qty),
    promo_code: row.promo_code,
    subtotal_cents: Number(row.subtotal_cents),
    discount_cents: Number(row.discount_cents),
    tax_cents: Number(row.tax_cents),
    total_cents: Number(row.total_cents),
    currency: row.currency,
    priority: row.priority,
    status: row.status,
    payment_id: row.payment_id,
    created_at: row.created_at,
  }));
}

startServer(
  service,
  async (req, res, url) => {
    if (req.method === "GET" && url.pathname === "/health") {
      const { status, payload } = await health();
      sendJSON(res, status, payload);
      return;
    }
    if (req.method === "GET" && url.pathname === "/orders") {
      try {
        sendJSON(res, 200, { ok: true, orders: await listOrders() });
      } catch (error) {
        sendJSON(res, 503, { ok: false, error: error.message });
      }
      return;
    }
    if (req.method === "POST" && url.pathname === "/orders") {
      let body;
      try {
        body = await readJSON(req);
      } catch {
        sendJSON(res, 400, { ok: false, error: "invalid json" });
        return;
      }
      const result = await placeOrder(body);
      sendJSON(res, result.status, result.payload);
      return;
    }
    sendJSON(res, 404, { ok: false, path: url.pathname });
  },
  { root: benchRoot },
);