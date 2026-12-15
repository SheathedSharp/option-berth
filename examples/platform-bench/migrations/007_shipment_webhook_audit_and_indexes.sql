-- Shipment lifecycle events (dispatch, transit, delivery, returns).
CREATE TABLE IF NOT EXISTS shipment_events (
  id BIGSERIAL PRIMARY KEY,
  shipment_id TEXT NOT NULL,
  order_id TEXT NOT NULL,
  event_type TEXT NOT NULL,
  payload JSONB NOT NULL DEFAULT '{}'::jsonb,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_shipment_events_shipment_id
  ON shipment_events (shipment_id, recorded_at DESC);
CREATE INDEX IF NOT EXISTS idx_shipment_events_order_id
  ON shipment_events (order_id);

-- Outbound webhook delivery attempts and dead-letter bookkeeping.
CREATE TABLE IF NOT EXISTS webhook_delivery_attempts (
  id BIGSERIAL PRIMARY KEY,
  delivery_id TEXT NOT NULL,
  target_url TEXT NOT NULL,
  event_subject TEXT NOT NULL,
  attempt_number INT NOT NULL DEFAULT 1,
  status_code INT,
  outcome TEXT NOT NULL DEFAULT 'scheduled',
  error TEXT NOT NULL DEFAULT '',
  scheduled_at TIMESTAMPTZ,
  completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_webhook_attempts_delivery_id
  ON webhook_delivery_attempts (delivery_id, attempt_number);

CREATE TABLE IF NOT EXISTS webhook_subscriptions (
  id TEXT PRIMARY KEY,
  target_url TEXT NOT NULL,
  event_subject TEXT NOT NULL,
  active BOOLEAN NOT NULL DEFAULT TRUE,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO webhook_subscriptions (id, target_url, event_subject, active) VALUES
  ('sub-orders-created', 'http://127.0.0.1:0/hooks/orders', 'meridian.orders.created', TRUE),
  ('sub-shipments-dispatched', 'http://127.0.0.1:0/hooks/shipments', 'meridian.shipments.dispatched', TRUE)
ON CONFLICT (id) DO NOTHING;

-- Query-path indexes for admin dashboards and settlement reports.
CREATE INDEX IF NOT EXISTS idx_orders_created_at ON orders (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_orders_status ON orders (status);
CREATE INDEX IF NOT EXISTS idx_shipments_order_id ON shipments (order_id);
CREATE INDEX IF NOT EXISTS idx_shipments_status ON shipments (status);
CREATE INDEX IF NOT EXISTS idx_fulfillment_receipts_processed_at ON fulfillment_receipts (processed_at DESC);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_order_id ON webhook_deliveries (order_id);
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_delivered_at ON webhook_deliveries (delivered_at DESC);
CREATE INDEX IF NOT EXISTS idx_inventory_ledger_available ON inventory_ledger (available, sku);
