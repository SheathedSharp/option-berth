export async function checkout(sku, qty, promoCode = "") {
  const res = await fetch("/api/checkout", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sku, qty, promo_code: promoCode }),
  });
  return { status: res.status, body: await res.json() };
}