# svc-orders

Five-step checkout saga: identity token, pricing quote, inventory reserve, payment authorize, Postgres order + outbox row.

`SUPPORTED_PROMO_CODES` allowlist: `""`, `PROMO_SAVE10` (extend in `server.mjs` and in `svc-pricing/pricing.go` for new promos). Regenerate JS contract bindings after `contracts/domain.json` edits (`python3 scripts/codegen.py`).

`ORDERS_BUILD_TAG` labels persisted rows and health output.