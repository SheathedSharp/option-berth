export function summarizeOrders(rows) {
  return (rows ?? []).map((row) => ({ id: row.id, total_cents: row.total_cents, status: row.status }));
}