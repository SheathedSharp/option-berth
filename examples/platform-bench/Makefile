.PHONY: codegen migrate build-go build-web test-go smoke

codegen:
	python3 scripts/codegen.py

migrate:
	python3 scripts/migrate_postgres.py

build-go:
	cd services && go build -o bin/svc-pricing ./svc-pricing && go build -o bin/svc-shipping ./svc-shipping && go build -o bin/bff-admin ./bff-admin && go build -o bin/edge-proxy ./edge-proxy

build-web:
	node apps/web-store/build.mjs
	node apps/web-admin/build.mjs

test-go:
	cd services && go test -race ./...

smoke:
	python3 scripts/smoke_checkout.py