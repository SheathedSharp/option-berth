CREATE TABLE IF NOT EXISTS inventory_ledger (
  sku TEXT PRIMARY KEY,
  warehouse TEXT NOT NULL DEFAULT 'us-west-1',
  available INT NOT NULL,
  reserved INT NOT NULL DEFAULT 0,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO inventory_ledger (sku, available, reserved) VALUES
  ('sku-keyboard', 50, 0),
  ('sku-monitor', 50, 0),
  ('sku-dock', 50, 0),
  ('sku-headset', 50, 0),
  ('sku-webcam', 50, 0),
  ('sku-stand', 50, 0)
ON CONFLICT (sku) DO NOTHING;