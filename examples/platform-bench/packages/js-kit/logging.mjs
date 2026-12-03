import process from "node:process";

function utcIso() {
  return new Date().toISOString();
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
    process.stderr.write(line);
  } else {
    process.stdout.write(line);
  }
}