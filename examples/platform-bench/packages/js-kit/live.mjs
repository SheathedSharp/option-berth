import fs from "node:fs";
import path from "node:path";
import process from "node:process";

function utcIso() {
  return new Date().toISOString();
}

export function writeLive(root, service, port = null, metadata = {}) {
  const liveDir = path.join(root, ".runtime", "live");
  fs.mkdirSync(liveDir, { recursive: true });
  const target = path.join(liveDir, `${service}.json`);
  const document = {
    service,
    pid: process.pid,
    port,
    cwd: process.cwd(),
    started_at: utcIso(),
    metadata,
  };
  const tmp = `${target}.tmp`;
  fs.writeFileSync(tmp, `${JSON.stringify(document, null, 2)}\n`, "utf8");
  fs.renameSync(tmp, target);
  return target;
}

export function removeLive(root, service) {
  const target = path.join(root, ".runtime", "live", `${service}.json`);
  if (!fs.existsSync(target)) return;
  let storedPid;
  try {
    storedPid = JSON.parse(fs.readFileSync(target, "utf8")).pid;
  } catch {
    return;
  }
  if (storedPid !== process.pid) return;
  try {
    fs.unlinkSync(target);
  } catch {
    // ignore
  }
}