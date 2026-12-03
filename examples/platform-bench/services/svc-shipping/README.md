# svc-shipping

`POST /dispatch`, `GET /shipments`, `GET /health`. Publishes `meridian.shipments.dispatched` on NATS.

Build from `services/`: `go build -o bin/svc-shipping ./svc-shipping`.