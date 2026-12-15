import assert from "node:assert/strict";
import test from "node:test";

import { CircuitBreaker, CircuitOpenError, backoffDelay, isTransientError, retryCall } from "./circuit.mjs";
import { logEvent, logThroughputSummary, resolveChatterIntervalMs, setLogSinks, startOperationalChatter } from "./logging.mjs";
import { MetricsRegistry } from "./metrics.mjs";
import * as money from "./money.mjs";
import * as validation from "./validation.mjs";

test("logging chatter respects interval and stops cleanly", async () => {
  assert.equal(resolveChatterIntervalMs("0"), 0);
  assert.equal(resolveChatterIntervalMs("-5"), 0);
  assert.equal(resolveChatterIntervalMs("nope"), 0);
  assert.equal(resolveChatterIntervalMs("150"), 150);
  const disabled = startOperationalChatter("svc-test", "0");
  assert.equal(disabled.active, false);
  disabled.stop();

  const lines = [];
  const previous = setLogSinks((line) => lines.push(line), (line) => lines.push(line));
  try {
    logEvent("svc-test", "INFO", "hello", { code: "X1" });
    logThroughputSummary("svc-test", 2, 10, 1);
    const handle = startOperationalChatter("svc-chatter", 5, { seed: 42 });
    assert.equal(handle.active, true);
    await new Promise((resolve) => setTimeout(resolve, 40));
    handle.stop();
    handle.stop();
    assert.equal(handle.active, false);
  } finally {
    setLogSinks(previous.out, previous.err);
  }
  const parsed = lines.map((line) => JSON.parse(line.trim()));
  assert.equal(parsed[0].service, "svc-test");
  assert.equal(parsed[0].code, "X1");
  assert.equal(parsed[1].requests_per_s, 5);
  const chatter = parsed.filter((record) => record.service === "svc-chatter");
  assert.ok(chatter.length >= 1);
  assert.ok(chatter.every((record) => record.level === "DEBUG" || record.level === "INFO" || record.level === "WARN"));
  assert.ok(chatter.every((record) => typeof record.component === "string"));
});

test("metrics registry tracks counters gauges histograms", () => {
  const registry = new MetricsRegistry("svc-test");
  registry.increment("requests", 2, { method: "GET" });
  registry.increment("requests", 1, { method: "GET" });
  registry.setGauge("queue_depth", 4);
  for (const value of [2, 7, 7, 30, 120]) {
    registry.observe("latency_ms", value, undefined, [5, 10, 50]);
  }
  assert.equal(registry.counterValue("requests", { method: "GET" }), 3);
  assert.equal(registry.gaugeValue("queue_depth"), 4);
  assert.equal(registry.gaugeValue("missing"), null);
  const snapshot = registry.snapshot();
  assert.equal(snapshot.service, "svc-test");
  assert.equal(snapshot.histograms[0].count, 5);
  assert.equal(snapshot.histograms[0].buckets["5"], 1);
  assert.equal(snapshot.histograms[0].buckets["+Inf"], 5);
  assert.equal(snapshot.histograms[0].max, 120);
  const rendered = registry.renderPrometheus();
  assert.ok(rendered.includes('requests_total{method="GET"} 3'));
  assert.ok(rendered.includes("latency_ms_bucket"));
  assert.ok(rendered.includes("queue_depth 4"));
});

test("circuit breaker and retry helpers", async () => {
  let now = 0;
  const breaker = new CircuitBreaker("catalog", { failureThreshold: 2, recoveryTimeoutMs: 100, now: () => now });
  breaker.recordFailure();
  assert.equal(breaker.state, "closed");
  breaker.recordFailure();
  assert.equal(breaker.state, "open");
  assert.equal(breaker.allow(), false);
  assert.equal(breaker.retryInMs(), 100);
  await assert.rejects(() => breaker.call(async () => "ok"), CircuitOpenError);
  now = 150;
  assert.equal(breaker.state, "half_open");
  assert.equal(breaker.allow(), true);
  breaker.recordSuccess();
  assert.equal(breaker.state, "closed");
  assert.equal(await breaker.call(async () => "done"), "done");
  breaker.trip();
  breaker.reset();
  assert.equal(breaker.snapshot().rejections >= 1, true);

  assert.equal(backoffDelay(0, { baseDelayMs: 100, maxDelayMs: 1000, jitter: 0 }), 100);
  assert.equal(backoffDelay(1, { baseDelayMs: 100, maxDelayMs: 1000, jitter: 0 }), 200);
  assert.equal(backoffDelay(10, { baseDelayMs: 100, maxDelayMs: 500, jitter: 0 }), 500);
  const jittered = backoffDelay(0, { baseDelayMs: 100, maxDelayMs: 1000, jitter: 0.5, random: () => 0 });
  assert.equal(jittered, 50);
  assert.ok(isTransientError(Object.assign(new Error("x"), { status: 503 })));
  assert.ok(isTransientError(Object.assign(new Error("x"), { code: "ECONNREFUSED" })));
  assert.ok(!isTransientError(Object.assign(new Error("x"), { status: 400 })));
  assert.ok(!isTransientError(null));

  const attempts = [];
  const sleeps = [];
  const result = await retryCall(async (attempt) => {
    attempts.push(attempt);
    if (attempt < 3) throw new Error("transient");
    return "ok";
  }, {
    attempts: 3, baseDelayMs: 1, sleep: async (ms) => { sleeps.push(ms); },
    retryOn: () => true, jitter: 0,
  });
  assert.equal(result, "ok");
  assert.deepEqual(attempts, [1, 2, 3]);
  assert.deepEqual(sleeps, [1, 2]);
  await assert.rejects(() => retryCall(async () => { throw new Error("permanent"); }, {
    attempts: 3, retryOn: () => false, sleep: async () => {},
  }), /permanent/);
});

test("validation and money helpers", () => {
  assert.equal(validation.validateSku("sku-keyboard"), "sku-keyboard");
  assert.equal(validation.validateQuantity(2), 2);
  assert.equal(validation.validateRegion("US-CA"), "US-CA");
  assert.equal(validation.validateRegion(""), "");
  assert.equal(validation.validateCurrency("usd"), "USD");
  assert.throws(() => validation.validateSku("BAD"), validation.ValidationError);
  assert.throws(() => validation.validateQuantity(0), validation.ValidationError);
  assert.throws(() => validation.validateRegion("bad"), validation.ValidationError);
  assert.throws(() => validation.validateCurrency("US"), validation.ValidationError);
  const payload = validation.validateOrderPayload({ sku: "sku-keyboard", qty: 2, promo_code: " promo_save10 ", priority: "express" });
  assert.equal(payload.promoCode, "PROMO_SAVE10");
  assert.equal(payload.priority, "express");
  assert.throws(() => validation.validateOrderPayload({ sku: "sku-keyboard", qty: 2, promo_code: "bad code!" }));
  const address = validation.validateAddress({ line1: "1 Market", city: "SF", region: "US-CA", postal_code: "94105" });
  assert.equal(address.postalCode, "94105");
  assert.throws(() => validation.validateAddress({ line1: "x", city: "SF", region: "US-CA", postal_code: "1" }));
  assert.deepEqual(validation.parseJsonObject('{"a":1}'), { a: 1 });
  assert.throws(() => validation.parseJsonObject("[]"));
  const collector = new validation.ErrorCollector();
  collector.add("sku", "bad");
  collector.add("sku", "worse");
  assert.throws(() => collector.raiseIfAny(), /sku: bad/);

  assert.equal(money.applyBpsFloor(2000, 825), 165);
  assert.equal(money.applyBpsRoundHalfUp(1800, 825), 149);
  assert.equal(money.formatCents(12950), "129.50");
  assert.equal(money.parseCents("129.50"), 12950);
  assert.throws(() => money.parseCents("abc"));
  assert.equal(money.allocateCents(1000, [1, 1, 1]).reduce((a, b) => a + b, 0), 1000);
  assert.deepEqual(money.allocateCents(100, []), []);
  assert.equal(money.convertCurrency(1000, 0.92), 920);
  assert.throws(() => money.convertCurrency(1000, -1));
  assert.equal(money.taxFor(2000, 825), 165);
  assert.equal(money.formatMoney(12950, "USD"), "USD 129.50");
  assert.equal(money.clampNonNegative(-10), 0);
});
