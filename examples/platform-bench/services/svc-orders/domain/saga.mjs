// Order lifecycle state machine for the checkout saga.

export const ORDER_STATES = Object.freeze([
  "draft",
  "reserved",
  "authorized",
  "confirmed",
  "fulfilled",
  "cancelled",
  "failed",
]);

const TRANSITIONS = Object.freeze({
  draft: new Set(["reserved", "cancelled", "failed"]),
  reserved: new Set(["authorized", "cancelled", "failed"]),
  authorized: new Set(["confirmed", "cancelled", "failed"]),
  confirmed: new Set(["fulfilled", "cancelled"]),
  fulfilled: new Set([]),
  cancelled: new Set([]),
  failed: new Set([]),
});

export function isValidOrderState(state) {
  return ORDER_STATES.includes(state);
}

export function canTransition(from, to) {
  if (!isValidOrderState(from) || !isValidOrderState(to)) return false;
  if (from === to) return true;
  return TRANSITIONS[from].has(to);
}

export class InvalidOrderTransitionError extends Error {
  constructor(from, to) {
    super(`cannot transition order from ${from} to ${to}`);
    this.name = "InvalidOrderTransitionError";
    this.from = from;
    this.to = to;
  }
}

export class OrderSaga {
  constructor(orderId, { sku = "", qty = 0, now = Date.now } = {}) {
    this.orderId = orderId;
    this.sku = sku;
    this.qty = qty;
    this.state = "draft";
    this.history = [];
    this._now = now;
    this.failureReason = null;
  }

  transition(to, detail = "") {
    if (!canTransition(this.state, to)) {
      throw new InvalidOrderTransitionError(this.state, to);
    }
    const from = this.state;
    this.state = to;
    this.history.push({
      from,
      to,
      at: new Date(this._now()).toISOString(),
      detail,
    });
    return this;
  }

  fail(reason) {
    this.failureReason = String(reason || "unknown error");
    if (this.state !== "failed" && this.state !== "cancelled" && this.state !== "fulfilled") {
      this.transition("failed", this.failureReason);
    }
    return this;
  }

  cancel(reason = "") {
    if (this.state !== "cancelled" && this.state !== "fulfilled" && this.state !== "failed") {
      this.transition("cancelled", reason);
    }
    return this;
  }

  isTerminal() {
    return ["fulfilled", "cancelled", "failed"].includes(this.state);
  }

  snapshot() {
    return {
      order_id: this.orderId,
      sku: this.sku,
      qty: this.qty,
      state: this.state,
      terminal: this.isTerminal(),
      failure_reason: this.failureReason,
      history: this.history.map((entry) => ({ ...entry })),
    };
  }
}

export function createOrderSaga({ orderId, sku = "", qty = 0, now = Date.now } = {}) {
  return new OrderSaga(orderId, { sku, qty, now });
}

// The canonical step order of the checkout saga. Tests and diagnostics use this
// to assert that each downstream effect happens in a valid state sequence.
export const SAGA_STEPS = Object.freeze([
  "identity_mint",
  "pricing_quote",
  "inventory_reserve",
  "payment_authorize",
  "order_persist",
  "outbox_publish",
]);

export function describeSagaPath() {
  return ["draft", "reserved", "authorized", "confirmed", "fulfilled"];
}

export function validateSagaHistory(history) {
  if (!Array.isArray(history)) return false;
  let current = "draft";
  for (const entry of history) {
    if (entry.from !== current) return false;
    if (!canTransition(entry.from, entry.to)) return false;
    current = entry.to;
  }
  return true;
}
