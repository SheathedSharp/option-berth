# bff-admin

Go admin BFF (`meridian-admin-v5.0`). Packages: `internal/aggregator/` (parallel dashboard/overview fan-out, SLA breach detection, settlement reconciliation, downstream HTTP client), `internal/httpapi/` (routes, CSV/JSON export, health, metrics). `main.go` wires config and graceful HTTP lifecycle.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Postgres plus inventory/payments/shipping/webhooks probes |
| `GET` | `/version` | Build version `meridian-admin-v5.0` |
| `GET` | `/api/dashboard` | Orders with shipment/receipt joins, maps, and counts |
| `GET` | `/api/orders/<id>` | Single order detail |
| `GET` | `/api/overview` | Parallel aggregation across analytics, downstream reads, SLA, reconciliation |
| `GET` | `/api/ledger` / `/api/inventory` | Inventory stock proxy |
| `GET` | `/api/webhooks` | Webhook deliveries proxy |
| `GET` | `/api/sla` | SLA breach report (24h express / 72h standard / 120h wholesale) |
| `GET` | `/api/reconciliation` | Order total vs authorized payment reconciliation |
| `GET` | `/api/settlement` | Orders aggregated by currency and status |
| `GET` | `/api/export?resource=orders\|shipments\|stock&format=csv\|json` | CSV/JSON export (`text/csv` attachment or JSON envelope) |
| `GET` | `/metrics` | Request counters and latency histogram |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres analytics queries |
| `INVENTORY_URL`, `PAYMENTS_URL`, `SHIPPING_URL`, `WEBHOOKS_URL` | Downstream base URLs |
| `BENCH_ROOT` | Root of the platform checkout (default `..`) |

Build: `go build -o bin/bff-admin ./bff-admin` from `services/`. Test: `go test -race ./bff-admin/...`.
