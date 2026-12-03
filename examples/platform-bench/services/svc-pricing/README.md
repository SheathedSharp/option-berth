# svc-pricing

Go service: `POST /quote`, `GET /health`. Promo logic lives in `pricing.go`.

Build: `go build -o bin/svc-pricing ./svc-pricing` from `services/`. Test: `go test ./svc-pricing/...`.

Contract constants come from `contracts/domain.json` via `python3 scripts/codegen.py`. Tax regions: `config/tax_tables.json` (`scripts/generate_tax_tables.py`).