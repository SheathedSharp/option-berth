// Promotional code allowlist and eligibility checks for svc-orders.

export const SUPPORTED_PROMO_CODES = new Set(["", "PROMO_SAVE10"]);

export const PROMO_CATALOG = Object.freeze({
  PROMO_SAVE10: Object.freeze({
    code: "PROMO_SAVE10",
    description: "10% off the cart subtotal",
    kind: "percent",
    valueBps: 1000,
    minSubtotalCents: 1,
    maxDiscountCents: 0,
    exclusive: false,
  }),
});

export function normalizePromo(raw) {
  return typeof raw === "string" ? raw.trim().toUpperCase() : "";
}

export function isSupportedPromo(raw) {
  return SUPPORTED_PROMO_CODES.has(normalizePromo(raw));
}

export function supportedPromoCodes() {
  return [...SUPPORTED_PROMO_CODES].sort();
}

export function describePromo(raw) {
  const code = normalizePromo(raw);
  return PROMO_CATALOG[code] ?? null;
}

export function validatePromoForCheckout(raw) {
  const code = normalizePromo(raw);
  if (!SUPPORTED_PROMO_CODES.has(code)) {
    return {
      ok: false,
      code,
      reason: "unsupported promo code",
      error: "unsupported promo code",
    };
  }
  return { ok: true, code, reason: "" };
}

export function estimatePromoDiscount(raw, subtotalCents) {
  const definition = describePromo(raw);
  if (!definition || subtotalCents <= 0) return 0;
  if (subtotalCents < definition.minSubtotalCents) return 0;
  let discount = 0;
  if (definition.kind === "percent") {
    discount = Math.trunc((subtotalCents * definition.valueBps) / 10000);
  } else if (definition.kind === "fixed") {
    discount = definition.valueCents ?? 0;
  }
  if (definition.maxDiscountCents > 0) {
    discount = Math.min(discount, definition.maxDiscountCents);
  }
  return Math.max(0, Math.min(subtotalCents, discount));
}
