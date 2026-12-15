import process from "node:process";

function utcIso() {
  return new Date().toISOString();
}

let sinkOut = (line) => process.stdout.write(line);
let sinkErr = (line) => process.stderr.write(line);

// Tests can redirect log output without touching process.stdout/stderr (which
// the Node test reporter also uses).
export function setLogSinks(nextOut = null, nextErr = null) {
  const previous = { out: sinkOut, err: sinkErr };
  if (nextOut) sinkOut = nextOut;
  if (nextErr) sinkErr = nextErr;
  return previous;
}

export function logEvent(service, level, msg, extra = {}) {
  const record = {
    ts: utcIso(),
    level: String(level).toUpperCase(),
    service,
    pid: process.pid,
    msg,
    ...extra,
  };
  const line = `${JSON.stringify(record)}\n`;
  const upper = record.level;
  if (upper === "ERROR" || upper === "WARN" || upper === "WARNING") {
    sinkErr(line);
  } else {
    sinkOut(line);
  }
}

const CHATTER_TEMPLATES = [
  { level: "DEBUG", msg: "pool health sample", component: "pool" },
  { level: "INFO", msg: "cache gc cycle complete", component: "cache" },
  { level: "DEBUG", msg: "upstream probe ok", component: "upstream" },
  { level: "INFO", msg: "request queue depth sample", component: "queue" },
  { level: "DEBUG", msg: "runtime memory sample", component: "runtime" },
  { level: "INFO", msg: "scheduler tick processed", component: "scheduler" },
  { level: "WARN", msg: "upstream latency elevated", component: "upstream" },
  { level: "DEBUG", msg: "connection keepalive refreshed", component: "pool" },
];

const UPSTREAMS = ["redis", "postgres", "identity", "catalog", "pricing", "inventory", "payments"];

function seededRandom(seed) {
  let state = seed >>> 0;
  return () => {
    state = (state * 1664525 + 1013904223) >>> 0;
    return state / 0x100000000;
  };
}

function intBetween(rng, min, max) {
  return min + Math.floor(rng() * (max - min + 1));
}

export function resolveChatterIntervalMs(intervalMs = undefined, env = process.env) {
  const raw = intervalMs === undefined ? env.LOG_NOISE_INTERVAL_MS ?? "2000" : intervalMs;
  const parsed = Number(raw);
  if (!Number.isFinite(parsed) || parsed <= 0) return 0;
  return Math.floor(parsed);
}

export function emitChatterSample(service, tick, rng) {
  const template = CHATTER_TEMPLATES[Math.floor(rng() * CHATTER_TEMPLATES.length)];
  const fields = { component: template.component, tick };
  switch (template.component) {
    case "pool":
      fields.open_conns = intBetween(rng, 1, 8);
      fields.idle_conns = intBetween(rng, 0, 4);
      fields.wait_ms = intBetween(rng, 0, 12);
      break;
    case "cache":
      fields.entries = intBetween(rng, 64, 576);
      fields.evicted = intBetween(rng, 0, 6);
      fields.duration_ms = intBetween(rng, 1, 25);
      break;
    case "upstream":
      fields.target = UPSTREAMS[Math.floor(rng() * UPSTREAMS.length)];
      fields.latency_ms = template.level === "WARN" ? intBetween(rng, 140, 340) : intBetween(rng, 4, 95);
      fields.status = 200;
      break;
    case "queue":
      fields.depth = intBetween(rng, 0, 18);
      fields.in_flight = intBetween(rng, 0, 6);
      break;
    case "runtime":
      fields.heap_mb = intBetween(rng, 12, 108);
      fields.handles = intBetween(rng, 8, 64);
      break;
    default:
      fields.jobs_run = intBetween(rng, 0, 3);
      fields.due = 0;
  }
  logEvent(service, template.level, template.msg, {
    code: `chatter_${template.component}`,
    ...fields,
  });
}

// Starts a background operational chatter timer that emits realistic structured
// telemetry logs. The timer is unref'd so it can never keep the process alive.
// LOG_NOISE_INTERVAL_MS=0 disables it (used by unit tests).
export function startOperationalChatter(service, intervalMs = undefined, options = {}) {
  const resolved = resolveChatterIntervalMs(intervalMs, options.env ?? process.env);
  const handle = {
    service,
    intervalMs: resolved,
    tick: 0,
    active: false,
    stop() {
      if (handle._timer) {
        clearInterval(handle._timer);
        handle._timer = null;
      }
      handle.active = false;
    },
  };
  if (resolved <= 0) {
    return handle;
  }
  const seed = options.seed ?? ((process.pid * 7919 + service.length * 104729) >>> 0);
  const rng = seededRandom(seed);
  handle.active = true;
  handle._timer = setInterval(() => {
    handle.tick += 1;
    emitChatterSample(service, handle.tick, rng);
  }, resolved);
  handle._timer.unref?.();
  return handle;
}

export function logThroughputSummary(service, windowS, requests, errors) {
  const rate = windowS > 0 ? requests / windowS : 0;
  logEvent(service, "INFO", "throughput summary", {
    window_s: Number(windowS.toFixed(2)),
    requests,
    errors,
    requests_per_s: Number(rate.toFixed(2)),
  });
}
