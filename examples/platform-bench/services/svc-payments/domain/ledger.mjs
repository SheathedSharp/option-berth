// Payment authorization lifecycle and double-entry journal for svc-payments.
import { randomUUID } from "node:crypto";

export const PAYMENT_STATUSES = Object.freeze([
  "authorized",
  "captured",
  "partially_refunded",
  "refunded",
  "voided",
]);

export const ACCOUNTS = Object.freeze({
  AUTHORIZATION_HOLD: "liability:authorization_hold",
  MERCHANT_RECEIVABLE: "asset:merchant_receivable",
  SETTLEMENT_CLEARING: "asset:settlement_clearing",
  REFUND_CLEARING: "asset:refund_clearing",
  REVENUE: "income:revenue",
});

export class PaymentError extends Error {
  constructor(code, message, status = 400) {
    super(message);
    this.name = "PaymentError";
    this.code = code;
    this.status = status;
  }
}

function posting(account, direction, amountCents) {
  if (!Number.isInteger(amountCents) || amountCents <= 0) {
    throw new PaymentError("invalid_amount", "journal amount must be a positive integer");
  }
  return { account, direction, amountCents };
}

export function balancedPostings(postings) {
  let debits = 0;
  let credits = 0;
  for (const item of postings) {
    if (item.direction === "debit") debits += item.amountCents;
    else if (item.direction === "credit") credits += item.amountCents;
    else throw new PaymentError("invalid_posting", `unknown posting direction ${item.direction}`);
  }
  return debits === credits;
}

export class PaymentLedger {
  constructor({ now = () => Date.now(), paymentIdFactory = () => `pay-${randomUUID().replaceAll("-", "").slice(0, 16)}` } = {}) {
    this._now = now;
    this._paymentIdFactory = paymentIdFactory;
    this._payments = new Map();
    this._byIdempotency = new Map();
    this._journal = [];
    this._sequence = 0;
  }

  _record(payment, type, postings, detail = {}) {
    if (!balancedPostings(postings)) {
      throw new PaymentError("unbalanced_journal", `journal entry ${type} is not balanced`);
    }
    this._sequence += 1;
    const entry = {
      seq: this._sequence,
      id: `jrn-${String(this._sequence).padStart(6, "0")}`,
      payment_id: payment.id,
      order_ref: payment.orderRef,
      type,
      amount_cents: detail.amountCents ?? payment.amountCents,
      currency: payment.currency,
      created_at: new Date(this._now()).toISOString(),
      postings: postings.map((item) => ({ ...item })),
    };
    this._journal.push(entry);
    return entry;
  }

  authorize({ orderRef, amountCents, currency = "USD", idempotencyKey, paymentId = null }) {
    if (!paymentId && idempotencyKey && this._byIdempotency.has(idempotencyKey)) {
      const existing = this._byIdempotency.get(idempotencyKey);
      return { payment: this._copy(existing), replayed: true };
    }
    if (!orderRef || !Number.isInteger(amountCents) || amountCents <= 0) {
      throw new PaymentError("invalid_request", "order_ref and a positive integer amount_cents are required");
    }
    const id = paymentId || this._paymentIdFactory();
    const payment = {
      id,
      orderRef,
      idempotencyKey: idempotencyKey ?? "",
      amountCents,
      currency: currency.toUpperCase(),
      status: "authorized",
      capturedCents: 0,
      refundedCents: 0,
      createdAt: new Date(this._now()).toISOString(),
      updatedAt: new Date(this._now()).toISOString(),
    };
    this._payments.set(id, payment);
    if (idempotencyKey) this._byIdempotency.set(idempotencyKey, payment);
    void paymentId;
    this._record(payment, "authorize", [
      posting(ACCOUNTS.MERCHANT_RECEIVABLE, "debit", amountCents),
      posting(ACCOUNTS.AUTHORIZATION_HOLD, "credit", amountCents),
    ], { amountCents });
    return { payment: this._copy(payment), replayed: false };
  }

  adoptExisting({ id, orderRef, amountCents, currency = "USD", idempotencyKey = "", status = "authorized" }) {
    if (this._payments.has(id)) return this._copy(this._payments.get(id));
    const payment = {
      id,
      orderRef,
      idempotencyKey,
      amountCents,
      currency: currency.toUpperCase(),
      status: PAYMENT_STATUSES.includes(status) ? status : "authorized",
      capturedCents: 0,
      refundedCents: 0,
      createdAt: new Date(this._now()).toISOString(),
      updatedAt: new Date(this._now()).toISOString(),
    };
    this._payments.set(id, payment);
    if (idempotencyKey && !this._byIdempotency.has(idempotencyKey)) {
      this._byIdempotency.set(idempotencyKey, payment);
    }
    return this._copy(payment);
  }

  capture(paymentId, amountCents = null) {
    const payment = this._require(paymentId);
    if (payment.status !== "authorized") {
      throw new PaymentError("invalid_transition", `cannot capture payment in status ${payment.status}`, 409);
    }
    const amount = amountCents === null ? payment.amountCents : Number(amountCents);
    if (!Number.isInteger(amount) || amount <= 0 || amount > payment.amountCents) {
      throw new PaymentError("invalid_amount", "capture amount exceeds authorization");
    }
    payment.status = "captured";
    payment.capturedCents = amount;
    payment.updatedAt = new Date(this._now()).toISOString();
    this._record(payment, "capture", [
      posting(ACCOUNTS.SETTLEMENT_CLEARING, "debit", amount),
      posting(ACCOUNTS.AUTHORIZATION_HOLD, "credit", amount),
    ], { amountCents: amount });
    return this._copy(payment);
  }

  void(paymentId) {
    const payment = this._require(paymentId);
    if (payment.status !== "authorized") {
      throw new PaymentError("invalid_transition", `cannot void payment in status ${payment.status}`, 409);
    }
    payment.status = "voided";
    payment.updatedAt = new Date(this._now()).toISOString();
    this._record(payment, "void", [
      posting(ACCOUNTS.AUTHORIZATION_HOLD, "debit", payment.amountCents),
      posting(ACCOUNTS.MERCHANT_RECEIVABLE, "credit", payment.amountCents),
    ]);
    return this._copy(payment);
  }

  refund(paymentId, amountCents = null) {
    const payment = this._require(paymentId);
    if (!["captured", "partially_refunded"].includes(payment.status)) {
      throw new PaymentError("invalid_transition", `cannot refund payment in status ${payment.status}`, 409);
    }
    const remaining = payment.capturedCents - payment.refundedCents;
    const amount = amountCents === null ? remaining : Number(amountCents);
    if (!Number.isInteger(amount) || amount <= 0 || amount > remaining) {
      throw new PaymentError("invalid_amount", "refund amount exceeds captured balance");
    }
    payment.refundedCents += amount;
    payment.status = payment.refundedCents >= payment.capturedCents ? "refunded" : "partially_refunded";
    payment.updatedAt = new Date(this._now()).toISOString();
    this._record(payment, "refund", [
      posting(ACCOUNTS.REVENUE, "debit", amount),
      posting(ACCOUNTS.REFUND_CLEARING, "credit", amount),
    ], { amountCents: amount });
    return this._copy(payment);
  }

  getPayment(paymentId) {
    const payment = this._payments.get(paymentId);
    return payment ? this._copy(payment) : null;
  }

  findByIdempotencyKey(key) {
    const payment = this._byIdempotency.get(key);
    return payment ? this._copy(payment) : null;
  }

  listPayments() {
    return [...this._payments.values()].map((payment) => this._copy(payment));
  }

  journal({ orderRef = null, paymentId = null } = {}) {
    return this._journal
      .filter((entry) => (orderRef === null || entry.order_ref === orderRef)
        && (paymentId === null || entry.payment_id === paymentId))
      .map((entry) => ({ ...entry, postings: entry.postings.map((item) => ({ ...item })) }));
  }

  accountBalances() {
    const balances = {};
    for (const entry of this._journal) {
      for (const item of entry.postings) {
        const current = balances[item.account] ?? { debits: 0, credits: 0, net: 0 };
        if (item.direction === "debit") current.debits += item.amountCents;
        else current.credits += item.amountCents;
        current.net = current.debits - current.credits;
        balances[item.account] = current;
      }
    }
    return balances;
  }

  reconcile() {
    const balances = this.accountBalances();
    const totalDebits = Object.values(balances).reduce((sum, b) => sum + b.debits, 0);
    const totalCredits = Object.values(balances).reduce((sum, b) => sum + b.credits, 0);
    return {
      balanced: totalDebits === totalCredits,
      total_debits: totalDebits,
      total_credits: totalCredits,
      entries: this._journal.length,
      accounts: balances,
    };
  }

  stats() {
    const byStatus = {};
    for (const payment of this._payments.values()) {
      byStatus[payment.status] = (byStatus[payment.status] ?? 0) + 1;
    }
    return { payments: this._payments.size, by_status: byStatus, journal_entries: this._journal.length };
  }

  _require(paymentId) {
    const payment = this._payments.get(paymentId);
    if (!payment) throw new PaymentError("not_found", `payment ${paymentId} not found`, 404);
    return payment;
  }

  _copy(payment) {
    return { ...payment };
  }
}
