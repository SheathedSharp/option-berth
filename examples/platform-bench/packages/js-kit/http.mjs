import http from "node:http";
import net from "node:net";
import process from "node:process";

import { removeLive, writeLive } from "./live.mjs";
import { logEvent } from "./logging.mjs";

export function sendJSON(res, status, payload) {
  const data = Buffer.from(JSON.stringify(payload));
  res.writeHead(status, {
    "Content-Type": "application/json",
    "Content-Length": data.length,
  });
  res.end(data);
}

export function readBody(req, limitBytes = 1_000_000) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let size = 0;
    req.on("data", (chunk) => {
      size += chunk.length;
      if (size > limitBytes) {
        req.destroy();
        reject(new Error(`request body larger than ${limitBytes} bytes`));
        return;
      }
      chunks.push(chunk);
    });
    req.on("end", () => resolve(Buffer.concat(chunks)));
    req.on("error", reject);
  });
}

export async function readJSON(req) {
  const raw = await readBody(req);
  if (raw.length === 0) return {};
  return JSON.parse(raw.toString("utf8"));
}

export async function fetchJSON(url, { method = "GET", body = null, headers = {}, timeoutMs = 2000 } = {}) {
  const response = await fetch(url, {
    method,
    body,
    headers,
    signal: AbortSignal.timeout(timeoutMs),
  });
  const text = await response.text();
  let parsed;
  try {
    parsed = text ? JSON.parse(text) : {};
  } catch {
    parsed = { error: text };
  }
  return { status: response.status, body: parsed };
}

export async function healthOf(baseURL, timeoutMs = 2000) {
  try {
    const { status, body } = await fetchJSON(`${baseURL.replace(/\/$/, "")}/health`, { timeoutMs });
    return { ok: status === 200 && body?.ok === true, detail: `status ${status}` };
  } catch (error) {
    return { ok: false, detail: `${error.name}: ${error.message}` };
  }
}

export function tcpOpen(host, port, timeoutMs = 500) {
  return new Promise((resolve) => {
    const socket = net.createConnection({ host, port: Number(port) }, () => {
      socket.destroy();
      resolve(true);
    });
    socket.setTimeout(timeoutMs, () => {
      socket.destroy();
      resolve(false);
    });
    socket.on("error", () => resolve(false));
  });
}

export function startServer(name, handler, options = {}) {
  const port = Number(process.env.PORT ?? options.port);
  if (!Number.isInteger(port) || port <= 0) {
    logEvent(name, "ERROR", "FATAL: positive integer PORT required", { code: "missing_port" });
    process.exit(2);
  }
  const root = options.root ?? process.cwd();
  const metadata = options.metadata ?? {};

  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? "/", `http://127.0.0.1:${port}`);
    const requestId = req.headers["x-request-id"];
    res.on("finish", () => {
      logEvent(name, "INFO", "http_request", {
        method: req.method,
        path: url.pathname,
        status: res.statusCode,
        request_id: requestId,
      });
    });
    Promise.resolve()
      .then(() => handler(req, res, url))
      .catch((error) => {
        if (res.headersSent) {
          res.destroy();
          return;
        }
        sendJSON(res, 500, { ok: false, service: name, error: `${error.name}: ${error.message}` });
      });
  });

  const stop = () => {
    logEvent(name, "INFO", "stopping");
    removeLive(root, name);
    server.close(() => {
      logEvent(name, "INFO", "stopped");
      process.exit(0);
    });
    setTimeout(() => process.exit(0), 2000).unref();
  };

  server.listen(port, "127.0.0.1", () => {
    logEvent(name, "INFO", "listening", { host: "127.0.0.1", port });
    writeLive(root, name, port, metadata);
  });
  process.on("SIGTERM", stop);
  process.on("SIGINT", stop);
  return server;
}

export function proxyRequest(req, res, targetBase, url) {
  return new Promise((resolve) => {
    const target = new URL(url.pathname + url.search, targetBase);
    const headers = { ...req.headers, host: target.host };
    const upstream = http.request(
      {
        hostname: target.hostname,
        port: target.port,
        path: target.pathname + target.search,
        method: req.method,
        headers,
      },
      (upstreamRes) => {
        res.writeHead(upstreamRes.statusCode ?? 502, upstreamRes.headers);
        upstreamRes.pipe(res);
        upstreamRes.on("end", resolve);
      },
    );
    upstream.on("error", (error) => {
      if (!res.headersSent) {
        sendJSON(res, 502, { ok: false, error: `upstream ${targetBase} failed: ${error.message}` });
      } else {
        res.destroy();
      }
      resolve();
    });
    req.pipe(upstream);
  });
}