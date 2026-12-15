// Checkout submission and page bootstrap.

export async function checkout(sku, qty, promoCode = "") {
  const res = await fetch("/api/checkout", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sku, qty, promo_code: promoCode }),
  });
  return { status: res.status, body: await res.json() };
}

export async function bootstrapStorefront() {
  if (typeof document === "undefined") return;
  const app = document.getElementById("app");
  if (!app) return;
  const state = createStoreState();
  const catalogEl = document.createElement("section");
  catalogEl.id = "catalog";
  const cartEl = document.createElement("section");
  cartEl.id = "cart-summary";
  const statusEl = document.createElement("p");
  statusEl.id = "status";
  app.textContent = "";
  app.append(catalogEl, cartEl, statusEl);

  const cart = createCart();
  function refreshCartView() {
    const subtotal = cartSubtotal(cart.lines().map((line) => ({
      ...line,
      unit_price_cents: state.state.items.find((item) => item.sku === line.sku)?.price_cents ?? 0,
    })));
    cartEl.textContent = `Cart: ${cart.count()} item(s), subtotal ${formatCurrency(subtotal)}`;
    state.setCart(cart.lines());
  }

  try {
    const storefront = await loadStorefront();
    state.setItems(storefront.items);
    state.setFlags(storefront.flags);
    renderCatalog(catalogEl, storefront.items, (item) => {
      cart.add(item.sku, 1);
      refreshCartView();
    });
    statusEl.textContent = `${storefront.items.length} products loaded`;
  } catch (error) {
    state.setError(error);
    statusEl.textContent = `Storefront unavailable: ${error.message}`;
  }
}

if (typeof document !== "undefined") {
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", () => { void bootstrapStorefront(); });
  } else {
    void bootstrapStorefront();
  }
}
