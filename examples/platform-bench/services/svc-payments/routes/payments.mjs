// HTTP routes for svc-payments: authorization, capture, void, refund, journal.
import { randomUUID } from "node:crypto";

import { natsInfo, natsPublish, pgQuery, pgQuote } from "../../../packages/js-kit/clients.mjs";
import { readJSON, sendJSON } from "../../../packages/js-kit/http.mjs";
import { createMetrics } from "../../../packages/js-kit/metrics.mjs";
import { PaymentError, PaymentLedger } from "../domain/ledger.mjs";

export const SERVICE = "svc-payments";

export async function insertAuthorization(queryFn, pg, record) {
  return queryFn(
    pg,
    "INSERT INTO payment_authorizations (id, order_ref, idempotency_key, amount_cents, currency, status) " +
      `VALUES (${pgQuote(record.id)}, ${pgQuote(record.orderRef)}, ${pgQuote(record.idempotencyKey)}, ` +
      `${Number(record.amountCents)}, ${pgQuote(record.currency)}, 'authorized') ` +
      "ON CONFLICT (idempotency_key) DO NOTHING",
  );
}

export async function findAuthorizationByIdempotency(queryFn, pg, idempotencyKey) {
  const rows = await queryFn(
    pg,
    "SELECT id, order_ref, idempotency_key, amount_cents, currency, status, created_at " +
      `FROM payment_authorizations WHERE idempotency_key = ${pgQuote(idempotencyKey)} LIMIT 1`,
  );
  return rows.length ? rows[0] : null;
}

export async function updateAuthorizationStatus(queryFn, pg, paymentId, status) {
  return queryFn(
    pg,
    `UPDATE payment_authorizations SET status = ${pgQuote(status)} WHERE id = ${pgQuote(paymentId)}`,
  );
}

export async function listAuthorizations(queryFn, pg, limit = 50) {
  const bounded = Math.max(1, Math.min(Number(limit) || 50, 200));
  return queryFn(
    pg,
    "SELECT id, order_ref, idempotency_key, amount_cents, currency, status, created_at " +
      `FROM payment_authorizations ORDER BY created_at DESC LIMIT ${bounded}`,
  );
}

export async function checkPaymentsHealth({ pg, nats, kms }) {
  const deps = {};
  try {
    await pgQuery(pg, "SELECT 1");
    deps.postgres = { ok: true };
  } catch (error) {
    deps.postgres = { ok: false, detail: error.message };
  }
  try {
    const info = await natsInfo(nats);
    deps.nats = { ok: true, detail: info.server_id ?? "nats" };
  } catch (error) {
    deps.nats = { ok: false, detail: error.message };
  }
  const kmsReachable = kms ? await kms.reachable() : false;
  const failing = Object.entries(deps).filter(([, value]) => !value.ok).map(([key]) => key);
  return {
    status: failing.length === 0 ? 200 : 503,
    payload: {
      ok: failing.length === 0,
      service: SERVICE,
      external_kms_reachable: kmsReachable,
      deps,
    },
  };
}

export function createPaymentsHandler({
  pg,
  nats,
  rates,
  ledger = new PaymentLedger(),
  kms = null,
  metrics = createMetrics(SERVICE),
  queryFn = pgQuery,
  publishFn = natsPublish,
  healthCheck = null,
  logger = null,
  paymentIdFactory = () => `pay-${randomUUID().replaceAll("-", "").slice(0, 16)}`,
  clock = () => performance.now(),
}) {
  const healthFn = healthCheck ?? (() => checkPaymentsHealth({ pg, nats, kms }));

  async function authorize(body) {
    const orderRef = String(body?.order_ref ?? "").trim();
    const amount = Number(body?.amount_cents ?? 0);
    const currency = String(body?.currency ?? "USD").toUpperCase();
    const idempotency = String(body?.idempotency_key ?? "").trim();
    if (!orderRef || !Number.isInteger(amount) || amount <= 0 || !idempotency) {
      return { status: 400, payload: { ok: false, service: SERVICE } };
    }
    const paymentId = paymentIdFactory();
    let created = true;
    try {
      await insertAuthorization(queryFn, pg, {
        id: paymentId, orderRef, idempotencyKey: idempotency, amountCents: amount, currency,
      });
      const existing = await findAuthorizationByIdempotency(queryFn, pg, idempotency);
      if (existing && existing.id !== paymentId) {
        created = false;
        const replayed = ledger.getPayment(existing.id) ?? ledger.adoptExisting({
          id: existing.id,
          orderRef: existing.order_ref,
          amountCents: Number(existing.amount_cents),
          currency: existing.currency,
          idempotencyKey: idempotency,
          status: existing.status,
        });
        return {
          status: 201,
          payload: {
            ok: true,
            payment_id: replayed.id,
            status: replayed.status,
            amount_cents: replayed.amountCents,
            idempotent: true,
          },
        };
      }
    } catch (error) {
      metrics.increment("authorize_errors", 1);
      logger?.(SERVICE, "ERROR", "payment authorization persist failed", {
        order_ref: orderRef, error: error.message,
      });
      return { status: 503, payload: { ok: false, service: SERVICE } };
    }
    ledger.authorize({
      orderRef, amountCents: amount, currency, idempotencyKey: idempotency,
      paymentId, paymentIdFactory,
    });
    try {
      await publishFn(nats, "meridian.payments.authorized", JSON.stringify({ payment_id: paymentId, order_ref: orderRef }));
    } catch (error) {
      logger?.(SERVICE, "WARN", "payment event publish failed", {
        payment_id: paymentId, error: error.message, created,
      });
    }
    metrics.increment("authorizations", 1);
    return {
      status: 201,
      payload: { ok: true, payment_id: paymentId, status: "authorized", amount_cents: amount },
    };
  }

  async function capture(body) {
    const paymentId = String(body?.payment_id ?? "").trim();
    if (!paymentId) return { status: 400, payload: { ok: false, service: SERVICE } };
    try {
      const payment = ledger.capture(paymentId, body?.amount_cents ?? null);
      await updateAuthorizationStatus(queryFn, pg, paymentId, "captured");
      metrics.increment("captures", 1);
      return {
        status: 200,
        payload: { ok: true, payment_id: paymentId, status: payment.status, amount_cents: payment.capturedCents },
      };
    } catch (error) {
      return paymentErrorResponse(error);
    }
  }

  async function voidAuthorization(body) {
    const paymentId = String(body?.payment_id ?? "").trim();
    if (!paymentId) return { status: 400, payload: { ok: false, service: SERVICE } };
    try {
      const payment = ledger.void(paymentId);
      await updateAuthorizationStatus(queryFn, pg, paymentId, "voided");
      metrics.increment("voids", 1);
      return { status: 200, payload: { ok: true, payment_id: paymentId, status: payment.status } };
    } catch (error) {
      return paymentErrorResponse(error);
    }
  }

  async function refund(body) {
    const paymentId = String(body?.payment_id ?? "").trim();
    if (!paymentId) return { status: 400, payload: { ok: false, service: SERVICE } };
    try {
      const payment = ledger.refund(paymentId, body?.amount_cents ?? null);
      await updateAuthorizationStatus(queryFn, pg, paymentId, payment.status);
      metrics.increment("refunds", 1);
      return {
        status: 200,
        payload: {
          ok: true, payment_id: paymentId, status: payment.status,
          refunded_cents: payment.refundedCents, amount_cents: payment.amountCents,
        },
      };
    } catch (error) {
      return paymentErrorResponse(error);
    }
  }

  function paymentErrorResponse(error) {
    if (error instanceof PaymentError) {
      return { status: error.status, payload: { ok: false, service: SERVICE, error: error.message, code: error.code } };
    }
    metrics.increment("payment_errors", 1);
    return { status: 503, payload: { ok: false, service: SERVICE } };
  }

  async function readBody(req) {
    try {
      return { body: await readJSON(req), ok: true };
    } catch {
      return { body: null, ok: false };
    }
  }

  return async function handlePayments(req, res, url) {
    const started = clock();
    try {
      if (req.method === "GET" && url.pathname === "/health") {
        const { status, payload } = await healthFn();
        sendJSON(res, status, payload);
        return;
      }
      if (req.method === "GET" && url.pathname === "/rates") {
        sendJSON(res, 200, { ok: true, rates: rates.asDocument() });
        return;
      }
      if (req.method === "POST" && url.pathname === "/convert") {
        const { body, ok } = await readBody(req);
        if (!ok || typeof body !== "object" || body === null) {
          sendJSON(res, 400, { ok: false, service: SERVICE });
          return;
        }
        try {
          const converted = rates.convert(
            Number(body.amount_cents ?? 0), body.from || rates.baseCurrency, body.to || rates.baseCurrency,
          );
          sendJSON(res, 200, {
            ok: true,
            amount_cents: converted,
            from: String(body.from || rates.baseCurrency).toUpperCase(),
            to: String(body.to || rates.baseCurrency).toUpperCase(),
          });
        } catch (error) {
          sendJSON(res, 400, { ok: false, service: SERVICE, error: error.message });
        }
        return;
      }
      if (req.method === "POST" && url.pathname === "/authorize") {
        const { body, ok } = await readBody(req);
        if (!ok || typeof body !== "object" || body === null) {
          sendJSON(res, 400, { ok: false, service: SERVICE });
          return;
        }
        const result = await authorize(body);
        sendJSON(res, result.status, result.payload);
        return;
      }
      if (req.method === "POST" && ["/capture", "/void", "/refund"].includes(url.pathname)) {
        const { body, ok } = await readBody(req);
        if (!ok || typeof body !== "object" || body === null) {
          sendJSON(res, 400, { ok: false, service: SERVICE });
          return;
        }
        let result;
        if (url.pathname === "/capture") result = await capture(body);
        else if (url.pathname === "/void") result = await voidAuthorization(body);
        else result = await refund(body);
        sendJSON(res, result.status, result.payload);
        return;
      }
      if (req.method === "GET" && url.pathname.startsWith("/payments/")) {
        const paymentId = decodeURIComponent(url.pathname.slice("/payments/".length));
        const payment = ledger.getPayment(paymentId);
        if (!payment) {
          sendJSON(res, 404, { ok: false, service: SERVICE });
          return;
        }
        sendJSON(res, 200, { ok: true, payment });
        return;
      }
      if (req.method === "GET" && url.pathname === "/payments") {
        sendJSON(res, 200, { ok: true, payments: ledger.listPayments() });
        return;
      }
      if (req.method === "GET" && url.pathname === "/journal") {
        sendJSON(res, 200, {
          ok: true,
          journal: ledger.journal({
            orderRef: url.searchParams.get("order_ref"),
            paymentId: url.searchParams.get("payment_id"),
          }),
          reconciliation: ledger.reconcile(),
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/metrics") {
        sendJSON(res, 200, {
          ok: true,
          service: SERVICE,
          kms: kms ? kms.status() : null,
          ledger: ledger.stats(),
          reconciliation: ledger.reconcile(),
          metrics: metrics.snapshot(),
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/authorizations") {
        try {
          const rows = await listAuthorizations(queryFn, pg, Number(url.searchParams.get("limit") ?? 50));
          sendJSON(res, 200, { ok: true, authorizations: rows });
        } catch (error) {
          sendJSON(res, 503, { ok: false, service: SERVICE, error: error.message });
        }
        return;
      }
      sendJSON(res, 404, { ok: false, service: SERVICE, path: url.pathname });
    } finally {
      metrics.observe("request_latency_ms", clock() - started);
    }
  };
}
