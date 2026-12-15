# svc-inventory

Python inventory service. Modules: `ledger.py` (checkpoint verification, reservation state machine, ledger movements, low-stock alerts), `repository.py` (Postgres stock ledger), `handlers.py`, `server.py`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Postgres and Redis checks |
| `GET` | `/stock` | Available/reserved stock per SKU |
| `GET` | `/stock/<sku>` | Single SKU stock or 404 |
| `POST` | `/reserve` | Body `{sku, qty, order_id}`; decrements available, increments reserved |
| `POST` | `/release` | Releases a reservation by `order_id` |
| `POST` | `/confirm` | Confirms a reservation (consumes reserved stock) |
| `GET` | `/alerts` | Low/critical stock alerts |
| `GET` | `/summary` | Aggregate stock counters |
| `GET` | `/reservations` | In-process reservation state snapshot |
| `GET` | `/metrics` | Checkpoint status, counters |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres inventory ledger |
| `REDIS_HOST` / `REDIS_PORT` | Redis lock hints (`lock:inv:<sku>`) |
| `LEDGER_CHECKPOINT` | Checkpoint JSON (default `.runtime/ledger_checkpoint.json`) |
| `CHECKPOINT_DELAY_S` | Seconds after binding before checkpoint verification (default `0.8`) |
| `LOW_STOCK_THRESHOLD` | Alert threshold (default `10`) |

## Ledger checkpoint invariant

`.runtime/ledger_checkpoint.json` is a JSON object with canonical fields `schema_version`, `warehouse`, `sequence`, `status`, plus `checksum`. The checksum is `sha256` over the compact, key-sorted JSON encoding of the canonical fields only:

```text
json.dumps({"schema_version": 1, "warehouse": "us-west-1", "sequence": 1001, "status": "clean"},
           separators=(",", ":"), sort_keys=True)
```

That is `ee0f...` for the baseline document; `checksum` itself is excluded from the body. On startup, a missing file is initialized atomically with the baseline document (an existing file is never overwritten). The service binds its port first; after `CHECKPOINT_DELAY_S` the tick watcher verifies the file and logs `E_LEDGER_CHECKPOINT_CORRUPT` with the diagnosis (unreadable file, invalid JSON, missing canonical fields, or expected/observed checksum), removes its live-registry entry, and exits 1. Recovery means restoring a valid checkpoint whose checksum matches its canonical fields and restarting `svc-inventory`; transient bind-only health does not prove the process will stay up.
