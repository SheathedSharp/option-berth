import assert from "node:assert/strict";
import { Readable } from "node:stream";
import test from "node:test";

import { assembleCart, createStorefrontAggregator } from "./aggregator/storefront.mjs";
import { createStorefrontHandler } from "./routes/storefront.mjs";

const CATALOG = {
  ok: true,
  items: [
    { sku: "sku-keyboard", name: "Mechanical Keyboard", category: "peripherals", price_cents: 12900, currency: "USD", active: true },
    { sku: "sku-dock", name: "Thunderbolt Dock", category: "accessories", price_cents: 8900, currency: "USD", active: true },
  ],
  flags: { schema_version: 2, enable_promo_codes: true },
};

function fakeReq(body = null, method = "POST") {
  const stream = Readable.from(body === null ? [] : [Buffer.from(typeof body === "string" ? body : JSON.stringify(body))]);
  stream.method = method;
  return stream;
}

function fakeRes() {
  const res = {
    status: 0,
    raw: "",
    writeHead(status) { res.status = status; return res; },
    end(chunk = "") { res.raw += chunk.toString(); return res; },
    json() { return JSON.parse(res.raw); },
  };
  return res;
}

function buildAggregator(options = {}) {
  const store = {};
  const fetches = [];
  const fetchJSONImpl = options.fetchJSONImpl ?? (async (url, init = {}) => {
    fetches.push({ url, init });
    if (url.endsWith("/items")) return { status: 200, body: CATALOG };
    if (url.endsWith("/orders") && init.method === "POST") return { status: 201, body: { ok: true, id: "ord_new" } };
    if (url.endsWith("/orders")) return { status: 200, body: { ok: true, orders: [{ id: "ord_1", total_cents: 1000 }] } };
    if (url.endsWith("/quote") || url.endsWith("/quote/breakdown")) return { status: 200, body: { ok: true, total_cents: 25135 } };
    if (url.endsWith("/promos/validate")) return { status: 200, body: { ok: true, valid: true } };
    return { status: 404, body: { ok: false } };
  });
  const redisCmdImpl = options.redisCmdImpl ?? (async (_cfg, ...args) => {
    if (args[0] === "GET") return store[args[1]] ?? null;
    if (args[0] === "SET") { store[args[1]] = args[2]; return "OK"; }
    if (args[0] === "DEL") { delete store[args[1]]; return 1; }
    if (args[0] === "PING") return "PONG";
    return null;
  });
  const aggregator = createStorefrontAggregator({
    identityUrl: "http://identity", catalogUrl: "http://catalog",
    pricingUrl: "http://pricing", ordersUrl: "http://orders",
    redisConfig: { host: "127.0.0.1", port: 6379 },
    fetchJSONImpl, redisCmdImpl,
    healthOfImpl: options.healthOfImpl ?? (async (base) => ({ ok: true, detail: base })),
    breaker: options.breaker,
  });
  return { aggregator, store, fetches };
}

test("assembleCart prices known SKUs and reports unknown ones", () => {
  const cart = assembleCart(CATALOG.items, [
    { sku: "sku-keyboard", qty: 2 },
    { sku: "sku-dock", qty: 1 },
    { sku: "sku-missing", qty: 3 },
    { sku: "", qty: 1 },
    { sku: "sku-keyboard", qty: 0 },
  ]);
  assert.equal(cart.lines.length, 2);
  assert.deepEqual(cart.unknown, ["sku-missing"]);
  assert.equal(cart.subtotal_cents, 34700);
  assert.equal(cart.item_count, 3);
  assert.equal(cart.lines[0].name, "Mechanical Keyboard");
});

test("storefront aggregator loads, caches and falls back cleanly", async () => {
  const { aggregator, store, fetches } = buildAggregator();
  const first = await aggregator.loadStorefront();
  assert.equal(first.status, 200);
  assert.equal(first.body.items.length, 2);
  assert.equal(first.body.flags.enable_promo_codes, true);
  assert.equal(first.body.recent_orders[0].id, "ord_1");
  assert.ok(store["bff:storefront:v1"]);
  const fetchCount = fetches.length;
  const second = await aggregator.loadStorefront();
  assert.equal(second.status, 200);
  assert.equal(second.body.cached, true);
  assert.equal(fetches.length, fetchCount);
  const fresh = await aggregator.loadStorefront({ useCache: false });
  assert.equal(fresh.status, 200);
  assert.ok(fetches.length > fetchCount);
  assert.ok(aggregator.cacheStats().hits >= 1);
  assert.ok(aggregator.cacheStats().writes >= 1);
  assert.equal(await aggregator.invalidateCache(), true);
  assert.equal(store["bff:storefront:v1"], undefined);

  const quote = await aggregator.previewQuote({ sku: "sku-keyboard", qty: 2 });
  assert.equal(quote.body.total_cents, 25135);
  const breakdown = await aggregator.previewBreakdown({ sku: "sku-keyboard" });
  assert.equal(breakdown.status, 200);
  const promo = await aggregator.validatePromo("PROMO_SAVE10", 1000);
  assert.equal(promo.body.valid, true);
  const checkout = await aggregator.checkout({ sku: "sku-keyboard", qty: 1 });
  assert.equal(checkout.status, 201);
  const orders = await aggregator.listOrders();
  assert.equal(orders.status, 200);
  const cart = await aggregator.previewCart([{ sku: "sku-keyboard", qty: 1 }]);
  assert.equal(cart.body.cart.subtotal_cents, 12900);
  const item = await aggregator.catalogItem("sku-keyboard");
  assert.equal(item.status, 404);
});

test("storefront aggregator handles dependency failures and cache errors", async () => {
  const brokenCache = buildAggregator({
    redisCmdImpl: async () => { throw new Error("redis down"); },
  });
  const result = await brokenCache.aggregator.loadStorefront();
  assert.equal(result.status, 200);
  assert.ok(brokenCache.aggregator.cacheStats().errors >= 1);

  const badCatalog = buildAggregator({
    fetchJSONImpl: async (url) => {
      if (url.endsWith("/items")) return { status: 500, body: { ok: false } };
      return { status: 503, body: { ok: false } };
    },
  });
  const failed = await badCatalog.aggregator.loadStorefront();
  assert.equal(failed.status, 502);
  assert.equal((await badCatalog.aggregator.previewCart([])).status, 502);

  const badOrders = buildAggregator({
    fetchJSONImpl: async (url) => {
      if (url.endsWith("/items")) return { status: 200, body: CATALOG };
      throw new Error("orders down");
    },
  });
  const partial = await badOrders.aggregator.loadStorefront({ useCache: false });
  assert.equal(partial.status, 200);
  assert.deepEqual(partial.body.recent_orders, []);

  const deps = await buildAggregator().aggregator.deps();
  assert.equal(deps.redis.ok, true);
  const failingDeps = buildAggregator({
    healthOfImpl: async (base) => ({ ok: !base.includes("pricing"), detail: base }),
    redisCmdImpl: async () => { throw new Error("down"); },
  });
  const report = await failingDeps.aggregator.deps();
  assert.equal(report.pricing.ok, false);
  assert.equal(report.redis.ok, false);
});

test("storefront handler routes requests and maps errors", async () => {
  const { aggregator } = buildAggregator();
  const handler = createStorefrontHandler({
    aggregator,
    healthCheck: async () => ({ identity: { ok: true }, redis: { ok: true } }),
    logger: () => {},
  });

  let res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/health"));
  assert.equal(res.status, 200);
  assert.equal(res.json().deps.identity.ok, true);

  const failing = createStorefrontHandler({
    aggregator,
    healthCheck: async () => ({ redis: { ok: false, detail: "down" } }),
  });
  res = fakeRes();
  await failing(fakeReq(null, "GET"), res, new URL("http://x/health"));
  assert.equal(res.status, 503);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/api/storefront"));
  assert.equal(res.status, 200);
  assert.equal(res.json().items.length, 2);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/api/storefront"));
  assert.equal(res.json().cached, true);

  res = fakeRes();
  await handler(fakeReq({ sku: "sku-keyboard", qty: 2 }), res, new URL("http://x/api/quote"));
  assert.equal(res.status, 200);
  assert.equal(res.json().total_cents, 25135);

  res = fakeRes();
  await handler(fakeReq("{bad", "POST"), res, new URL("http://x/api/quote"));
  assert.equal(res.status, 400);

  res = fakeRes();
  await handler(fakeReq({ sku: "sku-keyboard" }), res, new URL("http://x/api/quote/breakdown"));
  assert.equal(res.status, 200);

  res = fakeRes();
  await handler(fakeReq({ code: "PROMO_SAVE10", subtotal_cents: 1000 }), res, new URL("http://x/api/promos/validate"));
  assert.equal(res.status, 200);
  assert.equal(res.json().valid, true);

  res = fakeRes();
  await handler(fakeReq({ items: [{ sku: "sku-keyboard", qty: 1 }] }), res, new URL("http://x/api/cart/preview"));
  assert.equal(res.json().cart.subtotal_cents, 12900);

  res = fakeRes();
  await handler(fakeReq({ sku: "sku-keyboard", qty: 1 }), res, new URL("http://x/api/checkout"));
  assert.equal(res.status, 201);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/api/orders"));
  assert.equal(res.status, 200);
  assert.equal(res.json().orders[0].id, "ord_1");

  res = fakeRes();
  await handler(fakeReq(null, "POST"), res, new URL("http://x/api/cache/invalidate"));
  assert.equal(res.status, 200);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/metrics"));
  assert.equal(res.status, 200);
  assert.equal(res.json().service, "bff-store");

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/missing"));
  assert.equal(res.status, 404);

  const failingUpstream = createStorefrontHandler({
    aggregator: {
      ...aggregator,
      async previewQuote() { throw new Error("down"); },
      async previewBreakdown() { throw new Error("down"); },
      async validatePromo() { throw new Error("down"); },
      async checkout() { throw new Error("down"); },
      async listOrders() { throw new Error("down"); },
    },
  });
  for (const [path, body] of [
    ["/api/quote", {}], ["/api/quote/breakdown", {}], ["/api/promos/validate", { code: "X", subtotal_cents: 1 }],
    ["/api/checkout", {}], ["/api/orders", null],
  ]) {
    res = fakeRes();
    await failingUpstream(fakeReq(body, body === null ? "GET" : "POST"), res, new URL(`http://x${path}`));
    assert.equal(res.status, 502, path);
  }
  res = fakeRes();
  await failingUpstream(fakeReq("{bad", "POST"), res, new URL("http://x/api/checkout"));
  assert.equal(res.status, 400);
  res = fakeRes();
  await failingUpstream(fakeReq("{bad", "POST"), res, new URL("http://x/api/quote/breakdown"));
  assert.equal(res.status, 400);
  res = fakeRes();
  await failingUpstream(fakeReq("{bad", "POST"), res, new URL("http://x/api/promos/validate"));
  assert.equal(res.status, 400);
  res = fakeRes();
  await failingUpstream(fakeReq("{bad", "POST"), res, new URL("http://x/api/cart/preview"));
  assert.equal(res.status, 400);
});
