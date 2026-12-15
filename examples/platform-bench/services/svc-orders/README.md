# svc-orders

Node.js checkout service. Modules: `domain/saga.mjs` (order state machine `draft -> reserved -> authorized -> confirmed -> fulfilled`, with `cancelled`/`failed` failure states), `validators/promo.mjs` (promo allowlist + eligibility), `clients/downstream.mjs` (identity, catalog, pricing, inventory, payments clients with correlation IDs and circuit breakers), `repository/orders.mjs` (transactional order + outbox SQL), `routes/orders.mjs`, `server.mjs`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Checks Postgres, NATS, and the five downstream services; reports `contract_version`, `build_tag`, `default_priority` |
| `GET` | `/orders` | Recent orders |
| `POST` | `/orders` | Checkout saga: identity mint+verify → pricing quote → inventory reserve → payment authorize → order + outbox transaction |
| `GET` | `/orders/<id>` | Single order |
| `GET` | `/metrics` | Request counters, order counts by outcome, circuit states |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres orders/outbox |
| `NATS_HOST` / `NATS_PORT` | NATS health probe |
| `IDENTITY_URL`, `CATALOG_URL`, `PRICING_URL`, `INVENTORY_URL`, `PAYMENTS_URL` | Downstream base URLs (required) |
| `ORDERS_BUILD_TAG` | Labels persisted rows and health output (default `v2`) |

## Promo codes and contract

`SUPPORTED_PROMO_CODES` in `validators/promo.mjs` is the checkout allowlist: `""` and `PROMO_SAVE10`. New promos must be added both here and in `svc-pricing/internal/policy/promo.go`; `PROMO_CATALOG` holds client-side preview metadata. `contracts/domain.json` drives generated constants (`CONTRACT_VERSION`, `NATS_SUBJECTS`); regenerate bindings with `python3 scripts/codegen.py` after contract edits.

Checkout responses preserve the contract shape (`id`, `order_id`, `sku`, `qty`, `promo_code`, `subtotal_cents`, `discount_cents`, `tax_cents`, `total_cents`, `currency`, `priority`, `status`, `contract_version`, `build_tag`, `payment_id`). Unsupported promos and invalid payloads return 400; inventory exhaustion returns 409; identity/pricing/inventory/payment/persistence failures map to 503 or 502 with the saga marked failed and any reservation compensated. Orders and the `meridian.orders.created` outbox event are written in one SQL transaction.
