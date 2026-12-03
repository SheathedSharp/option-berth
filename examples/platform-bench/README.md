# Meridian Platform Bench (v5)

Polyglot reference stack for agent evaluation: Python, Node.js, and Go services share Postgres, Redis, and NATS with stdlib-only wire clients. Twenty runtime entries (including three containers and two read-only machine references) model a storefront checkout saga with outbox publishing, fulfillment, webhooks, and admin visibility.

## Layout

- `contracts/domain.json` — shared commerce contract; regenerate language bindings with `make codegen`.
- `migrations/` — Postgres schema applied by `make migrate` or per-service `prepare` steps.
- `packages/` — Python and Node shared kits plus generated contract modules.
- `services/` — domain microservices, BFFs, and edge proxy (Go module in `services/go.mod`).
- `apps/web-store` and `apps/web-admin` — static bundles built with `make build-web`.
- `workers/` — four portless background processors (see `workers/README.md`).
- `.env.example` — manual local URL defaults; `Makefile` — common dev commands.

Each service documents its own endpoints, environment variables, and operational scripts in `services/<name>/README.md`.

## Typical local flow

1. Copy `.env.example` to `.env` and start dependencies (Postgres, Redis, NATS) per your environment.
2. `make codegen && make migrate && make build-go && make build-web`
3. Start services in dependency order using your manifest or manual `PORT=...` invocations.
4. `make smoke` exercises a single checkout when the stack is up.

## Contract changes

Edit `contracts/domain.json`, run `python3 scripts/codegen.py`, and rebuild services that embed generated constants (`svc-pricing`, `svc-orders`, frontends, BFFs as listed in each README).