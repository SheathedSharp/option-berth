// HTTP routes for the storefront BFF.
import { readJSON, sendJSON } from "../../../packages/js-kit/http.mjs";
import { createMetrics } from "../../../packages/js-kit/metrics.mjs";

export const SERVICE = "bff-store";

export function createStorefrontHandler({
  aggregator,
  service = SERVICE,
  metrics = createMetrics(service),
  healthCheck = null,
  logger = null,
  clock = () => performance.now(),
}) {
  const healthFn = healthCheck ?? (() => aggregator.deps());

  async function readBody(req) {
    try {
      const body = await readJSON(req);
      return { ok: true, body: body && typeof body === "object" ? body : {} };
    } catch {
      return { ok: false, body: null };
    }
  }

  return async function handleStorefront(req, res, url) {
    const started = clock();
    try {
      if (req.method === "GET" && url.pathname === "/health") {
        const report = await healthFn();
        const failing = Object.entries(report).filter(([, value]) => !value.ok).map(([key]) => key);
        sendJSON(res, failing.length === 0 ? 200 : 503, {
          ok: failing.length === 0, service, deps: report,
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/metrics") {
        sendJSON(res, 200, {
          ok: true,
          service,
          cache: aggregator.cacheStats?.(),
          breaker: aggregator.breaker?.snapshot?.(),
          metrics: metrics.snapshot(),
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/api/storefront") {
        const result = await aggregator.loadStorefront();
        sendJSON(res, result.status, result.body);
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/quote") {
        const { ok, body } = await readBody(req);
        if (!ok) {
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        try {
          const upstream = await aggregator.previewQuote(body);
          sendJSON(res, upstream.status, upstream.body);
        } catch (error) {
          logger?.(service, "WARN", "pricing proxy failed", { error: error.message });
          sendJSON(res, 502, { ok: false, service, error: "pricing unavailable" });
        }
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/quote/breakdown") {
        const { ok, body } = await readBody(req);
        if (!ok) {
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        try {
          const upstream = await aggregator.previewBreakdown(body);
          sendJSON(res, upstream.status, upstream.body);
        } catch (error) {
          sendJSON(res, 502, { ok: false, service, error: "pricing unavailable" });
        }
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/promos/validate") {
        const { ok, body } = await readBody(req);
        if (!ok) {
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        try {
          const upstream = await aggregator.validatePromo(body.code ?? "", Number(body.subtotal_cents ?? 0));
          sendJSON(res, upstream.status, upstream.body);
        } catch (error) {
          sendJSON(res, 502, { ok: false, service, error: "pricing unavailable" });
        }
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/cart/preview") {
        const { ok, body } = await readBody(req);
        if (!ok) {
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        const lines = Array.isArray(body.items) ? body.items : [];
        const result = await aggregator.previewCart(lines);
        sendJSON(res, result.status, result.body);
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/checkout") {
        const { ok, body } = await readBody(req);
        if (!ok) {
          sendJSON(res, 400, { ok: false, error: "invalid json" });
          return;
        }
        try {
          const upstream = await aggregator.checkout(body);
          sendJSON(res, upstream.status, upstream.body);
        } catch (error) {
          logger?.(service, "WARN", "orders proxy failed", { error: error.message });
          sendJSON(res, 502, { ok: false, service, error: "orders unavailable" });
        }
        return;
      }
      if (req.method === "GET" && url.pathname === "/api/orders") {
        try {
          const upstream = await aggregator.listOrders();
          sendJSON(res, upstream.status, upstream.body);
        } catch (error) {
          sendJSON(res, 502, { ok: false, service, error: "orders unavailable" });
        }
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/cache/invalidate") {
        const done = await aggregator.invalidateCache();
        sendJSON(res, 200, { ok: true, invalidated: done });
        return;
      }
      sendJSON(res, 404, { ok: false, path: url.pathname });
    } finally {
      metrics.observe("request_latency_ms", clock() - started);
    }
  };
}
