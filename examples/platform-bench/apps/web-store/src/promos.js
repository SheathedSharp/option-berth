// Promo code normalization, client-side previews and money formatting.

export function normalizePromoCode(raw) {
  return typeof raw === "string" ? raw.trim().toUpperCase() : "";
}

export function formatCurrency(cents, currency = "USD") {
  const amount = Number(cents ?? 0) / 100;
  try {
    return new Intl.NumberFormat("en-US", { style: "currency", currency }).format(amount);
  } catch {
    return `${currency} ${amount.toFixed(2)}`;
  }
}

export function previewPromoDiscount(code, subtotalCents) {
  const normalized = normalizePromoCode(code);
  if (normalized === "PROMO_SAVE10") {
    return Math.trunc((Number(subtotalCents) * 1000) / 10000);
  }
  return 0;
}

export function promoHint(code) {
  const normalized = normalizePromoCode(code);
  if (!normalized) return "Enter a promotion code at checkout.";
  if (normalized === "PROMO_SAVE10") return "PROMO_SAVE10 saves 10% on the cart subtotal.";
  return "This promotion code is not recognized.";
}
