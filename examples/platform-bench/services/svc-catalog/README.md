# svc-catalog

`GET /items`, `GET /items/<sku>`, `GET /health` (Postgres, Redis, identity).

| Variable | Purpose |
| --- | --- |
| `FEATURE_FLAGS_FILE` | `config/feature_flags.json` (schema v2+) |

Run `python3 scripts/migrate_postgres.py` before first boot. Refresh flags with `python3 scripts/sync_feature_flags.py` when `E_FEATURE_FLAGS_INVALID` appears.