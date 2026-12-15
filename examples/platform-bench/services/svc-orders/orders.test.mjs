import assert from "node:assert/strict";
import { Readable } from "node:stream";
import test from "node:test";

import { CircuitBreaker } from "../../packages/js-kit/circuit.mjs";
import * as money from "../../packages/js-kit/money.mjs";
import * as validation from "../../packages/js-kit/validation.mjs";
import { createDownstreamClients, DownstreamError } from "./clients/downstream.mjs";
import { OrderSaga, SAGA_STEPS, canTransition, createOrderSaga, validateSagaHistory } from "./domain/saga.mjs";
import { OrderRepository, buildOrderInsertSql, buildTransactionalOrderSql } from "./repository/orders.mjs";
import { createOrdersHandler, placeOrder } from "./routes/orders.mjs";
import {
  PROMO_CATALOG,
  SUPPORTED_PROMO_CODES,
  describePromo,
  estimatePromoDiscount,
  isSupportedPromo,
  normalizePromo,
  supportedPromoCodes,
  validatePromoForCheckout,
} from "./validators/promo.mjs";

function fakeReq(body = null, method = "POST") {
  const stream = Readable.from(body === null ? [] : [Buffer.from(typeof body === "string" ? body : JSON.stringify(body))]);
  stream.method = method;
  return stream;
}

function fakeRes() {
  const res = {
    status: 0,
    headers: {},
    raw: "",
    writeHead(status, headers = {}) {
      res.status = status;
      res.headers = headers;
      return res;
    },
    end(chunk = "") {
      res.raw += chunk.toString();
      return res;
    },
    json() {
      return JSON.parse(res.raw);
    },
  };
  return res;
}

function fakeClients(overrides = {}) {
  const calls = [];
  const base = {
    calls,
    async mintAndVerify() {
      calls.push("mintAndVerify");
      return { token: "mer-key.sub.sig", kid: "mer-key-2026-01", sub: "checkout-saga" };
    },
    async quote(payload, requestId) {
      calls.push(["quote", payload, requestId]);
      return {
        status: 200,
        body: {
          ok: true, subtotal_cents: 25800, discount_cents: 2580, tax_cents: 1915,
          total_cents: 25135, currency: "USD",
        },
      };
    },
    async reserve(payload) {
      calls.push(["reserve", payload]);
      return { status: 200, body: { ok: true, available: 48, reserved: 2 } };
    },
    async authorizePayment(payload) {
      calls.push(["authorizePayment", payload]);
      return { status: 201, body: { ok: true, payment_id: "pay_abc", status: "authorized" } };
    },
    async releaseReservation() {
      calls.push("releaseReservation");
      return { status: 200, body: { ok: true } };
    },
    async health(name) {
      return { ok: true, detail: `mock-${name}` };
    },
    breakerSnapshot() {
      return {};
    },
  };
  return { ...base, ...overrides };
}

function fakeRepository(overrides = {}) {
  const calls = [];
  return {
    calls,
    pgConfig: { host: "127.0.0.1", port: 5432 },
    async insertOrderWithOutbox(order, eventPayload, buildTag) {
      calls.push({ order, eventPayload, buildTag });
      return [];
    },
    async listOrders() {
      return [{ id: "ord_1", order_id: "ord_1", qty: 2, total_cents: 25135, status: "created" }];
    },
    async getOrder(id) {
      return id === "ord_1" ? { id, sku: "sku-keyboard" } : null;
    },
    ...overrides,
  };
}

test("saga state machine validates legal and illegal transitions", () => {
  const saga = createOrderSaga({ orderId: "ord_1", sku: "sku-keyboard", qty: 2, now: () => 0 });
  assert.equal(saga.state, "draft");
  assert.ok(canTransition("draft", "reserved"));
  assert.ok(!canTransition("draft", "fulfilled"));
  assert.ok(!canTransition("fulfilled", "cancelled"));
  assert.ok(canTransition("draft", "draft"));
  saga.transition("reserved", "stock").transition("authorized", "pay").transition("confirmed", "db");
  assert.equal(saga.state, "confirmed");
  assert.equal(saga.history.length, 3);
  assert.ok(validateSagaHistory(saga.history));
  assert.ok(!validateSagaHistory([{ from: "draft", to: "fulfilled" }]));
  assert.throws(() => saga.transition("draft"), /cannot transition/);
  const failed = createOrderSaga({ orderId: "ord_2", now: () => 0 });
  failed.fail("boom");
  assert.equal(failed.state, "failed");
  assert.equal(failed.failureReason, "boom");
  assert.ok(failed.isTerminal());
  failed.cancel();
  assert.equal(failed.state, "failed");
  assert.deepEqual(SAGA_STEPS.length, 6);
  assert.deepEqual(saga.snapshot().history.map((entry) => entry.to), ["reserved", "authorized", "confirmed"]);
  assert.ok(new OrderSaga("ord_3").snapshot().terminal === false);
});

test("promo validation and allowlist contract", () => {
  assert.ok(SUPPORTED_PROMO_CODES.has(""));
  assert.ok(SUPPORTED_PROMO_CODES.has("PROMO_SAVE10"));
  assert.equal(normalizePromo(" promo_save10 "), "PROMO_SAVE10");
  assert.ok(isSupportedPromo("promo_save10"));
  assert.ok(!isSupportedPromo("PROMO_MYSTERY"));
  assert.deepEqual(supportedPromoCodes(), ["", "PROMO_SAVE10"]);
  assert.equal(describePromo("PROMO_SAVE10").valueBps, 1000);
  assert.equal(describePromo("PROMO_MYSTERY"), null);
  assert.equal(estimatePromoDiscount("PROMO_SAVE10", 2000), 200);
  assert.equal(estimatePromoDiscount("PROMO_SAVE10", 0), 0);
  assert.equal(estimatePromoDiscount("unknown", 1000), 0);
  assert.deepEqual(validatePromoForCheckout("PROMO_SAVE10"), { ok: true, code: "PROMO_SAVE10", reason: "" });
  assert.equal(validatePromoForCheckout("PROMO_X").ok, false);
  assert.ok(PROMO_CATALOG.PROMO_SAVE10);
});

test("money and validation helpers", () => {
  assert.equal(money.applyBpsFloor(2000, 825), 165);
  assert.equal(money.applyBpsFloor(1800, 825), 148);
  assert.equal(money.applyBpsRoundHalfUp(1800, 825), 149);
  assert.equal(money.applyBpsRoundHalfUp(-1800, 825), -149);
  assert.equal(money.formatCents(12950), "129.50");
  assert.equal(money.formatCents(-405), "-4.05");
  assert.equal(money.parseCents("129.50"), 12950);
  assert.equal(money.parseCents("-4.05"), -405);
  assert.throws(() => money.parseCents("1.234"));
  assert.throws(() => money.parseCents(""));
  assert.deepEqual(money.addMoney({ currency: "USD", amountCents: 100 }, { currency: "USD", amountCents: 50 }), { currency: "USD", amountCents: 150 });
  assert.throws(() => money.addMoney({ currency: "USD", amountCents: 1 }, { currency: "EUR", amountCents: 1 }));
  assert.deepEqual(money.sumMoney([]), { currency: "USD", amountCents: 0 });
  assert.equal(money.sumMoney([{ currency: "USD", amountCents: 100 }, { currency: "USD", amountCents: 25 }]).amountCents, 125);
  const parts = money.allocateCents(1000, [1, 1, 1]);
  assert.equal(parts.reduce((a, b) => a + b, 0), 1000);
  assert.equal(money.convertCurrency(1000, 0.92), 920);
  assert.throws(() => money.convertCurrency(1000, 0));
  assert.equal(money.taxFor(2000, 825), 165);
  assert.equal(money.formatMoney(12950, "usd"), "USD 129.50");
  assert.equal(money.clampNonNegative(-5), 0);

  const order = validation.validateOrderPayload({ sku: "sku-keyboard", qty: 2, promo_code: " promo_save10 ", region: "US-CA" });
  assert.equal(order.promoCode, "PROMO_SAVE10");
  assert.equal(order.priority, "standard");
  assert.throws(() => validation.validateOrderPayload({ sku: "BAD SKU", qty: 0 }), validation.ValidationError);
  const payment = validation.validatePaymentPayload({ order_ref: "ord_1", amount_cents: 100, idempotency_key: "k" });
  assert.equal(payment.currency, "USD");
  assert.equal(validation.validateReservePayload({ sku: "sku-dock", qty: 1, order_id: "o" }).orderId, "o");
  assert.equal(validation.validateAddress({ line1: "1 Market", city: "SF", region: "US-CA", postal_code: "94105" }).country, "US");
  assert.throws(() => validation.validateSku("BAD"));
  assert.throws(() => validation.validateQuantity(0));
  assert.throws(() => validation.validateRegion("bad"));
  assert.throws(() => validation.validateCurrency("US"));
  assert.deepEqual(validation.parseJsonObject('{"a":1}'), { a: 1 });
  assert.throws(() => validation.parseJsonObject("[]"));
  const collector = new validation.ErrorCollector();
  collector.add("a", "first");
  collector.add("a", "second");
  collector.add("b", "x");
  assert.throws(() => collector.raiseIfAny(), /a: first; b: x/);
});

test("downstream clients correlate requests and open breakers", async () => {
  const seen = [];
  let failNetwork = false;
  const fetchJSONImpl = async (url, options) => {
    seen.push({ url, options });
    if (failNetwork) throw new Error("ECONNREFUSED");
    if (url.endsWith("/token")) return { status: 200, body: { ok: true, token: "tok", kid: "k", sub: "s" } };
    if (url.endsWith("/verify")) return { status: 200, body: { ok: true, valid: url.includes("verify") } };
    if (url.endsWith("/quote")) return { status: 200, body: { ok: true, total_cents: 100 } };
    if (url.endsWith("/reserve")) return { status: 200, body: { ok: true } };
    if (url.endsWith("/authorize")) return { status: 201, body: { ok: true, payment_id: "pay_1" } };
    return { status: 200, body: { ok: true } };
  };
  const clients = createDownstreamClients({
    identityUrl: "http://identity", catalogUrl: "http://catalog", pricingUrl: "http://pricing",
    inventoryUrl: "http://inventory", paymentsUrl: "http://payments",
    circuitThreshold: 2, circuitCooldownMs: 60_000,
  }, { fetchJSONImpl, healthOfImpl: async (base) => ({ ok: base.startsWith("http"), detail: base }) });

  const identity = await clients.mintAndVerify();
  assert.equal(identity.token, "tok");
  assert.equal(seen[0].options.headers["X-Request-Id"].startsWith("ord-"), true);
  await clients.quote({ sku: "sku-keyboard", qty: 2, promoCode: "PROMO_SAVE10" });
  await clients.reserve({ sku: "sku-keyboard", qty: 2, orderId: "ord_1" });
  const auth = await clients.authorizePayment({ orderRef: "ord_1", amountCents: 100, idempotencyKey: "k" });
  assert.equal(auth.body.payment_id, "pay_1");
  assert.equal((await clients.health("identity")).ok, true);
  assert.equal(clients.breakner, undefined);

  // Force failures past the threshold; the breaker rejects without fetching.
  const failing = createDownstreamClients({
    identityUrl: "http://identity", catalogUrl: "http://catalog", pricingUrl: "http://pricing",
    inventoryUrl: "http://inventory", paymentsUrl: "http://payments",
    circuitThreshold: 2, circuitCooldownMs: 60_000,
  }, { fetchJSONImpl });
  failNetwork = true;
  for (let i = 0; i < 2; i += 1) {
    await assert.rejects(() => failing.quote({ sku: "sku-keyboard", qty: 1 }), DownstreamError);
  }
  await assert.rejects(() => failing.quote({ sku: "sku-keyboard", qty: 1 }), /circuit open/);
  assert.equal(failing.breakerSnapshot().pricing.state, "open");
  assert.ok(new CircuitBreaker("x").snapshot().state === "closed");
});

test("order repository builds SQL and maps rows", async () => {
  const queries = [];
  const repository = new OrderRepository({ host: "127.0.0.1", port: 5432 }, {
    queryFn: async (_cfg, sql) => {
      queries.push(sql);
      if (sql.includes("FROM orders ORDER BY")) {
        return [{ id: "ord_1", sku: "sku-keyboard", qty: "2", promo_code: "PROMO_SAVE10", subtotal_cents: "2000", discount_cents: "200", tax_cents: "148", total_cents: "1948", currency: "USD", priority: "standard", status: "created", payment_id: "pay_1", created_at: "now" }];
      }
      if (sql.includes("WHERE id =")) return [];
      if (sql.includes("count(*)")) return [{ n: "3" }];
      return [];
    },
  });
  const order = { orderId: "ord_1", sku: "sku-keyboard", qty: 2, promoCode: "PROMO_SAVE10", subtotalCents: 2000, discountCents: 200, taxCents: 148, totalCents: 1948, currency: "USD", priority: "standard", paymentId: "pay_1" };
  const sql = buildTransactionalOrderSql(order, '{"order_id":"ord_1"}', { buildTag: "v2" });
  assert.ok(sql.startsWith("BEGIN; INSERT INTO orders"));
  assert.ok(sql.includes("INSERT INTO outbox_events (subject, payload) VALUES ('meridian.orders.created', '{\"order_id\":\"ord_1\"}')"));
  assert.ok(sql.endsWith("COMMIT;"));
  await repository.insertOrderWithOutbox(order, "{}", "v2");
  assert.ok(queries.at(-1).includes("'v2'"));
  const listed = await repository.listOrders();
  assert.equal(listed[0].qty, 2);
  assert.equal(listed[0].total_cents, 1948);
  assert.equal(await repository.getOrder("missing"), null);
  assert.equal(await repository.outboxPendingCount(), 3);
  assert.ok(buildOrderInsertSql(order, { buildTag: "v1" }).includes("'v1'"));
  const upsert = await repository.insertOrder(order, "v2");
  assert.deepEqual(upsert, []);
  await repository.appendOutboxEvent("custom.subject", "{}");
  assert.ok(queries.at(-1).includes("'custom.subject'"));
  assert.deepEqual(await repository.listOutbox(), []);
});

test("placeOrder executes the full saga and maps failures", async () => {
  const baseDeps = () => ({
    clients: fakeClients(),
    repository: fakeRepository(),
    buildTag: "v2",
    contractVersion: "v1",
    defaultCurrency: "USD",
    defaultPriority: "standard",
    now: () => 0,
  });
  const success = await placeOrder(baseDeps(), { sku: "sku-keyboard", qty: 2, promo_code: "promo_save10", order_id: "ord_test" });
  assert.equal(success.status, 201);
  assert.equal(success.payload.id, "ord_test");
  assert.equal(success.payload.discount_cents, 2580);
  assert.equal(success.payload.build_tag, "v2");
  assert.equal(success.saga.state, "confirmed");
  assert.ok(success.saga.history.some((entry) => entry.to === "reserved"));

  const deps = baseDeps();
  const rejected = await placeOrder(deps, { sku: "sku-keyboard", qty: 1, promo_code: "PROMO_MYSTERY" });
  assert.equal(rejected.status, 400);
  assert.equal(rejected.payload.error, "unsupported promo code");
  assert.equal((await placeOrder(deps, { sku: "", qty: 1 })).status, 400);
  assert.equal((await placeOrder(deps, { sku: "sku-keyboard", qty: 1.5 })).status, 400);

  const identityFail = baseDeps();
  identityFail.clients = fakeClients({ async mintAndVerify() { throw new DownstreamError("identity", 503, null, "identity unavailable"); } });
  const identityResult = await placeOrder(identityFail, { sku: "sku-keyboard", qty: 1 });
  assert.equal(identityResult.status, 503);
  assert.equal(identityResult.payload.error, "identity unavailable");
  assert.equal(identityResult.saga.state, "failed");

  const priceFail = baseDeps();
  priceFail.clients = fakeClients({ async quote() { return { status: 400, body: { ok: false, error: "bad sku" } }; } });
  assert.equal((await placeOrder(priceFail, { sku: "sku-keyboard", qty: 1 })).status, 400);

  const priceThrow = baseDeps();
  priceThrow.clients = fakeClients({ async quote() { throw new DownstreamError("pricing", 0, null, "down"); } });
  assert.equal((await placeOrder(priceThrow, { sku: "sku-keyboard", qty: 1 })).status, 502);

  const stockFail = baseDeps();
  stockFail.clients = fakeClients({ async reserve() { return { status: 409, body: { ok: false, error: "insufficient stock" } }; } });
  const stockResult = await placeOrder(stockFail, { sku: "sku-keyboard", qty: 1 });
  assert.equal(stockResult.status, 409);
  assert.equal(stockResult.saga.state, "failed");

  const stockThrow = baseDeps();
  stockThrow.clients = fakeClients({ async reserve() { return { status: 503, body: {} }; } });
  assert.equal((await placeOrder(stockThrow, { sku: "sku-keyboard", qty: 1 })).status, 502);

  const payFail = baseDeps();
  payFail.clients = fakeClients({ async authorizePayment() { return { status: 500, body: {} }; } });
  const payResult = await placeOrder(payFail, { sku: "sku-keyboard", qty: 1 });
  assert.equal(payResult.status, 502);
  assert.ok(payFail.clients.calls.includes("releaseReservation"));

  const persistFail = baseDeps();
  persistFail.repository = fakeRepository({ async insertOrderWithOutbox() { throw new Error("db down"); } });
  assert.equal((await placeOrder(persistFail, { sku: "sku-keyboard", qty: 1 })).status, 503);
  assert.ok(persistFail.clients.calls.includes("releaseReservation"));
});

test("orders handler routes health, metrics, orders and validation", async () => {
  let healthCalls = 0;
  const repository = fakeRepository();
  const handler = createOrdersHandler({
    clients: fakeClients(),
    repository,
    buildTag: "v2",
    healthCheck: async () => {
      healthCalls += 1;
      return { status: 200, payload: { ok: true, service: "svc-orders", build_tag: "v2" } };
    },
    logger: () => {},
  });

  let res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/health"));
  assert.equal(res.status, 200);
  assert.equal(healthCalls, 1);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/orders"));
  assert.equal(res.status, 200);
  assert.equal(res.json().orders[0].id, "ord_1");

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/orders/ord_1"));
  assert.equal(res.status, 200);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/orders/missing"));
  assert.equal(res.status, 404);

  res = fakeRes();
  await handler(fakeReq({ sku: "sku-keyboard", qty: 2 }, "POST"), res, new URL("http://x/orders"));
  assert.equal(res.status, 201);
  assert.equal(res.json().ok, true);

  res = fakeRes();
  await handler(fakeReq("{bad", "POST"), res, new URL("http://x/orders"));
  assert.equal(res.status, 400);
  assert.equal(res.json().error, "invalid json");

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/metrics"));
  assert.equal(res.status, 200);
  assert.ok(res.json().metrics.counters.length >= 1);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/nope"));
  assert.equal(res.status, 404);

  const failing = createOrdersHandler({
    clients: fakeClients(),
    repository: fakeRepository({ async listOrders() { throw new Error("db down"); } }),
    healthCheck: async () => ({ status: 503, payload: { ok: false } }),
  });
  res = fakeRes();
  await failing(fakeReq(null, "GET"), res, new URL("http://x/orders"));
  assert.equal(res.status, 503);
});
