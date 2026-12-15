#!/usr/bin/env node

import path from "node:path";
import { fileURLToPath } from "node:url";

import { startServer } from "../../packages/js-kit/http.mjs";
import { logEvent, startOperationalChatter } from "../../packages/js-kit/logging.mjs";
import { createMetrics } from "../../packages/js-kit/metrics.mjs";
import { PaymentLedger } from "./domain/ledger.mjs";
import { createKmsClient } from "./kms/client.mjs";
import { RatesError, loadRates } from "./rates/loader.mjs";
import { SERVICE, checkPaymentsHealth, createPaymentsHandler } from "./routes/payments.mjs";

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

let rates;
try {
  rates = loadRates(ratesPath);
} catch (error) {
  const detail = error instanceof RatesError ? error.detail : error.message;
  logEvent(SERVICE, "ERROR", "rates file missing or invalid", {
    code: "E_RATES_MISSING",
    path: ratesPath,
    detail,
  });
  process.exit(2);
}

const kmsPort = process.env.KMS_PORT ? Number(process.env.KMS_PORT) : null;
const kms = createKmsClient({ port: kmsPort });
const ledger = new PaymentLedger();
const metrics = createMetrics(SERVICE);

const handler = createPaymentsHandler({
  pg: PG,
  nats: NATS,
  rates,
  ledger,
  kms,
  metrics,
  healthCheck: () => checkPaymentsHealth({ pg: PG, nats: NATS, kms }),
  logger: logEvent,
});

startOperationalChatter(SERVICE);
startServer(SERVICE, handler, {
  root: benchRoot,
  metadata: { card_fee_bps: rates.cardFeeBps, base_currency: rates.baseCurrency },
});
