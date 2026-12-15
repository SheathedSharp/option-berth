# Meridian Commerce Platform (v6)

Polyglot reference stack for agent evaluation: Python, Node.js, and Go services share Postgres, Redis, and NATS with stdlib-only wire clients. Twenty runtime entries (including three containers and two read-only machine references) model a storefront checkout saga with outbox publishing, fulfillment, webhooks, and admin visibility.

## Layout

- `contracts/domain.json` — shared commerce contract; regenerate language bindings with `make codegen`.
- `migrations/` — ordered, idempotent Postgres schema migrations (`001`–`007`) applied by `make migrate` or per-service `prepare` steps.
- `packages/` — Python (`py_kit`, `py_contracts`) and Node (`js-kit`, `js-contracts`) shared kits plus generated contract modules.
- `services/` — domain microservices, BFFs, and edge proxy. Go services live in the `meridian/services` module (`services/go.mod`) and split into `internal/` packages; Python and Node services use directory modules with sibling tests.
- `apps/web-store` and `apps/web-admin` — static bundles built with `make build-web`.
- `workers/` — four portless background processors with extracted processor modules (see `workers/README.md`).
- `.env.example` — manual local URL defaults; `Makefile` — common dev commands.

Each service documents its endpoints, environment variables, configuration schemas, and invariants in `services/<name>/README.md`.

## Typical local flow

1. Copy `.env.example` to `.env` and start dependencies (Postgres, Redis, NATS) per your environment.
2. `make codegen && make migrate && make build-go && make build-web`
3. Start services in dependency order using your manifest or manual `PORT=...` invocations.
4. `make smoke` exercises a single checkout when the stack is up.

## Operational noise

Services emit realistic structured operational chatter. `LOG_NOISE_INTERVAL_MS` controls the interval (default `2000`; `0` disables it for quiet unit tests). Chatter is log-only and never changes request state.

## Tests

- Go: `cd services && go test -race ./...`
- Python: `python3 -m unittest discover -s services -p 'test_*.py'` (plus `packages` kit tests)
- Node: `node --test services/svc-orders/orders.test.mjs services/svc-payments/payments.test.mjs services/bff-store/bff_store.test.mjs`
- Apps: `node apps/web-store/build.mjs && node apps/web-admin/build.mjs`

## Contract changes

Edit `contracts/domain.json`, run `python3 scripts/codegen.py`, and rebuild services that embed generated constants (`svc-pricing`, `svc-orders`, frontends, BFFs as listed in each README). `scripts/generate_rates.py` and `scripts/generate_tax_tables.py` write baseline fixture configs for local experiments.
