# Workers

Four portless background processes support the Meridian checkout path. Each writes a live-registry entry under `.runtime/live/` and a heartbeat file under `.runtime/`.

| Worker | Role | Module | Heartbeat |
| --- | --- | --- | --- |
| `worker_outbox.py` | Claims unpublished `outbox_events`, publishes to NATS, tracks attempts and dead-letters exhausted rows | `outbox_processor.py` | `.runtime/worker-outbox.heartbeat` |
| `worker_fulfillment.py` | Listens for `meridian.orders.created`, calls shipping dispatch with retries, records fulfillment receipts | `fulfillment_processor.py` | `.runtime/worker-fulfillment.heartbeat` |
| `worker_notifier.mjs` | Renders notification lines for order/shipment events, probes SMTP reachability, appends NDJSON | (self-contained) | `.runtime/worker-notifier.heartbeat` |
| `worker_telemetry.py` | Optional edge health poller with availability rollups | `telemetry_collector.py` | `.runtime/worker-telemetry.heartbeat` |

## Environment

| Variable | Purpose |
| --- | --- |
| `LOG_NOISE_INTERVAL_MS` | Background operational chatter interval (default `2000`; `0` disables) |
| `OUTBOX_BATCH_SIZE` / `OUTBOX_MAX_ATTEMPTS` | Outbox batch and dead-letter threshold (defaults `20` / `5`) |
| `TELEMETRY_NOISE_MODE` | Set `flap` only when testing restart behavior; the telemetry worker logs `W_TELEMETRY_SINK_TIMEOUT` and exits 1 after two beats past 2.5s |
| `HEARTBEAT` | Heartbeat file path override |
| `NOTIFY_LOG` | Notification NDJSON path (default `.runtime/notifications.ndjson`) |

`worker-telemetry` is safe to omit in constrained environments. `worker-outbox` adapts to schemas without migration 006 columns by tracking attempts in memory, while migrated databases persist `attempts`, `last_error`, and `dead_lettered_at` on `outbox_events`.
