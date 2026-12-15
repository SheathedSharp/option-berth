// Client-side cart line management.

export function createCart() {
  const lines = [];
  return {
    add(sku, qty = 1) {
      const existing = lines.find((line) => line.sku === sku);
      if (existing) existing.qty += qty;
      else lines.push({ sku, qty });
    },
    remove(sku) {
      const index = lines.findIndex((line) => line.sku === sku);
      if (index >= 0) lines.splice(index, 1);
    },
    update(sku, qty) {
      const existing = lines.find((line) => line.sku === sku);
      if (!existing) return;
      if (qty <= 0) {
        lines.splice(lines.indexOf(existing), 1);
      } else {
        existing.qty = qty;
      }
    },
    lines() {
      return lines.map((line) => ({ ...line }));
    },
    count() {
      return lines.reduce((sum, line) => sum + line.qty, 0);
    },
    clear() {
      lines.length = 0;
    },
  };
}

export function cartToCheckoutPayload(cartLines, promoCode = "", extra = {}) {
  const first = cartLines[0] ?? { sku: "", qty: 1 };
  const qty = cartLines.reduce((sum, line) => sum + Number(line.qty ?? 0), 0) || 1;
  return {
    sku: first.sku,
    qty,
    promo_code: normalizePromoCode(promoCode),
    ...extra,
  };
}
