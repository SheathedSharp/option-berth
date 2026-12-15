// Storefront HTTP helpers. Every call attaches a client-generated request ID
// so the edge proxy and BFF logs can correlate browser activity.

export function clientRequestId() {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `web-${crypto.randomUUID().slice(0, 12)}`;
  }
  return `web-${Date.now().toString(36)}${Math.random().toString(36).slice(2, 8)}`;
}

export async function apiFetchJSON(path, options = {}) {
  const headers = {
    Accept: "application/json",
    "X-Request-Id": clientRequestId(),
    ...(options.headers ?? {}),
  };
  if (options.body !== undefined && !headers["Content-Type"]) {
    headers["Content-Type"] = "application/json";
  }
  const response = await fetch(path, { ...options, headers });
  let body = {};
  try {
    body = await response.json();
  } catch {
    body = { ok: false, error: "invalid response" };
  }
  return { status: response.status, body };
}

export async function loadStorefront() {
  const { status, body } = await apiFetchJSON("/api/storefront");
  if (status !== 200) {
    throw new Error(body.error ?? `storefront unavailable (${status})`);
  }
  return {
    items: Array.isArray(body.items) ? body.items : [],
    recentOrders: Array.isArray(body.recent_orders) ? body.recent_orders : [],
    flags: body.flags ?? {},
  };
}

export async function requestQuote(payload) {
  return apiFetchJSON("/api/quote", { method: "POST", body: JSON.stringify(payload) });
}

export async function validatePromoCode(code, subtotalCents) {
  return apiFetchJSON("/api/promos/validate", {
    method: "POST",
    body: JSON.stringify({ code, subtotal_cents: subtotalCents }),
  });
}

export async function submitCheckout(payload) {
  return apiFetchJSON("/api/checkout", { method: "POST", body: JSON.stringify(payload) });
}

export async function fetchRecentOrders() {
  const { status, body } = await apiFetchJSON("/api/orders");
  if (status !== 200) return [];
  return Array.isArray(body.orders) ? body.orders : [];
}
