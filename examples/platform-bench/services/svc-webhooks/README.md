# svc-webhooks

Python webhook ingress and delivery service. Modules: `signer.py` (HMAC signatures, timestamp/nonce replay protection), `dispatcher.py` (outbound delivery attempts, exponential backoff, dead-letter classification), `repository.py` (Postgres `webhook_deliveries`), `handlers.py` (NATS ingestion and routes), `server.py`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/health` | Postgres, NATS PING, and identity health probes |
| `GET` | `/deliveries` | Latest 50 ingested deliveries |
| `POST` | `/signature/verify` | Verify `{subject, payload, signature}` |
| `GET` | `/stats` | Delivery counts, dispatcher snapshot, replay guard size |
| `POST` | `/dispatch/plan` | Schedule an outbound delivery attempt |
| `POST` | `/dispatch/result` | Record an attempt result and compute retry/backoff or dead-letter |
| `GET` | `/dispatch/dead-letter` | Dead-letter queue entries |
| `GET` | `/metrics` | Request counters, connection state, metrics snapshot |

## Configuration

| Variable | Purpose |
| --- | --- |
| `PORT` | HTTP listen port (required) |
| `PG_HOST` / `PG_PORT` / `PG_DB` | Postgres deliveries |
| `NATS_HOST` / `NATS_PORT` | NATS subjects `meridian.orders.created`, `meridian.shipments.dispatched` |
| `IDENTITY_URL` | Identity health dependency |
| `BENCH_ROOT` | Root of the platform checkout |

## Signing invariant

Ingress rows persist `signature_for(subject, payload)` = hex `HMAC-SHA256(key="meridian-webhook-v5", msg=subject + "\n" + payload)`. Outbound envelopes add `X-Meridian-Timestamp` and `X-Meridian-Nonce` headers and sign `timestamp + "\n" + subject + "\n" + payload`; verification rejects missing headers, timestamps outside ±300s, bad signatures, and replayed nonces. Delivery attempts follow backoff steps `[1, 5, 30, 120, 600]` seconds (up to 6 attempts); 2xx is delivered, 408/425/429/5xx retry, other 4xx dead-letter immediately, and exhausted retries enter the DLQ.
