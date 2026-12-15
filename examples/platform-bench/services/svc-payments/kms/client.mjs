// Optional external-kms probe and local envelope helper for svc-payments.
//
// external-kms is a read-only `machine:` reference in the benchmark manifest:
// the service must never start it and must stay ready when it is absent. The
// client therefore exposes reachability and a local software envelope fallback
// instead of making KMS a hard dependency.
import crypto from "node:crypto";

import { tcpOpen } from "../../../packages/js-kit/http.mjs";

export class LocalEnvelope {
  constructor(masterKey = crypto.randomBytes(32)) {
    this.masterKey = masterKey;
  }

  wrapKey(dataKey, context = "") {
    const iv = crypto.randomBytes(12);
    const cipher = crypto.createCipheriv("aes-256-gcm", this.masterKey, iv);
    cipher.setAAD(Buffer.from(context, "utf8"));
    const encrypted = Buffer.concat([cipher.update(dataKey), cipher.final()]);
    const tag = cipher.getAuthTag();
    return Buffer.concat([iv, tag, encrypted]).toString("base64");
  }

  unwrapKey(envelope, context = "") {
    const raw = Buffer.from(envelope, "base64");
    const iv = raw.subarray(0, 12);
    const tag = raw.subarray(12, 28);
    const ciphertext = raw.subarray(28);
    const decipher = crypto.createDecipheriv("aes-256-gcm", this.masterKey, iv);
    decipher.setAAD(Buffer.from(context, "utf8"));
    decipher.setAuthTag(tag);
    return Buffer.concat([decipher.update(ciphertext), decipher.final()]);
  }
}

export function createKmsClient({ port = null, host = "127.0.0.1", probe = tcpOpen, timeoutMs = 250 } = {}) {
  const envelope = new LocalEnvelope();
  const probes = { checks: 0, reachable: 0, last: false };

  async function reachable() {
    probes.checks += 1;
    if (!port) {
      probes.last = false;
      return false;
    }
    const ok = await probe(host, Number(port), timeoutMs);
    probes.last = Boolean(ok);
    if (ok) probes.reachable += 1;
    return probes.last;
  }

  return {
    port,
    host,
    reachable,
    wrapDataKey(dataKey, context = "") {
      return envelope.wrapKey(dataKey, context);
    },
    unwrapDataKey(wrapped, context = "") {
      return envelope.unwrapKey(wrapped, context);
    },
    generateDataKey() {
      return crypto.randomBytes(32);
    },
    status() {
      return {
        configured: Boolean(port),
        port,
        last_reachable: probes.last,
        checks: probes.checks,
        reachable_count: probes.reachable,
        envelope_mode: "local-aes-256-gcm",
      };
    },
  };
}
