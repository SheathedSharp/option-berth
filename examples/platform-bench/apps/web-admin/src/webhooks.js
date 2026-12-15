// Webhook delivery audit helpers.

export function summarizeDeliveries(deliveries) {
  const bySubject = {};
  for (const delivery of deliveries ?? []) {
    const subject = delivery.event_subject ?? "unknown";
    bySubject[subject] = (bySubject[subject] ?? 0) + 1;
  }
  return {
    total: (deliveries ?? []).length,
    bySubject,
    latest: (deliveries ?? [])[0] ?? null,
  };
}

export function verifySignatureShape(signature) {
  return typeof signature === "string" && /^[0-9a-f]{64}$/.test(signature);
}

export function renderWebhooks(container, deliveries) {
  if (!container) return;
  const summary = summarizeDeliveries(deliveries);
  container.textContent = "";
  const line = document.createElement("p");
  line.textContent = `${summary.total} delivery record(s)`;
  container.appendChild(line);
  const list = document.createElement("ul");
  for (const delivery of deliveries ?? []) {
    const item = document.createElement("li");
    const valid = verifySignatureShape(delivery.signature);
    item.textContent = `${delivery.event_subject} · ${delivery.order_id || "(no order)"} · ${delivery.status} · signature ${valid ? "ok" : "invalid"}`;
    list.appendChild(item);
  }
  container.appendChild(list);
}
