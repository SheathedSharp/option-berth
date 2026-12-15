#!/usr/bin/env node

import path from "node:path";
import { fileURLToPath } from "node:url";

import { startServer } from "../../packages/js-kit/http.mjs";
import { logEvent, startOperationalChatter } from "../../packages/js-kit/logging.mjs";
import { createMetrics } from "../../packages/js-kit/metrics.mjs";
import { createStorefrontAggregator } from "./aggregator/storefront.mjs";
import { SERVICE, createStorefrontHandler } from "./routes/storefront.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, "../.."));

function required(name) {
  const value = process.env[name];
  if (!value) {
    process.exit(2);
  }
  return value.replace(/\/$/, "");
}

const IDENTITY_URL = required("IDENTITY_URL");
const CATALOG_URL = required("CATALOG_URL");
const PRICING_URL = required("PRICING_URL");
const ORDERS_URL = required("ORDERS_URL");
const REDIS = {
  host: process.env.REDIS_HOST ?? "127.0.0.1",
  port: Number(process.env.REDIS_PORT ?? 6379),
  timeoutMs: 1500,
};

const metrics = createMetrics(SERVICE);
const aggregator = createStorefrontAggregator({
  identityUrl: IDENTITY_URL,
  catalogUrl: CATALOG_URL,
  pricingUrl: PRICING_URL,
  ordersUrl: ORDERS_URL,
  redisConfig: REDIS,
  metrics,
});

const handler = createStorefrontHandler({
  aggregator,
  service: SERVICE,
  metrics,
  logger: logEvent,
});

startOperationalChatter(SERVICE);
startServer(SERVICE, handler, { root: benchRoot });
