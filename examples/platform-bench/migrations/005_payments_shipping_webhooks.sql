CREATE TABLE IF NOT EXISTS payment_authorizations (
  id TEXT PRIMARY KEY,
  order_ref TEXT NOT NULL,
  idempotency_key TEXT UNIQUE NOT NULL,
  amount_cents INT NOT NULL,
  currency TEXT NOT NULL,
  status TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS shipments (
  id TEXT PRIMARY KEY,
  order_id TEXT UNIQUE NOT NULL,
  carrier TEXT NOT NULL,
  tracking_code TEXT NOT NULL,
  fee_cents INT NOT NULL,
  status TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS fulfillment_receipts (
  order_id TEXT PRIMARY KEY,
  shipment_id TEXT NOT NULL,
  worker_pid INT NOT NULL,
  processed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
  id BIGSERIAL PRIMARY KEY,
  event_subject TEXT NOT NULL,
  order_id TEXT NOT NULL,
  signature TEXT NOT NULL,
  status TEXT NOT NULL,
  delivered_at TIMESTAMPTZ NOT NULL DEFAULT now()
);