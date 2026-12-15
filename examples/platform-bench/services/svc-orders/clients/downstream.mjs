// Downstream HTTP clients for svc-orders with correlation IDs and breakers.
import { randomUUID } from "node:crypto";

import { CircuitBreaker, CircuitOpenError } from "../../../packages/js-kit/circuit.mjs";
import { fetchJSON, healthOf } from "../../../packages/js-kit/http.mjs";
import { logEvent } from "../../../packages/js-kit/logging.mjs";

export class DownstreamError extends Error {
  constructor(service, status, body = null, message = "") {
    super(message || `${service} answered status ${status}`);
    this.name = "DownstreamError";
    this.service = service;
    this.status = status;
    this.body = body;
  }
}

function trimBase(url) {
  return String(url || "").replace(/\/$/, "");
}

function correlationId(provided) {
  return provided || `ord-${randomUUID().replaceAll("-", "").slice(0, 16)}`;
}

export function createDownstreamClients(config, options = {}) {
  const { fetchJSONImpl = fetchJSON, healthOfImpl = healthOf, logger = logEvent } = options;
  const timeoutMs = config.timeoutMs ?? 3000;
  const breakers = {
    identity: new CircuitBreaker("identity", { failureThreshold: config.circuitThreshold ?? 5, recoveryTimeoutMs: config.circuitCooldownMs ?? 5000 }),
    catalog: new CircuitBreaker("catalog", { failureThreshold: config.circuitThreshold ?? 5, recoveryTimeoutMs: config.circuitCooldownMs ?? 5000 }),
    pricing: new CircuitBreaker("pricing", { failureThreshold: config.circuitThreshold ?? 5, recoveryTimeoutMs: config.circuitCooldownMs ?? 5000 }),
    inventory: new CircuitBreaker("inventory", { failureThreshold: config.circuitThreshold ?? 5, recoveryTimeoutMs: config.circuitCooldownMs ?? 5000 }),
    payments: new CircuitBreaker("payments", { failureThreshold: config.circuitThreshold ?? 5, recoveryTimeoutMs: config.circuitCooldownMs ?? 5000 }),
  };

  async function call(service, baseUrl, path, { method = "GET", body = null, headers = {}, requestId } = {}) {
    const breaker = breakers[service];
    if (breaker && !breaker.allow()) {
      throw new DownstreamError(service, 503, { ok: false, error: "circuit open" }, `${service} circuit open`);
    }
    const rid = correlationId(requestId);
    const mergedHeaders = { ...headers, "X-Request-Id": rid };
    if (body !== null && body !== undefined) {
      mergedHeaders["Content-Type"] ??= "application/json";
    }
    try {
      const response = await fetchJSONImpl(`${trimBase(baseUrl)}${path}`, {
        method,
        body: body === null || body === undefined ? null : typeof body === "string" ? body : JSON.stringify(body),
        headers: mergedHeaders,
        timeoutMs,
      });
      if (breaker) {
        if (response.status >= 500) breaker.recordFailure();
        else breaker.recordSuccess();
      }
      return response;
    } catch (error) {
      if (breaker) breaker.recordFailure();
      throw new DownstreamError(service, 0, null, `${service} unavailable: ${error.message}`);
    }
  }

  return {
    breakers,
    requestId: correlationId,

    async health(service) {
      const bases = {
        identity: config.identityUrl,
        catalog: config.catalogUrl,
        pricing: config.pricingUrl,
        inventory: config.inventoryUrl,
        payments: config.paymentsUrl,
      };
      return healthOfImpl(trimBase(bases[service]));
    },

    async mintToken(subject = "checkout-saga", requestId) {
      return call("identity", config.identityUrl, "/token", {
        method: "POST", body: { sub: subject }, requestId,
      });
    },

    async verifyToken(token, requestId) {
      return call("identity", config.identityUrl, "/verify", {
        method: "POST", body: { token }, requestId,
      });
    },

    async mintAndVerify(subject = "checkout-saga", requestId) {
      const minted = await this.mintToken(subject, requestId);
      if (minted.status !== 200 || !minted.body?.token) {
        throw new DownstreamError("identity", minted.status, minted.body, "identity unavailable");
      }
      const verified = await this.verifyToken(minted.body.token, requestId);
      if (verified.status !== 200 || !verified.body?.valid) {
        throw new DownstreamError("identity", verified.status, verified.body, "identity token invalid");
      }
      return { token: minted.body.token, kid: minted.body.kid, sub: minted.body.sub, verified: verified.body };
    },

    async fetchCatalogItem(sku, requestId) {
      return call("catalog", config.catalogUrl, `/items/${encodeURIComponent(sku)}`, { requestId });
    },

    async quote({ sku, qty, promoCode = "", region = "", priority = "" }, requestId) {
      return call("pricing", config.pricingUrl, "/quote", {
        method: "POST",
        body: { sku, qty, promo_code: promoCode, region, priority },
        requestId,
      });
    },

    async quoteBreakdown({ sku, qty, promoCode = "", region = "", priority = "" }, requestId) {
      return call("pricing", config.pricingUrl, "/quote/breakdown", {
        method: "POST",
        body: { sku, qty, promo_code: promoCode, region, priority },
        requestId,
      });
    },

    async validatePromo(code, subtotalCents, requestId) {
      return call("pricing", config.pricingUrl, "/promos/validate", {
        method: "POST", body: { code, subtotal_cents: subtotalCents }, requestId,
      });
    },

    async reserve({ sku, qty, orderId }, requestId) {
      return call("inventory", config.inventoryUrl, "/reserve", {
        method: "POST", body: { sku, qty, order_id: orderId }, requestId,
      });
    },

    async authorizePayment({ orderRef, amountCents, currency = "USD", idempotencyKey }, requestId) {
      return call("payments", config.paymentsUrl, "/authorize", {
        method: "POST",
        body: {
          order_ref: orderRef,
          amount_cents: amountCents,
          currency,
          idempotency_key: idempotencyKey,
        },
        requestId,
      });
    },

    async releaseReservation({ orderId }, requestId) {
      return call("inventory", config.inventoryUrl, "/release", {
        method: "POST", body: { order_id: orderId }, requestId,
      });
    },

    async cancelAuthorization({ paymentId }, requestId) {
      return call("payments", config.paymentsUrl, `/authorize/${encodeURIComponent(paymentId)}/void`, {
        method: "POST", body: {}, requestId,
      });
    },

    breakerSnapshot() {
      return Object.fromEntries(
        Object.entries(breakers).map(([name, breaker]) => [name, breaker.snapshot()]),
      );
    },

    async logCircuitOpen(service, orderId) {
      logger("svc-orders", "WARN", "downstream circuit open", { downstream: service, order_id: orderId });
    },

    isCircuitOpenError(error) {
      return error instanceof CircuitOpenError;
    },
  };
}
