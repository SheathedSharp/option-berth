// Admin API helpers with request correlation headers.

export function adminRequestId() {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `admin-${crypto.randomUUID().slice(0, 12)}`;
  }
  return `admin-${Date.now().toString(36)}${Math.random().toString(36).slice(2, 8)}`;
}

export async function adminFetch(path, options = {}) {
  const headers = {
    Accept: "application/json",
    "X-Request-Id": adminRequestId(),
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

export async function fetchSLA() {
  return adminFetch("/api/sla");
}

export async function fetchReconciliation() {
  return adminFetch("/api/reconciliation");
}

export async function fetchInventory() {
  return adminFetch("/api/inventory");
}

export async function fetchWebhooks() {
  return adminFetch("/api/webhooks");
}

export async function fetchVersion() {
  return adminFetch("/version");
}
