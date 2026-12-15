#!/usr/bin/env node

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

import { natsSubscribe } from "../packages/js-kit/clients.mjs";
import { tcpOpen } from "../packages/js-kit/http.mjs";
import { removeLive, writeLive } from "../packages/js-kit/live.mjs";
import { logEvent, startOperationalChatter } from "../packages/js-kit/logging.mjs";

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

const TEMPLATES = {
  "meridian.orders.created": {
    template: "order_confirmation",
    recipientPrefix: "customer",
    build: (record) => ({
      subjectLine: `Order ${record.order_id || "unknown"} confirmed`,
      body: `Thanks for your order of ${record.qty ?? 1} x ${record.sku ?? "item"}.`,
    }),
  },
  "meridian.shipments.dispatched": {
    template: "shipment_dispatched",
    recipientPrefix: "customer",
    build: (record) => ({
      subjectLine: `Shipment for ${record.order_id || "unknown"} is on its way`,
      body: `Carrier ${record.carrier ?? "meridian-ground"} tracking ${record.tracking_code ?? "pending"}.`,
    }),
  },
};

function parseRecord(payload) {
  try {
    const record = JSON.parse(payload.toString("utf8"));
    return record && typeof record === "object" ? record : {};
  } catch {
    return {};
  }
}

export function renderNotification(subject, record) {
  const template = TEMPLATES[subject] ?? {
    template: "generic_event",
    recipientPrefix: "ops",
    build: () => ({ subjectLine: `Event ${subject}`, body: "Event recorded." }),
  };
  const rendered = template.build(record);
  return {
    template: template.template,
    recipient: `${template.recipientPrefix}+${record.order_id || "anonymous"}@meridian.example`,
    subject_line: rendered.subjectLine,
    body: rendered.body,
  };
}

let stopping = false;
const state = { processed: 0, failed: 0, last_order_id: null, last_subject: null };

function beat() {
  fs.mkdirSync(path.dirname(heartbeatPath), { recursive: true });
  const doc = {
    worker: service,
    pid: process.pid,
    updated_at: new Date().toISOString(),
    processed_count: state.processed,
    notified_count: state.processed,
    failed_count: state.failed,
    last_order_id: state.last_order_id,
    last_subject: state.last_subject,
  };
  const tmp = `${heartbeatPath}.tmp`;
  fs.writeFileSync(tmp, `${JSON.stringify(doc, null, 2)}\n`, "utf8");
  fs.renameSync(tmp, heartbeatPath);
}

async function appendLine(subject, orderId, record) {
  const smtpReachable = await tcpOpen("127.0.0.1", smtpPort);
  const rendered = renderNotification(subject, record);
  const line = {
    ts: new Date().toISOString(),
    subject,
    order_id: orderId,
    smtp_reachable: smtpReachable,
    template: rendered.template,
    recipient: rendered.recipient,
    subject_line: rendered.subject_line,
  };
  fs.mkdirSync(path.dirname(notifyPath), { recursive: true });
  fs.appendFileSync(notifyPath, `${JSON.stringify(line)}\n`, "utf8");
  return line;
}

function stop() {
  stopping = true;
  chatter?.stop?.();
  removeLive(benchRoot, service);
  process.exit(0);
}

const chatter = startOperationalChatter(service);

process.on("SIGTERM", stop);
process.on("SIGINT", stop);

writeLive(benchRoot, service, null, { kind: "worker" });
logEvent(service, "INFO", "worker_started");
beat();
const beatTimer = setInterval(beat, 500);
beatTimer.unref();

async function onMessage(subject, payload) {
  const record = parseRecord(payload);
  const orderId = String(record.order_id ?? "");
  state.processed += 1;
  state.last_order_id = orderId || state.last_order_id;
  state.last_subject = subject;
  try {
    const line = await appendLine(subject, orderId, record);
    logEvent(service, "INFO", "notification_appended", {
      subject,
      order_id: orderId,
      template: line.template,
      smtp_reachable: line.smtp_reachable,
    });
  } catch (error) {
    state.failed += 1;
    logEvent(service, "WARN", "notification_append_failed", { subject, error: error.message });
  }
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
