CREATE TABLE IF NOT EXISTS catalog_items (
  sku TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  category TEXT NOT NULL,
  price_cents INT NOT NULL,
  currency TEXT NOT NULL DEFAULT 'USD',
  active BOOLEAN NOT NULL DEFAULT TRUE
);

INSERT INTO catalog_items (sku, name, category, price_cents) VALUES
  ('sku-keyboard', 'Mechanical Keyboard', 'peripherals', 12900),
  ('sku-monitor', '27-inch 4K Display', 'displays', 34900),
  ('sku-dock', 'Thunderbolt Dock', 'accessories', 8900),
  ('sku-headset', 'Studio Headset', 'audio', 15900),
  ('sku-webcam', '4K Desk Webcam', 'video', 7900),
  ('sku-stand', 'Aluminum Laptop Stand', 'accessories', 4900)
ON CONFLICT (sku) DO NOTHING;