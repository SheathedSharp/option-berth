# svc-inventory

`GET /stock`, `POST /reserve`, deferred ledger checkpoint verification.

| Variable | Purpose |
| --- | --- |
| `LEDGER_CHECKPOINT` | `.runtime/ledger_checkpoint.json` |
| `CHECKPOINT_DELAY_S` | Seconds before checksum validation (default `0.8`) |

On `E_LEDGER_CHECKPOINT_CORRUPT`, run `python3 scripts/repair_ledger_checkpoint.py` and restart.