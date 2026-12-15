#!/usr/bin/env node

import path from "node:path";
import { fileURLToPath } from "node:url";

import { CONTRACT_VERSION, DEFAULT_CURRENCY, DEFAULT_PRIORITY } from "../../packages/js-contracts/generated.mjs";
import { startServer } from "../../packages/js-kit/http.mjs";
import { startOperationalChatter } from "../../packages/js-kit/logging.mjs";
import { createMetrics } from "../../packages/js-kit/metrics.mjs";
import { createDownstreamClients } from "./clients/downstream.mjs";
import { OrderRepository } from "./repository/orders.mjs";
import { SERVICE, checkOrderHealth, createOrdersHandler } from "./routes/orders.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));
const BUILD_TAG = process.env.ORDERS_BUILD_TAG || "v2";

function required(name) {
  const value = process.env[name];
  if (!value) {
    process.stderr.write(
      JSON.stringify({ level: "ERROR", service: SERVICE, msg: `${name} is required`, code: "missing_env" }) + "\n",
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

const clients = createDownstreamClients({
  identityUrl: IDENTITY_URL,
  catalogUrl: CATALOG_URL,
  pricingUrl: PRICING_URL,
  inventoryUrl: INVENTORY_URL,
  paymentsUrl: PAYMENTS_URL,
  timeoutMs: 3000,
});
const repository = new OrderRepository(PG);
const metrics = createMetrics(SERVICE);

const handler = createOrdersHandler({
  clients,
  repository,
  buildTag: BUILD_TAG,
  contractVersion: CONTRACT_VERSION,
  defaultCurrency: DEFAULT_CURRENCY,
  defaultPriority: DEFAULT_PRIORITY,
  metrics,
  healthCheck: () => checkOrderHealth({
    pg: PG,
    nats: NATS,
    clients,
    buildTag: BUILD_TAG,
  }),
});

startOperationalChatter(SERVICE);
startServer(SERVICE, handler, {
  root: benchRoot,
  metadata: { build_tag: BUILD_TAG, contract_version: CONTRACT_VERSION },
});
