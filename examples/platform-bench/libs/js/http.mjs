// The HTTP side of the Node services: one JSON response shape, one body
// reader, one dependency probe, one listener that stops on SIGTERM.
//
// Kept apart from `clients.mjs` so that file stays a pure wire-protocol
// implementation another language could compare against.

import http from "node:http";

export function log(line) {
  process.stdout.write(`${line}\n`);
}

export function logError(line) {
  process.stderr.write(`${line}\n`);
}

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

// A dependency answering 503 is a result, not a throw: the health endpoint has
// to name which dependency refused.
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

// `handler(req, res, url)` returns a promise; a rejection becomes a 500 JSON
// answer instead of an unhandled rejection.
export function startServer(name, handler) {
  const port = Number(process.env.PORT);
  if (!Number.isInteger(port) || port <= 0) {
    logError(`FATAL: ${name} requires a positive integer PORT in the environment`);
    process.exit(2);
  }
  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? "/", `http://127.0.0.1:${port}`);
    res.on("finish", () => log(`${name} ${req.method} ${url.pathname} -> ${res.statusCode}`));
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
  server.listen(port, "127.0.0.1", () => log(`${name} listening on 127.0.0.1:${port}`));
  const stop = () => {
    log(`${name} stopping`);
    server.close(() => {
      log(`${name} stopped`);
      process.exit(0);
    });
    setTimeout(() => process.exit(0), 2000).unref();
  };
  process.on("SIGTERM", stop);
  process.on("SIGINT", stop);
  return server;
}

// Forward one request to a backend unchanged: same method, headers, body and
// the backend's own status code.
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
