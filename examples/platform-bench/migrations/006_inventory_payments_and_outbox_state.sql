-- Durable outbox attempt tracking used by worker-outbox.
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS attempts INT NOT NULL DEFAULT 0;
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS last_error TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS dead_lettered_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_outbox_events_unpublished
  ON outbox_events (id)
  WHERE published_at IS NULL AND dead_lettered_at IS NULL;

-- Inventory reservation audit trail (the live stock balances stay in
-- inventory_ledger; reservation rows record the state machine history).
CREATE TABLE IF NOT EXISTS inventory_reservations (
  id BIGSERIAL PRIMARY KEY,
  order_id TEXT NOT NULL,
  sku TEXT NOT NULL,
  qty INT NOT NULL CHECK (qty > 0),
  status TEXT NOT NULL DEFAULT 'pending',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_inventory_reservations_order_id
  ON inventory_reservations (order_id);
CREATE INDEX IF NOT EXISTS idx_inventory_reservations_sku_status
  ON inventory_reservations (sku, status);

CREATE TABLE IF NOT EXISTS inventory_ledger_events (
  id BIGSERIAL PRIMARY KEY,
  sku TEXT NOT NULL,
  warehouse TEXT NOT NULL DEFAULT 'us-west-1',
  available_delta INT NOT NULL DEFAULT 0,
  reserved_delta INT NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT 'adjustment',
  order_id TEXT NOT NULL DEFAULT '',
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_inventory_ledger_events_sku
  ON inventory_ledger_events (sku, recorded_at DESC);

-- Double-entry journal for payment authorization, capture, void and refund.
CREATE TABLE IF NOT EXISTS payment_ledger_entries (
  id BIGSERIAL PRIMARY KEY,
  payment_id TEXT NOT NULL,
  order_ref TEXT NOT NULL,
  entry_type TEXT NOT NULL,
  amount_cents INT NOT NULL CHECK (amount_cents > 0),
  currency TEXT NOT NULL DEFAULT 'USD',
  postings JSONB NOT NULL DEFAULT '[]'::jsonb,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_payment_ledger_entries_payment_id
  ON payment_ledger_entries (payment_id);
CREATE INDEX IF NOT EXISTS idx_payment_ledger_entries_order_ref
  ON payment_ledger_entries (order_ref);
CREATE INDEX IF NOT EXISTS idx_payment_authorizations_order_ref
  ON payment_authorizations (order_ref);
