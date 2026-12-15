// Service health rendering and admin bootstrap.

export async function adminHealth(base = "") {
  const res = await fetch(`${base}/health`);
  return res.json();
}

export function summarizeHealth(payload) {
  const deps = payload?.deps ?? {};
  const failing = Object.entries(deps).filter(([, value]) => value !== "ok").map(([name]) => name);
  return { ok: Boolean(payload?.ok) && failing.length === 0, failing, deps };
}

export async function bootstrapAdmin() {
  if (typeof document === "undefined") return;
  const panel = document.getElementById("panel");
  if (!panel) return;
  const metricsEl = document.createElement("section");
  metricsEl.id = "metrics";
  const ordersEl = document.createElement("section");
  ordersEl.id = "orders";
  const healthEl = document.createElement("section");
  healthEl.id = "health";
  panel.textContent = "";
  panel.append(metricsEl, ordersEl, healthEl);

  const dashboard = await adminFetch("/api/dashboard");
  if (dashboard.status === 200) {
    renderMetrics(metricsEl, dashboard.body);
    renderOrdersTable(ordersEl, dashboard.body.orders ?? []);
  } else {
    metricsEl.textContent = "Dashboard unavailable";
  }
  const health = await adminFetch("/health");
  const summary = summarizeHealth(health.body);
  healthEl.textContent = summary.ok ? "All dependencies healthy" : `Failing: ${summary.failing.join(", ")}`;
}

if (typeof document !== "undefined") {
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", () => { void bootstrapAdmin(); });
  } else {
    void bootstrapAdmin();
  }
}
