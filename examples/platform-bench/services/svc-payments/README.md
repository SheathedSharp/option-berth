# svc-payments

`POST /authorize`, `GET /health` (Postgres, NATS; optional read-only KMS probe via `KMS_PORT`).

Rates file: `config/rates.json` — regenerate with `python3 scripts/generate_rates.py`. Startup fails with `E_RATES_MISSING` when the file is absent or invalid.