# Workers

Four portless background processes support the Meridian checkout path.

| Worker | Role | Heartbeat |
| --- | --- | --- |
| `worker_outbox.py` | Publishes `outbox_events` rows to NATS | `.runtime/worker-outbox.heartbeat` |
| `worker_fulfillment.py` | Listens for `meridian.orders.created`, calls shipping dispatch | `.runtime/worker-fulfillment.heartbeat` |
| `worker_notifier.mjs` | Appends notification lines and probes SMTP reachability | `.runtime/worker-notifier.heartbeat` |
| `worker_telemetry.py` | Optional edge health poller (non-critical) | `.runtime/worker-telemetry.heartbeat` |

`worker-telemetry` is safe to omit in constrained environments; set `TELEMETRY_NOISE_MODE=flap` only when testing restart behavior.