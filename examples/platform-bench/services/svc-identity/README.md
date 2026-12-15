# svc-identity

Python identity service: HMAC-SHA256 token minting and verification backed by Redis session hints. Code is split into `config_loader.py` (key-ring schema and rotation policy), `tokens.py` (mint/verify/claims/revocation), `sessions.py` (Redis session hints and rate limiting), `handlers.py` (request routing), and `server.py` (lifecycle and hot reload).

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Redis ping; returns `active_kid` and `deps.redis` |
| `POST` | `/token` | Mint `<kid>.<sub>.<hmac>`; body `{"sub": "..."}` |
| `POST` | `/verify` | Verify token; returns `{ok, valid, kid, sub}` or 401 |
| `POST` | `/revoke` | Revoke a subject (`sub` or `token`) and drop its session hint |
| `POST` | `/introspect` | Verify a token and return its in-memory claims/TTL |
| `GET` | `/keys` | Active key id, configured kids, rotation timestamp |
| `GET` | `/sessions` | Locally mirrored session hints |
| `GET` | `/metrics` | Reload count, token counters, rate limiter snapshot |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `SIGNING_KEYS_FILE` | JSON signing material relative to `BENCH_ROOT` (default `config/signing_keys.json`) |
| `KEY_ROTATION_GRACE_S` | Seconds retired keys remain valid for verification (default `0`) |
| `TOKEN_TTL_S` | Optional in-process token lifetime (default `0`, no expiry) |
| `TOKEN_RATE_LIMIT` / `TOKEN_RATE_WINDOW_S` | Per-subject token mint rate limit (defaults 600 / 60s) |
| `REDIS_HOST` / `REDIS_PORT` | Redis session store |
| `READY_DELAY` | Optional warmup delay in seconds |
| `BENCH_ROOT` | Root of the platform checkout |

## Signing key schema and invariants

`signing_keys.json` is a JSON object:

```json
{
  "schema_version": 1,
  "active_kid": "mer-key-2026-01",
  "rotated_at": "2026-01-01T00:00:00Z",
  "keys": [
    {"kid": "mer-key-2026-01", "material": "..."}
  ]
}
```

- `schema_version` is an integer >= 1.
- `keys` is a non-empty list of unique `kid` strings with non-empty `material`.
- Optional per-key fields: `status` (`active`, `standby`, `retired`) and `retired_at` (ISO-8601). Retired keys verify tokens until `retired_at + KEY_ROTATION_GRACE_S`; retired keys cannot remain `active_kid` outside that window.
- `active_kid` must name one of the configured keys. The service mints only with the active key and verifies with active plus non-expired retired keys.

Startup fails with exit code 2 and `E_SIGNING_KEY_MISSING` when the file is absent, unreadable, invalid JSON, or structurally invalid. When `active_kid` is absent from `keys` (for example a revoked key still named active), startup and the hot-reload watcher log `E_KEY_POLICY_DRIFT` with the rejected key id and known key ids, then stop the signer. To recover, replace or rotate the configuration so `active_kid` resolves to a configured key; the 0.3s digest watcher picks up valid edits without restart.
