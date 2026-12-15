// Inventory health panel for the admin console.

export function summarizeInventory(stock) {
  let available = 0;
  let reserved = 0;
  const low = [];
  for (const row of stock ?? []) {
    const avail = Number(row.available ?? 0);
    const res = Number(row.reserved ?? 0);
    available += avail;
    reserved += res;
    if (avail <= 10) low.push({ sku: row.sku, available: avail });
  }
  return {
    skus: (stock ?? []).length,
    available,
    reserved,
    lowStock: low.sort((a, b) => a.available - b.available),
  };
}

export function renderInventory(container, stock) {
  if (!container) return;
  const summary = summarizeInventory(stock);
  container.textContent = "";
  const headline = document.createElement("p");
  headline.textContent = `${summary.skus} SKUs · ${summary.available} available · ${summary.reserved} reserved`;
  container.appendChild(headline);
  if (summary.lowStock.length) {
    const alert = document.createElement("p");
    alert.className = "alert";
    alert.textContent = `Low stock: ${summary.lowStock.map((item) => `${item.sku} (${item.available})`).join(", ")}`;
    container.appendChild(alert);
  }
}
