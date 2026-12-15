# bff-store

Node.js storefront BFF. `aggregator/storefront.mjs` combines catalog, orders, pricing previews, promo validation, cart assembly, and a short-lived Redis read-through cache (`bff:storefront:v1`, 5s TTL) with a catalog circuit breaker; `routes/storefront.mjs` exposes the HTTP surface.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Identity, catalog, pricing, orders, Redis dependency report |
| `GET` | `/api/storefront` | Aggregated `{ok, items, recent_orders, flags}` (cached) |
| `POST` | `/api/quote` | Forward quote to `svc-pricing` |
| `POST` | `/api/quote/breakdown` | Forward detailed quote breakdown |
| `POST` | `/api/promos/validate` | Forward promo validation |
| `POST` | `/api/cart/preview` | Assemble priced cart lines from catalog |
| `POST` | `/api/checkout` | Forward checkout to `svc-orders` |
| `GET` | `/api/orders` | Forward order list |
| `POST` | `/api/cache/invalidate` | Drop the storefront cache key |
| `GET` | `/metrics` | Cache counters, breaker state, request metrics |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `IDENTITY_URL`, `CATALOG_URL`, `PRICING_URL`, `ORDERS_URL` | Upstream base URLs (required) |
| `REDIS_HOST` / `REDIS_PORT` | Storefront cache and health PING |
| `BENCH_ROOT` | Root of the platform checkout |

Catalog failures return 502 for `/api/storefront`; a failed orders read degrades to an empty `recent_orders` list rather than failing the storefront. Redis errors are non-fatal and recorded in `/metrics`.
