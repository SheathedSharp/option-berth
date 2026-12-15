// Storefront read model: catalog + pricing + promo preview + cart assembly.
import { CircuitBreaker } from "../../../packages/js-kit/circuit.mjs";
import { redisCmd } from "../../../packages/js-kit/clients.mjs";
import { fetchJSON, healthOf } from "../../../packages/js-kit/http.mjs";

export const SERVICE = "bff-store";
export const CACHE_KEY = "bff:storefront:v1";
export const CACHE_TTL_S = 5;

function trimBase(value) {
  return String(value || "").replace(/\/$/, "");
}

export function assembleCart(items, requestedLines = []) {
  const bySku = new Map(items.map((item) => [item.sku, item]));
  const lines = [];
  const unknown = [];
  for (const line of requestedLines) {
    const sku = typeof line?.sku === "string" ? line.sku.trim() : "";
    const qty = Number(line?.qty ?? 1);
    if (!sku || !Number.isInteger(qty) || qty <= 0) continue;
    const catalogItem = bySku.get(sku);
    if (!catalogItem) {
      unknown.push(sku);
      continue;
    }
    const unitPrice = Number(catalogItem.price_cents ?? 0);
    lines.push({
      sku,
      name: catalogItem.name ?? sku,
      category: catalogItem.category ?? "",
      qty,
      unit_price_cents: unitPrice,
      line_total_cents: unitPrice * qty,
    });
  }
  const subtotal = lines.reduce((sum, line) => sum + line.line_total_cents, 0);
  const itemCount = lines.reduce((sum, line) => sum + line.qty, 0);
  return { lines, unknown, subtotal_cents: subtotal, item_count: itemCount };
}

export function createStorefrontAggregator({
  identityUrl,
  catalogUrl,
  pricingUrl,
  ordersUrl,
  redisConfig,
  fetchJSONImpl = fetchJSON,
  healthOfImpl = healthOf,
  redisCmdImpl = redisCmd,
  metrics = null,
  breaker = new CircuitBreaker("catalog", { failureThreshold: 5, recoveryTimeoutMs: 5000 }),
}) {
  const urls = {
    identity: trimBase(identityUrl),
    catalog: trimBase(catalogUrl),
    pricing: trimBase(pricingUrl),
    orders: trimBase(ordersUrl),
  };
  const cacheState = { hits: 0, misses: 0, writes: 0, errors: 0 };

  async function cacheGet(key) {
    try {
      const raw = await redisCmdImpl(redisConfig, "GET", key);
      if (!raw) {
        cacheState.misses += 1;
        return null;
      }
      const parsed = JSON.parse(raw);
      if (parsed && Array.isArray(parsed.items)) {
        cacheState.hits += 1;
        return parsed;
      }
      cacheState.misses += 1;
      return null;
    } catch {
      cacheState.errors += 1;
      return null;
    }
  }

  async function cacheSet(key, value, ttlSeconds = CACHE_TTL_S) {
    try {
      await redisCmdImpl(redisConfig, "SET", key, JSON.stringify(value), "EX", String(ttlSeconds));
      cacheState.writes += 1;
      return true;
    } catch {
      cacheState.errors += 1;
      return false;
    }
  }

  async function fetchCatalog() {
    if (!breaker.allow()) {
      return { status: 503, body: { ok: false, service: SERVICE, error: "catalog circuit open" } };
    }
    try {
      const response = await fetchJSONImpl(`${urls.catalog}/items`, { timeoutMs: 2500 });
      if (response.status >= 500) breaker.recordFailure();
      else breaker.recordSuccess();
      return response;
    } catch (error) {
      breaker.recordFailure();
      return { status: 0, body: { ok: false, error: error.message } };
    }
  }

  async function fetchOrders() {
    try {
      return await fetchJSONImpl(`${urls.orders}/orders`, { timeoutMs: 2500 });
    } catch (error) {
      return { status: 503, body: { ok: false, orders: [], error: error.message } };
    }
  }

  return {
    urls,
    cacheState,
    breaker,

    async loadStorefront({ useCache = true } = {}) {
      if (useCache) {
        const cached = await cacheGet(CACHE_KEY);
        if (cached) {
          return {
            status: 200,
            body: {
              ok: true,
              items: cached.items,
              recent_orders: cached.recent_orders ?? [],
              flags: cached.flags ?? {},
              cached: true,
            },
          };
        }
      }
      const [catalog, orders] = await Promise.all([fetchCatalog(), fetchOrders()]);
      if (catalog.status !== 200) {
        metrics?.increment("storefront_errors", 1, { stage: "catalog" });
        return { status: 502, body: { ok: false, service: SERVICE } };
      }
      const items = catalog.body.items ?? [];
      const body = {
        ok: true,
        items,
        recent_orders: orders.body.orders ?? [],
        flags: catalog.body.flags ?? {},
      };
      if (items.length > 0) {
        await cacheSet(CACHE_KEY, { items, recent_orders: body.recent_orders, flags: body.flags });
      }
      metrics?.increment("storefront_loads", 1);
      return { status: 200, body };
    },

    async invalidateCache() {
      try {
        await redisCmdImpl(redisConfig, "DEL", CACHE_KEY);
        return true;
      } catch {
        cacheState.errors += 1;
        return false;
      }
    },

    async catalogItem(sku) {
      const response = await fetchJSONImpl(`${urls.catalog}/items/${encodeURIComponent(sku)}`, { timeoutMs: 2500 });
      return response;
    },

    async previewCart(lineItems = []) {
      const catalog = await fetchCatalog();
      if (catalog.status !== 200) {
        return { status: 502, body: { ok: false, service: SERVICE } };
      }
      const cart = assembleCart(catalog.body.items ?? [], lineItems);
      return { status: 200, body: { ok: true, cart } };
    },

    async previewQuote(payload) {
      const response = await fetchJSONImpl(`${urls.pricing}/quote`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
        timeoutMs: 3000,
      });
      return response;
    },

    async previewBreakdown(payload) {
      return fetchJSONImpl(`${urls.pricing}/quote/breakdown`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
        timeoutMs: 3000,
      });
    },

    async validatePromo(code, subtotalCents) {
      return fetchJSONImpl(`${urls.pricing}/promos/validate`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code, subtotal_cents: subtotalCents }),
        timeoutMs: 2500,
      });
    },

    async checkout(body) {
      return fetchJSONImpl(`${urls.orders}/orders`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
        timeoutMs: 4000,
      });
    },

    async listOrders() {
      const response = await fetchJSONImpl(`${urls.orders}/orders`, { timeoutMs: 2500 });
      return response;
    },

    async deps() {
      const [identity, catalog, pricing, orders] = await Promise.all([
        healthOfImpl(urls.identity),
        healthOfImpl(urls.catalog),
        healthOfImpl(urls.pricing),
        healthOfImpl(urls.orders),
      ]);
      let redis;
      try {
        redis = { ok: (await redisCmdImpl(redisConfig, "PING")) === "PONG" };
      } catch (error) {
        redis = { ok: false, detail: error.message };
      }
      return { identity, catalog, pricing, orders, redis };
    },

    cacheStats() {
      return { ...cacheState, key: CACHE_KEY, ttl_s: CACHE_TTL_S };
    },
  };
}
