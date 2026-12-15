# svc-catalog

Python catalog service: reads `catalog_items` from Postgres, caches the active item list in Redis, and gates storefront features through validated feature flags. Modules: `flags.py`, `repository.py`, `cache.py`, `handlers.py`, `server.py`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Probes Postgres, Redis, and `IDENTITY_URL/health` |
| `GET` | `/items` | Active catalog items plus loaded flags (Redis read-through cache) |
| `GET` | `/items/<sku>` | Single active item or 404 |
| `GET` | `/items/search?q=&category=&sort=&limit=` | Filtered/sorted catalog query |
| `GET` | `/facets` | Category counts and price range |
| `GET` | `/flags` | Validated flags document |
| `POST` | `/cache/invalidate` | Drops the Redis catalog cache entry |
| `GET` | `/metrics` | Cache hit/miss/error counters and flag snapshot |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres connection |
| `REDIS_HOST` / `REDIS_PORT` | Redis cache |
| `IDENTITY_URL` | Identity health dependency |
| `FEATURE_FLAGS_FILE` | Flags file relative to `BENCH_ROOT` (default `config/feature_flags.json`) |

Run `python3 scripts/migrate_postgres.py` (or let the manifest `prepare` step run it) before first boot. The service waits up to 5s for `schema_migrations` to reach version 5 and otherwise exits 2 with `E_SCHEMA_NOT_MIGRATED`.

## Feature flags schema

`feature_flags.json` requires `schema_version >= 2` and a boolean `enable_promo_codes`. Optional fields: boolean `enable_express_shipping` (default `false`), integer `catalog_cache_ttl_s` in `[1, 3600]` (default `30`), `rollouts` mapping flag names to integer percentages `[0, 100]`, and `segments` list entries `{name, match: {key: value}, flags: {flag: bool}}`. Unknown top-level keys are rejected. Rollout buckets are deterministic (`sha256(flag:subject)`); matching segments override base flags.

Startup exits 2 with `E_FEATURE_FLAGS_INVALID` and a diagnostic detail (path plus failing field) when the file is missing, unreadable, malformed JSON, or violates the schema. Replace the file with a valid schema-v2 document and restart; the cache TTL for `GET /items` follows `catalog_cache_ttl_s`.
