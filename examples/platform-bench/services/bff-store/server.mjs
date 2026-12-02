#!/usr/bin/env node
// Store BFF: the only thing the storefront frontend talks to. It fans a page
// request out to auth, catalog and orders, and a checkout out to auth (mint a
// token) and orders (create the order with that token).

import { redisCmd } from "../../libs/js/clients.mjs";
import {
  fetchJSON,
  healthOf,
  log,
  logError,
  readJSON,
  sendJSON,
  startServer,
} from "../../libs/js/http.mjs";

const service = "bff-store";

function required(name) {
  const value = process.env[name];
  if (!value) {
    logError(`FATAL: ${service} requires ${name} in the environment`);
    process.exit(2);
  }
  return value.replace(/\/$/, "");
}

const AUTH_URL = required("AUTH_URL");
const CATALOG_URL = required("CATALOG_URL");
const ORDERS_URL = required("ORDERS_URL");
const REDIS = {
  host: process.env.REDIS_HOST ?? "127.0.0.1",
  port: Number(process.env.REDIS_PORT ?? 6379),
  timeoutMs: 1500,
};

async function dependencyReport() {
  const deps = {
    auth: await healthOf(AUTH_URL),
    catalog: await healthOf(CATALOG_URL),
    orders: await healthOf(ORDERS_URL),
  };
  try {
    deps.redis = { ok: (await redisCmd(REDIS, "PING")) === "PONG" };
  } catch (error) {
    deps.redis = { ok: false, detail: `${error.name}: ${error.message}` };
  }
  return deps;
}

async function storefront() {
  const catalog = await fetchJSON(`${CATALOG_URL}/items`, { timeoutMs: 2500 });
  if (catalog.status !== 200 || !Array.isArray(catalog.body.items)) {
    return {
      status: 502,
      payload: { ok: false, service, error: `svc-catalog answered ${catalog.status}` },
    };
  }
  const auth = await healthOf(AUTH_URL);
  return {
    status: 200,
    payload: {
      ok: true,
      service,
      items: catalog.body.items,
      auth: auth.ok,
      source: service,
    },
  };
}

async function checkout(body) {
  const sku = typeof body.sku === "string" && body.sku.trim() ? body.sku.trim() : "sku-atlas";
  const qty = Number.isInteger(body.qty) && body.qty > 0 ? body.qty : 1;

  const minted = await fetchJSON(`${AUTH_URL}/token`, { method: "POST", timeoutMs: 2500 });
  if (minted.status !== 200 || typeof minted.body.token !== "string") {
    return {
      status: 502,
      payload: { ok: false, service, error: `svc-auth answered ${minted.status} for /token` },
    };
  }
  const order = await fetchJSON(`${ORDERS_URL}/orders`, {
    method: "POST",
    timeoutMs: 2500,
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${minted.body.token}`,
    },
    body: JSON.stringify({ sku, qty }),
  });
  if (order.status !== 201) {
    return {
      status: order.status >= 400 ? order.status : 502,
      payload: {
        ok: false,
        service,
        error: `svc-orders answered ${order.status}`,
        detail: order.body,
      },
    };
  }
  return {
    status: 201,
    payload: { ok: true, service, order: order.body, token_issued: true },
  };
}

startServer(service, async (req, res, url) => {
  if (req.method === "GET" && url.pathname === "/health") {
    const deps = await dependencyReport();
    const failing = Object.entries(deps).filter(([, value]) => !value.ok).map(([name]) => name);
    sendJSON(res, failing.length === 0 ? 200 : 503, {
      ok: failing.length === 0,
      service,
      deps,
      ...(failing.length === 0 ? {} : { failing }),
    });
    return;
  }

  if (req.method === "GET" && url.pathname === "/api/storefront") {
    const { status, payload } = await storefront();
    sendJSON(res, status, payload);
    return;
  }

  if (req.method === "POST" && url.pathname === "/api/checkout") {
    let body;
    try {
      body = await readJSON(req);
    } catch (error) {
      sendJSON(res, 400, { ok: false, service, error: `invalid JSON body: ${error.message}` });
      return;
    }
    const { status, payload } = await checkout(body);
    sendJSON(res, status, payload);
    return;
  }

  sendJSON(res, 404, { ok: false, service, path: url.pathname });
});

log(`${service} auth=${AUTH_URL} catalog=${CATALOG_URL} orders=${ORDERS_URL}`);
