// Wire clients for Node.js 22 with no installable dependency: PostgreSQL v3.0
// simple query, Redis RESP2, and NATS publish — each speaking the protocol on
// a plain TCP socket from `node:net`.
//
// Every call opens a connection, does its work and ends the socket. The
// benchmark runs a handful of requests per second, so a pool would add state
// without buying anything.

import net from "node:net";

const DEFAULT_TIMEOUT_MS = 5000;

function connect(cfg = {}) {
  const host = cfg.host ?? "127.0.0.1";
  const port = Number(cfg.port);
  const timeoutMs = Number(cfg.timeoutMs ?? DEFAULT_TIMEOUT_MS);
  return new Promise((resolve, reject) => {
    const socket = net.createConnection({ host, port }, () => {
      socket.setNoDelay(true);
      resolve(socket);
    });
    socket.setTimeout(timeoutMs, () => {
      socket.destroy(new Error(`timed out after ${timeoutMs}ms talking to ${host}:${port}`));
    });
    socket.once("error", reject);
  });
}

// A tiny buffered reader over a socket's async iterator. `exact` blocks until
// the requested number of bytes arrived; `line` until CRLF.
function reader(socket) {
  const iterator = socket[Symbol.asyncIterator]();
  let buffer = Buffer.alloc(0);

  async function fill() {
    const { value, done } = await iterator.next();
    if (done) throw new Error("connection closed by peer");
    buffer = Buffer.concat([buffer, value]);
  }

  return {
    async exact(size) {
      while (buffer.length < size) await fill();
      const out = buffer.subarray(0, size);
      buffer = buffer.subarray(size);
      return out;
    },
    async line() {
      for (;;) {
        const index = buffer.indexOf("\r\n");
        if (index >= 0) {
          const out = buffer.subarray(0, index);
          buffer = buffer.subarray(index + 2);
          return out;
        }
        await fill();
      }
    },
  };
}

function int32(value) {
  const out = Buffer.alloc(4);
  out.writeInt32BE(value, 0);
  return out;
}

// ---------------------------------------------------------------------------
// PostgreSQL

export function pgQuote(value) {
  return `'${String(value).replaceAll("'", "''")}'`;
}

function pgMessage(kind, payload) {
  return Buffer.concat([Buffer.from(kind, "latin1"), int32(payload.length + 4), payload]);
}

function pgString(text) {
  return Buffer.concat([Buffer.from(text, "utf8"), Buffer.from([0])]);
}

function parseError(payload) {
  const fields = {};
  let offset = 0;
  while (offset < payload.length && payload[offset] !== 0) {
    const code = String.fromCharCode(payload[offset]);
    const end = payload.indexOf(0, offset + 1);
    fields[code] = payload.subarray(offset + 1, end).toString("utf8");
    offset = end + 1;
  }
  const error = new Error(`${fields.S ?? "ERROR"} ${fields.C ?? ""}: ${fields.M ?? ""}`.trim());
  error.code = fields.C;
  return error;
}

async function pgStartup(socket, read, cfg) {
  const user = cfg.user ?? "plat";
  const database = cfg.database ?? "plat_main";
  const params = Buffer.concat([
    Buffer.from(`user\0${user}\0database\0${database}\0\0`, "utf8"),
  ]);
  const body = Buffer.concat([int32(196608), params]);
  socket.write(Buffer.concat([int32(body.length + 4), body]));
  for (;;) {
    const header = await read.exact(5);
    const kind = header.subarray(0, 1).toString("latin1");
    const size = header.readInt32BE(1);
    const payload = await read.exact(size - 4);
    if (kind === "E") throw parseError(payload);
    if (kind === "R") {
      const method = payload.readInt32BE(0);
      if (method !== 0) {
        throw new Error(
          `authentication method ${method} is not supported; configure POSTGRES_HOST_AUTH_METHOD=trust`,
        );
      }
      continue;
    }
    if (kind === "Z") return;
    // S (ParameterStatus), K (BackendKeyData), N (NoticeResponse): no action.
  }
}

function pgRowDescription(payload) {
  const count = payload.readInt16BE(0);
  let offset = 2;
  const names = [];
  for (let index = 0; index < count; index += 1) {
    const end = payload.indexOf(0, offset);
    names.push(payload.subarray(offset, end).toString("utf8"));
    offset = end + 1 + 18;
  }
  return names;
}

function pgDataRow(payload, names) {
  const count = payload.readInt16BE(0);
  let offset = 2;
  const row = {};
  for (let index = 0; index < count; index += 1) {
    const length = payload.readInt32BE(offset);
    offset += 4;
    const name = names[index] ?? String(index);
    if (length === -1) {
      row[name] = null;
      continue;
    }
    row[name] = payload.subarray(offset, offset + length).toString("utf8");
    offset += length;
  }
  return row;
}

export async function pgQuery(cfg, sql) {
  const socket = await connect(cfg);
  const read = reader(socket);
  try {
    await pgStartup(socket, read, cfg);
    socket.write(pgMessage("Q", pgString(sql)));
    let names = [];
    const rows = [];
    for (;;) {
      const header = await read.exact(5);
      const kind = header.subarray(0, 1).toString("latin1");
      const size = header.readInt32BE(1);
      const payload = await read.exact(size - 4);
      if (kind === "T") names = pgRowDescription(payload);
      else if (kind === "D") rows.push(pgDataRow(payload, names));
      else if (kind === "E") throw parseError(payload);
      else if (kind === "Z") return rows;
      // C (CommandComplete), I (EmptyQueryResponse), N, S: nothing to return.
    }
  } finally {
    socket.end(pgMessage("X", Buffer.alloc(0)));
  }
}

// ---------------------------------------------------------------------------
// Redis

function redisCommand(args) {
  const parts = [`*${args.length}\r\n`];
  for (const arg of args) {
    const data = Buffer.isBuffer(arg) ? arg : Buffer.from(String(arg), "utf8");
    parts.push(`$${data.length}\r\n`);
    parts.push(data);
    parts.push("\r\n");
  }
  return Buffer.concat(parts.map((part) => (Buffer.isBuffer(part) ? part : Buffer.from(part, "utf8"))));
}

async function redisReply(read) {
  const line = await read.line();
  const prefix = String.fromCharCode(line[0]);
  const rest = line.subarray(1).toString("utf8");
  if (prefix === "+") return rest;
  if (prefix === "-") throw new Error(rest);
  if (prefix === ":") return Number.parseInt(rest, 10);
  if (prefix === "$") {
    const size = Number.parseInt(rest, 10);
    if (size === -1) return null;
    const data = await read.exact(size);
    await read.exact(2);
    return data.toString("utf8");
  }
  if (prefix === "*") {
    const size = Number.parseInt(rest, 10);
    if (size === -1) return null;
    const out = [];
    for (let index = 0; index < size; index += 1) out.push(await redisReply(read));
    return out;
  }
  throw new Error(`unknown Redis reply prefix ${JSON.stringify(prefix)}`);
}

export async function redisCmd(cfg, ...args) {
  const socket = await connect(cfg);
  const read = reader(socket);
  try {
    socket.write(redisCommand(args));
    return await redisReply(read);
  } finally {
    socket.end();
  }
}

// ---------------------------------------------------------------------------
// NATS

async function natsHandshake(cfg) {
  const socket = await connect(cfg);
  const read = reader(socket);
  const info = await read.line();
  if (!info.subarray(0, 5).toString("latin1").startsWith("INFO ")) {
    socket.destroy();
    throw new Error(`expected INFO from NATS, got ${JSON.stringify(info.toString("utf8"))}`);
  }
  socket.write('CONNECT {"verbose":false,"pedantic":false,"lang":"js","version":"bench"}\r\n');
  let parsed = {};
  try {
    parsed = JSON.parse(info.subarray(5).toString("utf8"));
  } catch {
    parsed = {};
  }
  return { socket, read, info: parsed };
}

export async function natsInfo(cfg) {
  const { socket, read, info } = await natsHandshake(cfg);
  try {
    socket.write("PING\r\n");
    for (;;) {
      const line = await read.line();
      const text = line.toString("latin1");
      if (text === "PONG") return info;
      if (text === "PING") socket.write("PONG\r\n");
      if (text.startsWith("-ERR")) throw new Error(text);
    }
  } finally {
    socket.end();
  }
}

export async function natsPublish(cfg, subject, payload) {
  const { socket, read } = await natsHandshake(cfg);
  const data = Buffer.isBuffer(payload) ? payload : Buffer.from(String(payload), "utf8");
  try {
    socket.write(Buffer.concat([
      Buffer.from(`PUB ${subject} ${data.length}\r\n`, "utf8"),
      data,
      Buffer.from("\r\n", "utf8"),
    ]));
    socket.write("PING\r\n");
    for (;;) {
      const text = (await read.line()).toString("latin1");
      if (text === "PONG") return true;
      if (text === "PING") socket.write("PONG\r\n");
      if (text.startsWith("-ERR")) throw new Error(text);
    }
  } finally {
    socket.end();
  }
}

export async function natsSubscribe(cfg, subjects, onMessage, shouldStop) {
  const host = cfg.host ?? "127.0.0.1";
  const port = Number(cfg.port ?? 4222);
  const pollMs = Number(cfg.pollMs ?? 250);

  const socket = await new Promise((resolve, reject) => {
    const s = net.createConnection({ host, port }, () => {
      s.setNoDelay(true);
      resolve(s);
    });
    const timer = setTimeout(() => {
      s.destroy(new Error(`timed out connecting to NATS ${host}:${port}`));
    }, DEFAULT_TIMEOUT_MS);
    s.once("connect", () => clearTimeout(timer));
    s.once("error", (err) => {
      clearTimeout(timer);
      reject(err);
    });
  });

  const read = reader(socket);
  const stopTimer = setInterval(() => {
    if (shouldStop()) {
      socket.destroy();
    }
  }, pollMs);
  stopTimer.unref();

  try {
    const info = await read.line();
    if (!info.subarray(0, 5).toString("latin1").startsWith("INFO ")) {
      throw new Error(`expected INFO from NATS, got ${JSON.stringify(info.toString("utf8"))}`);
    }
    socket.write('CONNECT {"verbose":false,"pedantic":false,"lang":"js","version":"bench"}\r\n');

    subjects.forEach((subject, idx) => {
      socket.write(Buffer.from(`SUB ${subject} ${idx + 1}\r\n`, "utf8"));
    });

    while (!shouldStop()) {
      let line;
      try {
        line = await read.line();
      } catch (err) {
        if (shouldStop()) break;
        throw err;
      }
      const text = line.toString("latin1");
      if (text === "PING") {
        socket.write("PONG\r\n");
        continue;
      }
      if (text === "PONG" || text.startsWith("+OK") || text.startsWith("INFO ")) {
        continue;
      }
      if (text.startsWith("-ERR")) {
        throw new Error(text);
      }
      if (text.startsWith("MSG ")) {
        const parts = text.split(" ");
        if (parts.length < 4) continue;
        const subject = parts[1];
        const size = Number.parseInt(parts[parts.length - 1], 10);
        const payloadBuf = await read.exact(size);
        await read.exact(2);
        await onMessage(subject, payloadBuf);
      }
    }
  } finally {
    clearInterval(stopTimer);
    socket.destroy();
  }
}

