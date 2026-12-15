# svc-pricing

Go pricing service. The root `main.go` wires packages under `internal/`:

- `internal/domain/` — cart lines, currency/FX conversion, volume tiers, bundle rules, promo catalog, tax table, shipping estimator.
- `internal/policy/` — `CalculateQuote` single-line contract math (`promo.go`), stacking rules (`stacking.go`), tax calculator (`tax.go`), cart quote engine (`engine.go`).
- `internal/store/` — validated tax table store, file watcher with hot reload, TTL price cache.
- `internal/httpapi/` — HTTP routes, catalog client, health probes, metrics.
- `internal/httpapi/clients.go` — catalog price lookup and upstream health probe.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Probes `CATALOG_URL` and `IDENTITY_URL`; reports contract version and tax rate |
| `POST` | `/quote` | Compact quote: SKU/qty/promo/region/unit price → subtotal, discount, tax, total |
| `POST` | `/quote/breakdown` | Per-line, per-discount and category tax breakdown plus shipping estimate |
| `POST` | `/promos/validate` | Validate a promo code against a subtotal |
| `GET` | `/promos` | Supported codes and promo definitions |
| `GET` | `/tax-tables` | Active regions, digest, reload count |
| `GET` | `/metrics` | Request counters, latency histogram, price cache stats |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `BENCH_ROOT` | Root of the platform checkout (default `..`) |
| `TAX_TABLES_FILE` | Tax table JSON (default `config/tax_tables.json`) |
| `TAX_WATCH_INTERVAL_MS` | Tax table hot-reload poll interval (default `2000`) |
| `CATALOG_URL` / `IDENTITY_URL` | Dependency base URLs |

Startup exits 2 with `E_TAX_TABLES_MISSING` when the tax table is unreadable or invalid JSON, and `E_TAX_TABLES_INVALID` when schema validation fails (`schema_version >= 1`, `default_region` present in `regions`, rates in `[0, 5000]` bps). `config/tax_tables.json` can be regenerated as a baseline fixture with `python3 scripts/generate_tax_tables.py`.

## Pricing contract

Contract constants come from `contracts/domain.json` via `python3 scripts/codegen.py` (`ContractVersion`, `TaxRateBps`, `DefaultCurrency`). `PROMO_SAVE10` grants 10% off the subtotal via `policy.CalculateDiscount`; unknown codes return `promo_applied=false`. Tax is computed with floor basis-point math (`taxable * rate_bps / 10000`) to preserve contract totals. New promotions require a matching allowance in `svc-orders/validators/promo.mjs`.

Build: `go build -o bin/svc-pricing ./svc-pricing` from `services/`. Test: `go test -race ./svc-pricing/...`.
