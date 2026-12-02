#!/usr/bin/env node

import { randomUUID } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { natsInfo, natsPublish, pgQuery, pgQuote } from "../../packages/js-kit/clients.mjs";
import { readJSON, sendJSON, startServer, tcpOpen } from "../../packages/js-kit/http.mjs";
import { logEvent } from "../../packages/js-kit/logging.mjs";

const service = "svc-payments";
const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));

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

const ratesRel = process.env.RATES_FILE || "config/rates.json";
const ratesPath = path.isAbsolute(ratesRel) ? ratesRel : path.join(benchRoot, ratesRel);

function loadRates() {
  try {
    const doc = JSON.parse(fs.readFileSync(ratesPath, "utf8"));
    if (!doc || typeof doc.fx !== "object" || typeof doc.card_fee_bps !== "number") {
      throw new Error("invalid shape");
    }
    return doc;
  } catch {
    logEvent(service, "ERROR", "rates file missing or invalid", { code: "E_RATES_MISSING" });
    process.exit(2);
  }
}

const rates = loadRates();
const kmsPort = process.env.KMS_PORT ? Number(process.env.KMS_PORT) : null;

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
  const kmsReachable = kmsPort ? await tcpOpen("127.0.0.1", kmsPort) : false;
  const failing = Object.entries(deps).filter(([, v]) => !v.ok).map(([k]) => k);
  return {
    status: failing.length === 0 ? 200 : 503,
    payload: {
      ok: failing.length === 0,
      service,
      external_kms_reachable: kmsReachable,
      deps,
    },
  };
}

async function authorize(body) {
  const orderRef = String(body.order_ref ?? "").trim();
  const amount = Number(body.amount_cents ?? 0);
  const currency = String(body.currency ?? "USD");
  const idempotency = String(body.idempotency_key ?? "").trim();
  if (!orderRef || amount <= 0 || !idempotency) {
    return { status: 400, payload: { ok: false, service } };
  }
  const paymentId = `pay-${randomUUID().replaceAll("-", "").slice(0, 16)}`;
  await pgQuery(
    PG,
    `INSERT INTO payment_authorizations (id, order_ref, idempotency_key, amount_cents, currency, status) ` +
      `VALUES (${pgQuote(paymentId)}, ${pgQuote(orderRef)}, ${pgQuote(idempotency)}, ${amount}, ${pgQuote(currency)}, 'authorized') ` +
      "ON CONFLICT (idempotency_key) DO NOTHING",
  );
  await natsPublish(NATS, "meridian.payments.authorized", JSON.stringify({ payment_id: paymentId, order_ref: orderRef }));
  return {
    status: 201,
    payload: { ok: true, payment_id: paymentId, status: "authorized", amount_cents: amount },
  };
}

startServer(
  service,
  async (req, res, url) => {
    if (req.method === "GET" && url.pathname === "/health") {
      const { status, payload } = await health();
      sendJSON(res, status, payload);
      return;
    }
    if (req.method === "POST" && url.pathname === "/authorize") {
      let body;
      try {
        body = await readJSON(req);
      } catch {
        sendJSON(res, 400, { ok: false, service });
        return;
      }
      const result = await authorize(body);
      sendJSON(res, result.status, result.payload);
      return;
    }
    sendJSON(res, 404, { ok: false, service, path: url.pathname });
  },
  { root: benchRoot, metadata: { card_fee_bps: rates.card_fee_bps } },
);