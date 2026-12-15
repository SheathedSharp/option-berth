// Admin dashboard metrics cards and formatting helpers.

export async function fetchDashboard(base = "") {
  const res = await fetch(`${base}/api/dashboard`);
  return res.json();
}

export function summarizeCounts(counts = {}) {
  return [
    { key: "orders", label: "Orders", value: Number(counts.orders ?? 0) },
    { key: "shipments", label: "Shipments", value: Number(counts.shipments ?? 0) },
    { key: "receipts", label: "Fulfillment receipts", value: Number(counts.receipts ?? 0) },
    { key: "webhooks", label: "Webhook deliveries", value: Number(counts.webhooks ?? 0) },
    { key: "inventory_skus", label: "Inventory SKUs", value: Number(counts.inventory_skus ?? 0) },
  ];
}

export function formatAdminMoney(cents, currency = "USD") {
  const amount = Number(cents ?? 0) / 100;
  return `${currency} ${amount.toFixed(2)}`;
}

export function renderMetrics(container, dashboard) {
  if (!container) return;
  container.textContent = "";
  const grid = document.createElement("div");
  grid.className = "metric-grid";
  for (const card of summarizeCounts(dashboard.counts)) {
    const el = document.createElement("article");
    el.className = "metric-card";
    el.dataset.metric = card.key;
    const label = document.createElement("span");
    label.className = "metric-label";
    label.textContent = card.label;
    const value = document.createElement("strong");
    value.textContent = String(card.value);
    el.append(label, value);
    grid.appendChild(el);
  }
  container.appendChild(grid);
}
