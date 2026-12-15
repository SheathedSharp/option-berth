# svc-payments

Node.js payments service. Modules: `domain/ledger.mjs` (authorization lifecycle, double-entry journal, idempotency), `rates/loader.mjs` (FX table validation and conversion), `kms/client.mjs` (optional read-only KMS probe and local envelope helper), `routes/payments.mjs`, `server.mjs`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Postgres, NATS, and read-only `external_kms_reachable` probe |
| `POST` | `/authorize` | Body `{order_ref, amount_cents, currency, idempotency_key}`; persists authorization and publishes `meridian.payments.authorized` |
| `POST` | `/capture` | Captures an authorized payment (`payment_id`) |
| `POST` | `/void` | Voids an authorized payment |
| `POST` | `/refund` | Partial or full refund of a captured payment |
| `GET` | `/payments` / `/payments/<id>` | Payment records |
| `GET` | `/journal` | Double-entry journal and reconciliation summary |
| `GET` | `/rates` / `POST /convert` | Active FX table and conversion preview |
| `GET` | `/authorizations` | Recent Postgres authorization rows |
| `GET` | `/metrics` | Ledger stats, KMS status, request metrics |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres `payment_authorizations` |
| `NATS_HOST` / `NATS_PORT` | NATS event bus |
| `RATES_FILE` | FX/rates JSON (default `config/rates.json`) |
| `KMS_PORT` | Optional external-kms port; never required for readiness |

## Rates schema

`rates.json` requires `schema_version >= 1`, a 3-letter `base_currency` whose `fx[base]` rate is `1.0`, positive FX rates for every currency, and integer `card_fee_bps` in `[0, 5000]`. Startup exits 2 with `E_RATES_MISSING` and a diagnostic detail when the file is missing, unreadable, malformed, or fails validation. `python3 scripts/generate_rates.py` writes the baseline fixture.

## Ledger invariants

Authorization is idempotent on `idempotency_key`: a replay returns the stored authorization id. Every authorization, capture, void, and refund records balanced double-entry postings (`sum(debits) == sum(credits)`); invalid transitions (capturing a voided payment, refunding more than captured) return 409 or 400 without mutating state. `external-kms` is a read-only `machine:` reference: health reports reachability but KMS absence never flips readiness, and envelope operations fall back to local AES-256-GCM wrapping.
