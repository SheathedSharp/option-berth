#!/usr/bin/env node

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { natsSubscribe } from "../packages/js-kit/clients.mjs";
import { tcpOpen } from "../packages/js-kit/http.mjs";
import { removeLive, writeLive } from "../packages/js-kit/live.mjs";
import { logEvent } from "../packages/js-kit/logging.mjs";

const service = "worker-notifier";
const here = path.dirname(fileURLToPath(import.meta.url));
const benchRoot = path.resolve(process.env.BENCH_ROOT || path.join(here, ".."));

const NATS = {
  host: process.env.NATS_HOST ?? "127.0.0.1",
  port: Number(process.env.NATS_PORT ?? 4222),
};
const smtpPort = Number(process.env.SMTP_PORT ?? 19425);
const notifyPath = path.resolve(benchRoot, process.env.NOTIFY_LOG || ".runtime/notifications.ndjson");
const heartbeatPath = path.resolve(benchRoot, process.env.HEARTBEAT || ".runtime/worker-notifier.heartbeat");

let stopping = false;
const state = { processed: 0, last_order_id: null };

function beat() {
  fs.mkdirSync(path.dirname(heartbeatPath), { recursive: true });
  const doc = {
    worker: service,
    pid: process.pid,
    updated_at: new Date().toISOString(),
    processed_count: state.processed,
    notified_count: state.processed,
    last_order_id: state.last_order_id,
  };
  const tmp = `${heartbeatPath}.tmp`;
  fs.writeFileSync(tmp, `${JSON.stringify(doc, null, 2)}\n`, "utf8");
  fs.renameSync(tmp, heartbeatPath);
}

async function appendLine(subject, orderId) {
  const smtpReachable = await tcpOpen("127.0.0.1", smtpPort);
  const line = {
    ts: new Date().toISOString(),
    subject,
    order_id: orderId,
    smtp_reachable: smtpReachable,
  };
  fs.mkdirSync(path.dirname(notifyPath), { recursive: true });
  fs.appendFileSync(notifyPath, `${JSON.stringify(line)}\n`, "utf8");
}

function stop() {
  stopping = true;
  removeLive(benchRoot, service);
  process.exit(0);
}

process.on("SIGTERM", stop);
process.on("SIGINT", stop);

writeLive(benchRoot, service, null, { kind: "worker" });
logEvent(service, "INFO", "worker_started");
beat();
const beatTimer = setInterval(beat, 500);
beatTimer.unref();

async function onMessage(subject, payload) {
  let orderId = "";
  try {
    const record = JSON.parse(payload.toString("utf8"));
    orderId = String(record.order_id ?? "");
  } catch {
    orderId = "";
  }
  state.processed += 1;
  state.last_order_id = orderId || state.last_order_id;
  await appendLine(subject, orderId);
  beat();
}

(async () => {
  while (!stopping) {
    try {
      await natsSubscribe(
        NATS,
        ["meridian.orders.created", "meridian.shipments.dispatched"],
        onMessage,
        () => stopping,
      );
    } catch (error) {
      if (stopping) break;
      logEvent(service, "WARN", "nats subscription dropped", { error: error.message });
      await new Promise((resolve) => setTimeout(resolve, 250));
    }
  }
})();
