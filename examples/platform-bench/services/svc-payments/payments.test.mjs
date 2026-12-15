import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { Readable } from "node:stream";
import test from "node:test";

import { ACCOUNTS, PaymentError, PaymentLedger, balancedPostings } from "./domain/ledger.mjs";
import { LocalEnvelope, createKmsClient } from "./kms/client.mjs";
import { RatesError, RatesTable, loadRates, validateFxDocument } from "./rates/loader.mjs";
import {
  checkPaymentsHealth,
  createPaymentsHandler,
  findAuthorizationByIdempotency,
  insertAuthorization,
  updateAuthorizationStatus,
} from "./routes/payments.mjs";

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

function validRatesTable() {
  return new RatesTable({
    schemaVersion: 1, baseCurrency: "USD",
    fx: { USD: 1.0, EUR: 0.92, GBP: 0.79 }, cardFeeBps: 290,
  });
}

test("ledger authorizes, captures, refunds and voids with balanced journals", () => {
  let seq = 0;
  const ledger = new PaymentLedger({ now: () => 1000, paymentIdFactory: () => `pay_${++seq}` });
  const authorized = ledger.authorize({ orderRef: "ord_1", amountCents: 1000, currency: "usd", idempotencyKey: "k1" });
  assert.equal(authorized.payment.status, "authorized");
  assert.equal(authorized.replayed, false);
  const replay = ledger.authorize({ orderRef: "ord_1", amountCents: 1000, idempotencyKey: "k1" });
  assert.equal(replay.replayed, true);
  assert.equal(replay.payment.id, authorized.payment.id);
  assert.ok(ledger.findByIdempotencyKey("k1"));
  assert.equal(ledger.findByIdempotencyKey("missing"), null);
  assert.throws(() => ledger.authorize({ orderRef: "", amountCents: 10 }), PaymentError);
  assert.throws(() => ledger.authorize({ orderRef: "o", amountCents: 0 }), PaymentError);

  const captured = ledger.capture(authorized.payment.id);
  assert.equal(captured.status, "captured");
  assert.equal(captured.capturedCents, 1000);
  assert.throws(() => ledger.capture(authorized.payment.id), PaymentError);
  assert.throws(() => ledger.refund(authorized.payment.id, 2000), PaymentError);

  const partial = ledger.refund(authorized.payment.id, 400);
  assert.equal(partial.status, "partially_refunded");
  assert.equal(partial.refundedCents, 400);
  const full = ledger.refund(authorized.payment.id);
  assert.equal(full.status, "refunded");
  assert.equal(full.refundedCents, 1000);
  assert.throws(() => ledger.refund(authorized.payment.id), PaymentError);

  const second = ledger.authorize({ orderRef: "ord_2", amountCents: 500, idempotencyKey: "k2" });
  assert.equal(ledger.void(second.payment.id).status, "voided");
  assert.throws(() => ledger.capture(second.payment.id), PaymentError);
  assert.throws(() => ledger.void(second.payment.id), PaymentError);
  assert.throws(() => ledger.capture("missing"), PaymentError);
  assert.equal(ledger.getPayment("missing"), null);

  const journal = ledger.journal({ orderRef: "ord_1" });
  assert.equal(journal.length, 4);
  assert.equal(ledger.journal({ paymentId: authorized.payment.id }).length, 4);
  assert.equal(ledger.listPayments().length, 2);
  const reconciliation = ledger.reconcile();
  assert.equal(reconciliation.balanced, true);
  assert.equal(reconciliation.total_debits, reconciliation.total_credits);
  const balances = ledger.accountBalances();
  assert.ok(balances[ACCOUNTS.REVENUE].debits === 1000);
  assert.ok(balancedPostings([
    { account: "a", direction: "debit", amountCents: 10 },
    { account: "b", direction: "credit", amountCents: 10 },
  ]));
  assert.ok(!balancedPostings([{ account: "a", direction: "debit", amountCents: 10 }]));
  assert.throws(() => balancedPostings([{ account: "a", direction: "sideways", amountCents: 1 }]), PaymentError);
  assert.ok(ledger.stats().journal_entries === 6);
});

test("rates validation, loading and conversion", () => {
  const table = validRatesTable();
  assert.deepEqual(table.currencies(), ["EUR", "GBP", "USD"]);
  assert.equal(table.convert(10000, "USD", "EUR"), 9200);
  assert.equal(table.convert(10000, "EUR", "USD"), 10870);
  assert.equal(table.toBase(9200, "EUR"), 10000);
  assert.equal(table.cardFeeFor(1000), 29);
  assert.equal(table.totalWithCardFee(1000), 1029);
  assert.equal(table.rate("USD", "USD"), 1);
  assert.throws(() => table.rate("USD", "JPY"), RatesError);
  assert.equal(table.asDocument().card_fee_bps, 290);

  const badDocs = [
    null,
    [],
    { schema_version: 0, base_currency: "USD", fx: { USD: 1 }, card_fee_bps: 0 },
    { schema_version: 1, base_currency: "US", fx: { USD: 1 }, card_fee_bps: 0 },
    { schema_version: 1, base_currency: "USD", fx: { USD: 2 }, card_fee_bps: 0 },
    { schema_version: 1, base_currency: "USD", fx: { USD: 1, EUR: -1 }, card_fee_bps: 0 },
    { schema_version: 1, base_currency: "USD", fx: { USD: 1 }, card_fee_bps: 9000 },
    { schema_version: 1, base_currency: "USD", fx: { USD: 1, "E1": 1 }, card_fee_bps: 0 },
  ];
  for (const document of badDocs) {
    assert.throws(() => validateFxDocument(document), RatesError);
  }

  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "rates-"));
  try {
    const file = path.join(dir, "rates.json");
    assert.throws(() => loadRates(file), RatesError);
    fs.writeFileSync(file, "{bad");
    assert.throws(() => loadRates(file), RatesError);
    fs.writeFileSync(file, JSON.stringify({ schema_version: 1, base_currency: "USD", fx: { USD: 1.0, EUR: 0.92 }, card_fee_bps: 250 }));
    const loaded = loadRates(file);
    assert.equal(loaded.cardFeeBps, 250);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("kms envelope helper wraps locally and probes reachability", async () => {
  const envelope = new LocalEnvelope(Buffer.alloc(32, 7));
  const key = Buffer.from("0123456789abcdef0123456789abcdef");
  const wrapped = envelope.wrapKey(key, "payment:ctx");
  assert.ok(wrapped.length > 10);
  assert.deepEqual(envelope.unwrapKey(wrapped, "payment:ctx"), key);
  assert.throws(() => envelope.unwrapKey(wrapped, "other:ctx"));

  let probeCalls = 0;
  const offline = createKmsClient({ port: null });
  assert.equal(await offline.reachable(), false);
  assert.equal(offline.status().configured, false);
  assert.ok(offline.generateDataKey().length === 32);

  const online = createKmsClient({ port: 19400, probe: async () => { probeCalls += 1; return true; } });
  assert.equal(await online.reachable(), true);
  assert.equal(probeCalls, 1);
  assert.equal(online.status().reachable_count, 1);
});

test("payment routes authorize, capture, refund, void and report health", async () => {
  const queries = [];
  const published = [];
  let existingRow = null;
  const queryFn = async (_pg, sql) => {
    queries.push(sql);
    if (sql.startsWith("UPDATE")) return [];
    if (sql.includes("WHERE idempotency_key")) return existingRow ? [existingRow] : [];
    return [];
  };
  const kms = createKmsClient({ port: null });
  const healthCheck = async () => ({
    status: 200,
    payload: { ok: true, service: "svc-payments", external_kms_reachable: false, deps: { postgres: { ok: true }, nats: { ok: true } } },
  });
  const handler = createPaymentsHandler({
    pg: { host: "127.0.0.1", port: 5432 },
    nats: { host: "127.0.0.1", port: 4222 },
    rates: validRatesTable(),
    kms,
    queryFn,
    publishFn: async (_nats, subject, payload) => { published.push({ subject, payload }); },
    healthCheck,
    paymentIdFactory: (() => { let n = 0; return () => `pay_test_${++n}`; })(),
  });

  let res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/health"));
  assert.equal(res.status, 200);
  assert.equal(res.json().external_kms_reachable, false);

  res = fakeRes();
  await handler(fakeReq({ order_ref: "ord_1", amount_cents: 25135, idempotency_key: "pay-ord_1" }), res, new URL("http://x/authorize"));
  assert.equal(res.status, 201);
  assert.equal(res.json().payment_id, "pay_test_1");
  assert.equal(res.json().status, "authorized");
  assert.ok(published[0].subject === "meridian.payments.authorized");
  assert.ok(queries.some((sql) => sql.includes("INSERT INTO payment_authorizations")));

  // Idempotent replay returns the stored authorization.
  existingRow = { id: "pay_existing", order_ref: "ord_1", idempotency_key: "pay-ord_1", amount_cents: "25135", currency: "USD", status: "authorized" };
  res = fakeRes();
  await handler(fakeReq({ order_ref: "ord_1", amount_cents: 25135, idempotency_key: "pay-ord_1" }), res, new URL("http://x/authorize"));
  assert.equal(res.status, 201);
  assert.equal(res.json().payment_id, "pay_existing");
  assert.equal(res.json().idempotent, true);
  existingRow = null;

  res = fakeRes();
  await handler(fakeReq({ order_ref: "ord_1", amount_cents: 25135, idempotency_key: "pay-ord_1" }), res, new URL("http://x/authorize"));
  assert.equal(res.status, 201);
  assert.equal(res.json().payment_id, "pay_test_3");

  for (const [body, expected] of [[{}, 400], [null, 400]]) {
    res = fakeRes();
    await handler(fakeReq(body, "POST"), res, new URL("http://x/authorize"));
    assert.equal(res.status, expected);
  }
  res = fakeRes();
  await handler(fakeReq("{bad", "POST"), res, new URL("http://x/authorize"));
  assert.equal(res.status, 400);

  res = fakeRes();
  await handler(fakeReq({ payment_id: "pay_test_1" }), res, new URL("http://x/capture"));
  assert.equal(res.status, 200);
  assert.equal(res.json().status, "captured");
  res = fakeRes();
  await handler(fakeReq({ payment_id: "pay_test_1" }), res, new URL("http://x/capture"));
  assert.equal(res.status, 409);

  res = fakeRes();
  await handler(fakeReq({ payment_id: "pay_test_1", amount_cents: 100 }), res, new URL("http://x/refund"));
  assert.equal(res.status, 200);
  assert.equal(res.json().status, "partially_refunded");
  res = fakeRes();
  await handler(fakeReq({ payment_id: "missing" }), res, new URL("http://x/refund"));
  assert.equal(res.status, 404);
  res = fakeRes();
  await handler(fakeReq({}), res, new URL("http://x/refund"));
  assert.equal(res.status, 400);

  res = fakeRes();
  await handler(fakeReq({ payment_id: "pay_test_3" }), res, new URL("http://x/void"));
  assert.equal(res.status, 200);
  assert.equal(res.json().status, "voided");
  res = fakeRes();
  await handler(fakeReq({}), res, new URL("http://x/void"));
  assert.equal(res.status, 400);

  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/payments/pay_test_1"));
  assert.equal(res.status, 200);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/payments/missing"));
  assert.equal(res.status, 404);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/payments"));
  assert.equal(res.status, 200);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/journal?order_ref=ord_1"));
  assert.equal(res.status, 200);
  assert.equal(res.json().reconciliation.balanced, true);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/rates"));
  assert.equal(res.json().rates.card_fee_bps, 290);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/authorizations"));
  assert.equal(res.status, 200);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/metrics"));
  assert.equal(res.status, 200);
  assert.ok(res.json().ledger.payments >= 2);

  res = fakeRes();
  await handler(fakeReq({ amount_cents: 10000, from: "USD", to: "EUR" }), res, new URL("http://x/convert"));
  assert.equal(res.json().amount_cents, 9200);
  res = fakeRes();
  await handler(fakeReq({ amount_cents: 10000, from: "USD", to: "JPY" }), res, new URL("http://x/convert"));
  assert.equal(res.status, 400);
  res = fakeRes();
  await handler(fakeReq("{bad", "POST"), res, new URL("http://x/convert"));
  assert.equal(res.status, 400);
  res = fakeRes();
  await handler(fakeReq(null, "GET"), res, new URL("http://x/missing"));
  assert.equal(res.status, 404);

  // Persistence failures return 503.
  const broken = createPaymentsHandler({
    pg: {}, nats: {}, rates: validRatesTable(),
    queryFn: async () => { throw new Error("db down"); },
    publishFn: async () => {},
    healthCheck,
  });
  res = fakeRes();
  await broken(fakeReq({ order_ref: "ord_x", amount_cents: 100, idempotency_key: "k" }), res, new URL("http://x/authorize"));
  assert.equal(res.status, 503);
});

test("payment repository helpers and default health check", async () => {
  const queries = [];
  const queryFn = async (_pg, sql) => {
    queries.push(sql);
    if (sql.startsWith("SELECT") && sql.includes("WHERE idempotency_key")) return [{ id: "pay_1" }];
    return [];
  };
  await insertAuthorization(queryFn, {}, { id: "pay_1", orderRef: "ord_1", idempotencyKey: "k", amountCents: 100, currency: "USD" });
  assert.ok(queries[0].includes("ON CONFLICT (idempotency_key) DO NOTHING"));
  assert.deepEqual(await findAuthorizationByIdempotency(queryFn, {}, "k"), { id: "pay_1" });
  await updateAuthorizationStatus(queryFn, {}, "pay_1", "captured");
  assert.ok(queries.at(-1).includes("SET status = 'captured'"));

  const okHealth = await checkPaymentsHealth({
    pg: { host: "127.0.0.1", port: 1 },
    nats: { host: "127.0.0.1", port: 1 },
    kms: createKmsClient({ port: null }),
  });
  assert.equal(okHealth.status, 503);
  assert.equal(okHealth.payload.external_kms_reachable, false);
});
