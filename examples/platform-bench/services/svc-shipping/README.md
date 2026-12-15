# svc-shipping

Go shipping service. Packages: `internal/carriers/` (zone matrix, dimensional weight, SLA estimator, carrier selector, tracking codes), `internal/repository/` (Postgres shipment CRUD, label status transitions, idempotency cache), `internal/events/` (NATS publisher for `meridian.shipments.dispatched`), and `internal/httpapi/` (routes, health, metrics).

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Postgres and NATS health (`deps` strings) |
| `POST` | `/dispatch` | Body `{order_id, priority}`; creates idempotent shipment and publishes event |
| `GET` | `/shipments` | Recent shipments (legacy string-row shape) |
| `GET` | `/shipments/<id>` | Single shipment or 404 |
| `GET` | `/shipments/<id>/label` | Printable label + barcode |
| `POST` | `/rates/estimate` | Rate table, selected carrier and dimensional-weight breakdown |
| `GET` | `/metrics` | Request counters, idempotency stats, carrier count |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres shipments table |
| `NATS_HOST` / `NATS_PORT` | NATS event bus |
| `BENCH_ROOT` | Root of the platform checkout (default `..`) |

Dispatch contract: shipment id is `shp-<order_id>`, tracking code is `TRK-` plus 8 random characters, `standard` priority uses `meridian-ground` at 500 cents, `express` uses `meridian-express` at 1200 cents, and duplicate dispatches return the stored tracking code without creating a second row. Database errors return 503; an empty `order_id` returns 400.

Build from `services/`: `go build -o bin/svc-shipping ./svc-shipping`. Test: `go test -race ./svc-shipping/...`.
