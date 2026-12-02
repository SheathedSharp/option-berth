# svc-identity

HMAC token mint (`POST /token`) and verify (`POST /verify`). Health checks Redis.

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port |
| `SIGNING_KEYS_FILE` | JSON signing material (default `config/signing_keys.json`) |
| `WATCH_FILE` | Optional file hash watch for policy drift |
| `AUTH_REPAIRED_STAMP` | Repair stamp after rotation (default `config/auth_repaired.stamp`) |

Errors: `E_SIGNING_KEY_MISSING` — run `python3 scripts/init_signing_keys.py`. `E_KEY_POLICY_DRIFT` — run `python3 scripts/rotate_signing_keys.py` and restart.