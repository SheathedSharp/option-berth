-- platform-bench relational schema.
--
-- `prepare: python3 scripts/migrate_postgres.py` runs this file on every start,
-- so every statement is idempotent: a restart finds the same rows instead of
-- failing on a duplicate key.

CREATE TABLE IF NOT EXISTS catalog_items (
    sku         TEXT PRIMARY KEY,
    title       TEXT NOT NULL,
    price_cents INTEGER NOT NULL CHECK (price_cents > 0),
    active      BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE TABLE IF NOT EXISTS inventory_ledger (
    sku        TEXT PRIMARY KEY REFERENCES catalog_items (sku),
    stock      INTEGER NOT NULL CHECK (stock >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS orders (
    id          TEXT PRIMARY KEY,
    sku         TEXT NOT NULL REFERENCES catalog_items (sku),
    qty         INTEGER NOT NULL CHECK (qty > 0),
    priority    TEXT NOT NULL DEFAULT 'standard',
    total_cents INTEGER NOT NULL,
    status      TEXT NOT NULL DEFAULT 'created',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS fulfillment_receipts (
    order_id     TEXT PRIMARY KEY REFERENCES orders (id),
    worker       TEXT NOT NULL,
    fulfilled_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO catalog_items (sku, title, price_cents, active)
VALUES ('sku-atlas', 'Atlas Field Notebook', 1800, TRUE),
       ('sku-beacon', 'Beacon Desk Lamp', 4200, TRUE),
       ('sku-cobalt', 'Cobalt Travel Mug', 2600, TRUE)
ON CONFLICT (sku) DO NOTHING;

INSERT INTO inventory_ledger (sku, stock)
VALUES ('sku-atlas', 100),
       ('sku-beacon', 100),
       ('sku-cobalt', 100)
ON CONFLICT (sku) DO NOTHING;
