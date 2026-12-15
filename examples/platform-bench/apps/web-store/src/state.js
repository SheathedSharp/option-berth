// Small observable store state for the storefront UI.

export function createStoreState(initial = {}) {
  const state = {
    items: [],
    filteredItems: [],
    filters: { query: "", category: "", sort: "sku" },
    cart: [],
    promoCode: "",
    flags: {},
    lastOrder: null,
    error: null,
    ...initial,
  };
  const listeners = new Set();

  function notify() {
    for (const listener of listeners) {
      try {
        listener(snapshot());
      } catch {
        // A broken listener must not break state updates.
      }
    }
  }

  function snapshot() {
    return {
      ...state,
      filters: { ...state.filters },
      cart: state.cart.map((line) => ({ ...line })),
    };
  }

  return {
    get state() {
      return snapshot();
    },
    subscribe(listener) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    setItems(items) {
      state.items = [...(items ?? [])];
      notify();
    },
    setFilter(patch) {
      state.filters = { ...state.filters, ...patch };
      notify();
    },
    setCart(lines) {
      state.cart = (lines ?? []).map((line) => ({ ...line }));
      notify();
    },
    setPromoCode(code) {
      state.promoCode = String(code ?? "");
      notify();
    },
    setFlags(flags) {
      state.flags = { ...(flags ?? {}) };
      notify();
    },
    setLastOrder(order) {
      state.lastOrder = order;
      notify();
    },
    setError(error) {
      state.error = error ? String(error) : null;
      notify();
    },
  };
}

export function cartSubtotal(cartLines) {
  return (cartLines ?? []).reduce((sum, line) => {
    const unit = Number(line.unit_price_cents ?? 0);
    const qty = Number(line.qty ?? 0);
    return sum + unit * qty;
  }, 0);
}
