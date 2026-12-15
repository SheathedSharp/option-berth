// Postgres repository for orders and transactional outbox writes.
import { CONTRACT_VERSION, DEFAULT_CURRENCY, NATS_SUBJECTS } from "../../../packages/js-contracts/generated.mjs";
import { pgQuery, pgQuote } from "../../../packages/js-kit/clients.mjs";

function intOrZero(value) {
  const parsed = Number.parseInt(String(value ?? "0"), 10);
  return Number.isFinite(parsed) ? parsed : 0;
}

export function orderRowToResponse(row) {
  return {
    id: row.id,
    order_id: row.id,
    sku: row.sku,
    qty: intOrZero(row.qty),
    promo_code: row.promo_code,
    subtotal_cents: intOrZero(row.subtotal_cents),
    discount_cents: intOrZero(row.discount_cents),
    tax_cents: intOrZero(row.tax_cents),
    total_cents: intOrZero(row.total_cents),
    currency: row.currency,
    priority: row.priority,
    status: row.status,
    payment_id: row.payment_id,
    created_at: row.created_at,
  };
}

export function buildOutboxEventPayload({ orderId, sku, qty, priority, totalCents, contractVersion = CONTRACT_VERSION }) {
  return JSON.stringify({
    order_id: orderId,
    sku,
    qty,
    priority,
    total_cents: totalCents,
    contract_version: contractVersion,
  });
}

export function buildOrderInsertSql(order, { buildTag, contractVersion = CONTRACT_VERSION, quote = pgQuote } = {}) {
  return (
    "INSERT INTO orders (id, sku, qty, promo_code, subtotal_cents, discount_cents, tax_cents, total_cents, " +
    "currency, priority, status, contract_version, build_tag, payment_id) VALUES (" +
    `${quote(order.orderId)}, ${quote(order.sku)}, ${Number(order.qty)}, ${quote(order.promoCode ?? "")}, ` +
    `${Number(order.subtotalCents)}, ${Number(order.discountCents)}, ${Number(order.taxCents)}, ` +
    `${Number(order.totalCents)}, ${quote(order.currency || DEFAULT_CURRENCY)}, ${quote(order.priority)}, 'created', ` +
    `${quote(contractVersion)}, ${quote(buildTag)}, ${quote(order.paymentId ?? "")})`
  );
}

export function buildOutboxInsertSql(eventPayload, { subject = NATS_SUBJECTS.orders_created, quote = pgQuote } = {}) {
  return `INSERT INTO outbox_events (subject, payload) VALUES (${quote(subject)}, ${quote(eventPayload)})`;
}

export function buildTransactionalOrderSql(order, eventPayload, options = {}) {
  const insertOrder = buildOrderInsertSql(order, options);
  const insertOutbox = buildOutboxInsertSql(eventPayload, options);
  return `BEGIN; ${insertOrder}; ${insertOutbox}; COMMIT;`;
}

export class OrderRepository {
  constructor(pgConfig, { queryFn = pgQuery, quoteFn = pgQuote } = {}) {
    this.pgConfig = pgConfig;
    this.queryFn = queryFn;
    this.quoteFn = quoteFn;
  }

  buildInsert(order, buildTag) {
    return buildOrderInsertSql(order, { buildTag, quote: this.quoteFn });
  }

  async insertOrderWithOutbox(order, eventPayload, buildTag) {
    const sql = buildTransactionalOrderSql(order, eventPayload, {
      buildTag,
      quote: this.quoteFn,
    });
    return this.queryFn(this.pgConfig, sql);
  }

  async insertOrder(order, buildTag) {
    const sql = buildOrderInsertSql(order, { buildTag, quote: this.quoteFn });
    return this.queryFn(this.pgConfig, sql);
  }

  async appendOutboxEvent(subject, eventPayload) {
    const sql = buildOutboxInsertSql(eventPayload, { subject, quote: this.quoteFn });
    return this.queryFn(this.pgConfig, sql);
  }

  async listOrders(limit = 50) {
    const bounded = Math.max(1, Math.min(Number(limit) || 50, 200));
    const rows = await this.queryFn(
      this.pgConfig,
      "SELECT id, sku, qty, promo_code, subtotal_cents, discount_cents, tax_cents, total_cents, currency, " +
        `priority, status, payment_id, created_at FROM orders ORDER BY created_at DESC LIMIT ${bounded}`,
    );
    return rows.map(orderRowToResponse);
  }

  async getOrder(orderId) {
    const rows = await this.queryFn(
      this.pgConfig,
      "SELECT id, sku, qty, promo_code, subtotal_cents, discount_cents, tax_cents, total_cents, currency, " +
        `priority, status, payment_id, created_at FROM orders WHERE id = ${this.quoteFn(orderId)} LIMIT 1`,
    );
    if (!rows.length) return null;
    return orderRowToResponse(rows[0]);
  }

  async listOutbox(limit = 20) {
    const bounded = Math.max(1, Math.min(Number(limit) || 20, 200));
    return this.queryFn(
      this.pgConfig,
      `SELECT id, subject, payload, published_at FROM outbox_events ORDER BY id DESC LIMIT ${bounded}`,
    );
  }

  async outboxPendingCount() {
    const rows = await this.queryFn(
      this.pgConfig,
      "SELECT count(*) AS n FROM outbox_events WHERE published_at IS NULL",
    );
    return intOrZero(rows[0]?.n);
  }

  async ping() {
    await this.queryFn(this.pgConfig, "SELECT 1");
    return true;
  }
}
