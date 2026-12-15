# edge-proxy

Go edge reverse proxy. Packages: `internal/router/` (route table and path rewrites, cached upstream health tracker, per-upstream circuit breakers, safe-method retry policy, hop-by-hop header sanitization, latency/metrics). `internal/httpapi/proxy.go` forwards requests with correlation IDs; `main.go` wires environment targets.

## Routes

| Path | Target | Rewrite |
| --- | --- | --- |
| `/api/store/*` | `BFF_STORE_URL` | `/api/*` |
| `/api/admin/version` | `BFF_ADMIN_URL` | `/version` |
| `/api/admin/*` | `BFF_ADMIN_URL` | `/api/*` |
| `/store`, `/store/*` | `WEB_STORE_URL` | strip `/store` |
| `/admin`, `/admin/*` | `WEB_ADMIN_URL` | strip `/admin` |
| `/` and other paths | `WEB_STORE_URL` | identity |

Control endpoints: `GET /health` aggregates `bff_store`, `bff_admin`, `web_store`, `web_admin` health booleans plus circuit states; `GET /routes` lists the route table; `GET /metrics` reports per-upstream request/error/retry/breaker-reject counters and latency percentiles.

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `BFF_STORE_URL`, `BFF_ADMIN_URL`, `WEB_STORE_URL`, `WEB_ADMIN_URL` | Upstream base URLs |
| `BREAKER_FAILURE_THRESHOLD` | Consecutive 5xx/transport failures before opening a breaker (default `5`) |
| `BREAKER_COOLDOWN_MS` | Open-to-half-open cooldown (default `5000`) |
| `HEALTH_CACHE_TTL_MS` | Health probe cache window (default `250`) |
| `BENCH_ROOT` | Root of the platform checkout (default `..`) |

Requests propagate `X-Request-Id` (generated when absent) and `X-Forwarded-For`/`X-Forwarded-Host`/`X-Forwarded-Proto`. Hop-by-hop headers and internal `Server`/`X-Powered-By` response headers are stripped. Only `GET`, `HEAD`, and `OPTIONS` retry transient 502/503/504 or transport errors; `POST` is never replayed. An open breaker answers 503 `{ok:false,error:"upstream circuit open"}` without contacting the upstream.

Build from `services/`: `go build -o bin/edge-proxy ./edge-proxy`. Test: `go test -race ./edge-proxy/...`.
