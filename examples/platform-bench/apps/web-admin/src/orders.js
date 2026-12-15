// Order table helpers for the admin console.

export function summarizeOrders(rows) {
  return (rows ?? []).map((row) => ({
    id: row.id,
    sku: row.sku,
    qty: Number(row.qty ?? 0),
    total_cents: Number(row.total_cents ?? 0),
    status: row.status,
    priority: row.priority,
    shipment_status: row.shipment?.status ?? "unshipped",
    has_receipt: Boolean(row.fulfillment_receipt),
  }));
}

export function filterOrdersByStatus(rows, status = "") {
  if (!status) return summarizeOrders(rows);
  return summarizeOrders(rows).filter((row) => row.status === status);
}

export function renderOrdersTable(container, orders) {
  if (!container) return;
  container.textContent = "";
  const table = document.createElement("table");
  table.className = "orders-table";
  const header = document.createElement("tr");
  for (const label of ["Order", "SKU", "Qty", "Total", "Status", "Fulfillment"]) {
    const th = document.createElement("th");
    th.textContent = label;
    header.appendChild(th);
  }
  const thead = document.createElement("thead");
  thead.appendChild(header);
  const tbody = document.createElement("tbody");
  for (const order of summarizeOrders(orders)) {
    const tr = document.createElement("tr");
    tr.dataset.orderId = order.id;
    const cells = [
      order.id,
      order.sku,
      String(order.qty),
      formatAdminMoney(order.total_cents),
      order.status,
      order.has_receipt ? "receipt recorded" : order.shipment_status,
    ];
    for (const value of cells) {
      const td = document.createElement("td");
      td.textContent = value;
      tr.appendChild(td);
    }
    tbody.appendChild(tr);
  }
  table.append(thead, tbody);
  container.appendChild(table);
}
