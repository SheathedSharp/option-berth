// HTTP routes and checkout saga orchestration for svc-orders.
import { randomUUID } from "node:crypto";

import {
  CONTRACT_VERSION,
  DEFAULT_CURRENCY,
  DEFAULT_PRIORITY,
  NATS_SUBJECTS,
} from "../../../packages/js-contracts/generated.mjs";
import { natsInfo, pgQuery } from "../../../packages/js-kit/clients.mjs";
import { healthOf, readJSON, sendJSON } from "../../../packages/js-kit/http.mjs";
import { createMetrics } from "../../../packages/js-kit/metrics.mjs";
import { createOrderSaga } from "../domain/saga.mjs";
import { buildOutboxEventPayload } from "../repository/orders.mjs";
import { SUPPORTED_PROMO_CODES, normalizePromo } from "../validators/promo.mjs";

export const SERVICE = "svc-orders";

export async function checkOrderHealth({ pg, nats, clients, buildTag, contractVersion = CONTRACT_VERSION, defaultPriority = DEFAULT_PRIORITY }) {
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
  for (const name of ["identity", "catalog", "pricing", "inventory", "payments"]) {
    try {
      deps[name] = await clients.health(name);
    } catch (error) {
      deps[name] = { ok: false, detail: error.message };
    }
  }
  const failing = Object.entries(deps).filter(([, value]) => !value.ok).map(([key]) => key);
  return {
    status: failing.length === 0 ? 200 : 503,
    payload: {
      ok: failing.length === 0,
      service: SERVICE,
      contract_version: contractVersion,
      build_tag: buildTag,
      default_priority: defaultPriority,
      deps,
    },
  };
}

export async function placeOrder(deps, body) {
  const {
    clients,
    repository,
    buildTag,
    contractVersion = CONTRACT_VERSION,
    defaultCurrency = DEFAULT_CURRENCY,
    defaultPriority = DEFAULT_PRIORITY,
    metrics,
    logger,
    now = () => Date.now(),
  } = deps;

  const promo = normalizePromo(body?.promo_code);
  if (!SUPPORTED_PROMO_CODES.has(promo)) {
    metrics?.increment("orders_rejected", 1, { reason: "promo" });
    return { status: 400, payload: { ok: false, error: "unsupported promo code" } };
  }
  const sku = typeof body?.sku === "string" ? body.sku.trim() : "";
  const qty = Number(body?.qty ?? 1);
  const region = typeof body?.region === "string" ? body.region.trim() : "";
  const priority =
    typeof body?.priority === "string" && body.priority.trim() ? body.priority.trim() : defaultPriority;
  if (!sku || !Number.isInteger(qty) || qty <= 0) {
    metrics?.increment("orders_rejected", 1, { reason: "payload" });
    return { status: 400, payload: { ok: false, error: "invalid sku or qty" } };
  }

  const orderId =
    typeof body?.order_id === "string" && body.order_id.trim()
      ? body.order_id.trim()
      : `ord_${randomUUID().replaceAll("-", "").slice(0, 16)}`;
  const saga = createOrderSaga({ orderId, sku, qty, now });

  // Step 1: identity token mint + verify.
  let identity;
  try {
    identity = await clients.mintAndVerify("checkout-saga");
  } catch (error) {
    saga.fail(error.message);
    metrics?.increment("checkout_failures", 1, { stage: "identity" });
    logger?.(SERVICE, "WARN", "identity step failed", {
      order_id: orderId, error: error.message, stage: "identity",
    });
    const message = error.message === "identity token invalid" ? "identity token invalid" : "identity unavailable";
    return { status: 503, payload: { ok: false, error: message }, saga: saga.snapshot() };
  }
  const requestId = `ord-${orderId}`;

  // Step 2: pricing quote.
  let quoteResponse;
  try {
    quoteResponse = await clients.quote({ sku, qty, promoCode: promo, region, priority }, requestId);
  } catch (error) {
    saga.fail(error.message);
    metrics?.increment("checkout_failures", 1, { stage: "pricing" });
    return { status: 502, payload: { ok: false, error: "pricing unavailable" }, saga: saga.snapshot() };
  }
  if (quoteResponse.status !== 200) {
    saga.fail(`pricing status ${quoteResponse.status}`);
    metrics?.increment("checkout_failures", 1, { stage: "pricing" });
    return {
      status: quoteResponse.status >= 400 ? quoteResponse.status : 502,
      payload: quoteResponse.body,
      saga: saga.snapshot(),
    };
  }
  const quote = quoteResponse.body;

  // Step 3: inventory reservation.
  let reserve;
  try {
    reserve = await clients.reserve({ sku, qty, orderId }, requestId);
  } catch (error) {
    saga.fail(error.message);
    metrics?.increment("checkout_failures", 1, { stage: "inventory" });
    return { status: 502, payload: { ok: false, error: "inventory reserve failed" }, saga: saga.snapshot() };
  }
  if (reserve.status === 409) {
    saga.fail("insufficient stock");
    metrics?.increment("checkout_failures", 1, { stage: "inventory" });
    return { status: 409, payload: reserve.body, saga: saga.snapshot() };
  }
  if (reserve.status !== 200) {
    saga.fail(`inventory status ${reserve.status}`);
    metrics?.increment("checkout_failures", 1, { stage: "inventory" });
    return { status: 502, payload: { ok: false, error: "inventory reserve failed" }, saga: saga.snapshot() };
  }
  saga.transition("reserved", reserve.body?.reserved ?? "stock reserved");

  // Step 4: payment authorization.
  const idempotencyKey = `pay-${orderId}`;
  let payment;
  try {
    payment = await clients.authorizePayment({
      orderRef: orderId,
      amountCents: quote.total_cents,
      currency: quote.currency || defaultCurrency,
      idempotencyKey,
    }, requestId);
  } catch (error) {
    saga.fail(error.message);
    await safeRelease(clients, orderId, requestId);
    metrics?.increment("checkout_failures", 1, { stage: "payments" });
    return { status: 502, payload: { ok: false, error: "payment authorize failed" }, saga: saga.snapshot() };
  }
  if (payment.status < 200 || payment.status >= 300) {
    saga.fail(`payment status ${payment.status}`);
    await safeRelease(clients, orderId, requestId);
    metrics?.increment("checkout_failures", 1, { stage: "payments" });
    return { status: 502, payload: { ok: false, error: "payment authorize failed" }, saga: saga.snapshot() };
  }
  saga.transition("authorized", payment.body?.payment_id ?? "payment authorized");

  // Step 5: persist order and outbox event in one transaction.
  const eventPayload = buildOutboxEventPayload({
    orderId, sku, qty, priority, totalCents: Number(quote.total_cents), contractVersion,
  });
  const orderRecord = {
    orderId,
    sku,
    qty,
    promoCode: promo,
    subtotalCents: Number(quote.subtotal_cents),
    discountCents: Number(quote.discount_cents),
    taxCents: Number(quote.tax_cents),
    totalCents: Number(quote.total_cents),
    currency: quote.currency || defaultCurrency,
    priority,
    paymentId: payment.body?.payment_id ?? "",
  };
  try {
    await repository.insertOrderWithOutbox(orderRecord, eventPayload, buildTag);
  } catch (error) {
    saga.fail(error.message);
    await safeRelease(clients, orderId, requestId);
    metrics?.increment("checkout_failures", 1, { stage: "persist" });
    logger?.(SERVICE, "ERROR", "order persist failed", { order_id: orderId, error: error.message });
    return { status: 503, payload: { ok: false, error: "order persist failed" }, saga: saga.snapshot() };
  }
  saga.transition("confirmed", "order persisted and outbox queued");
  metrics?.increment("orders_created", 1);
  logger?.(SERVICE, "INFO", "order_created", {
    order_id: orderId, sku, qty, total_cents: orderRecord.totalCents, payment_id: orderRecord.paymentId,
  });

  return {
    status: 201,
    payload: {
      ok: true,
      id: orderId,
      order_id: orderId,
      sku,
      qty,
      promo_code: promo,
      subtotal_cents: orderRecord.subtotalCents,
      discount_cents: orderRecord.discountCents,
      tax_cents: orderRecord.taxCents,
      total_cents: orderRecord.totalCents,
      currency: orderRecord.currency,
      priority,
      status: "created",
      contract_version: contractVersion,
      build_tag: buildTag,
      payment_id: orderRecord.paymentId,
      identity_kid: identity.kid,
    },
    saga: saga.snapshot(),
  };
}

async function safeRelease(clients, orderId, requestId) {
  try {
    await clients.releaseReservation({ orderId }, requestId);
  } catch {
    // Compensation is best-effort; the primary failure response is preserved.
  }
}

export function createOrdersHandler({
  clients,
  repository,
  buildTag = "v2",
  contractVersion = CONTRACT_VERSION,
  defaultCurrency = DEFAULT_CURRENCY,
  defaultPriority = DEFAULT_PRIORITY,
  metrics = createMetrics(SERVICE),
  healthCheck = null,
  logger = null,
  now = Date.now,
  clock = () => performance.now(),
}) {
  const deps = {
    clients, repository, buildTag, contractVersion, defaultCurrency, defaultPriority, metrics, logger, now,
  };
  const healthFn = healthCheck ?? (() => checkOrderHealth({ pg: repository.pgConfig, nats: null, clients, buildTag }));
  return async function handleOrders(req, res, url) {
    const started = clock();
    try {
      if (req.method === "GET" && url.pathname === "/health") {
        const { status, payload } = await healthFn();
        sendJSON(res, status, payload);
        return;
      }
      if (req.method === "GET" && url.pathname === "/metrics") {
        sendJSON(res, 200, {
          ok: true,
          service: SERVICE,
          build_tag: buildTag,
          metrics: metrics.snapshot(),
          circuits: clients.breakerSnapshot?.() ?? {},
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/orders") {
        try {
          const orders = await repository.listOrders();
          sendJSON(res, 200, { ok: true, orders });
        } catch (error) {
          sendJSON(res, 503, { ok: false, error: error.message });
        }
        return;
      }
      if (req.method === "GET" && url.pathname.startsWith("/orders/")) {
        const orderId = decodeURIComponent(url.pathname.slice("/orders/".length));
        if (!orderId || orderId.includes("/")) {
          sendJSON(res, 404, { ok: false, error: "not found" });
          return;
        }
        try {
          const order = await repository.getOrder(orderId);
          if (!order) {
            sendJSON(res, 404, { ok: false, error: "order not found" });
            return;
          }
          sendJSON(res, 200, { ok: true, order });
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
          metrics.increment("orders_rejected", 1, { reason: "invalid_json" });
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        const result = await placeOrder(deps, body);
        sendJSON(res, result.status, result.payload);
        return;
      }
      sendJSON(res, 404, { ok: false, path: url.pathname });
    } finally {
      metrics.observe("request_latency_ms", clock() - started);
    }
  };
}

export { NATS_SUBJECTS };
