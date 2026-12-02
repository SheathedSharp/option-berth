export function createCart() {
  const lines = [];
  return {
    add(sku, qty = 1) {
      lines.push({ sku, qty });
    },
    lines() {
      return [...lines];
    },
  };
}