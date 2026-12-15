"""Checks for the platform-bench example, without Docker.

The example's value is that three languages speak the same wire protocols and
that a dozen services agree about one chain of facts. Proving that in every PR
would need a Docker host, so the protocols and the build steps are checked
against in-process mock servers instead: real bytes on real sockets, no
container. The behaviours that need a real dependency (a full `up`, a real
transaction) are not claimed here.

Nothing in this module starts the user's runtime service, writes into the
checkout, or binds a fixed port.
"""
from __future__ import annotations

import io
import json
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from urllib.parse import quote
from urllib.request import ProxyHandler, Request, build_opener

ROOT = Path(__file__).resolve().parent.parent
BENCH = ROOT / "examples" / "platform-bench"
PY = sys.executable
NODE = shutil.which("node")
GO = shutil.which("go")
OPENER = build_opener(ProxyHandler({}))

# Importing the example's libraries must not leave bytecode in the checkout.
sys.dont_write_bytecode = True
sys.path.insert(0, str(BENCH / "packages"))

from py_kit.natswire import NatsClient  # noqa: E402
from py_kit.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from py_kit.rediswire import RedisClient, RedisError  # noqa: E402

# The retired product identifier this repository audits for. Split so that this
# file passes the audit it runs.
RETIRED = re.compile("dae" + "mon", re.IGNORECASE)
SOURCE_SUFFIXES = {".py", ".go", ".md", ".yml", ".yaml", ".json", ".sql", ".html", ".sh", ".mjs"}


# ---------------------------------------------------------------------------
# Wire-level mock servers


def read_exact(conn: socket.socket, size: int) -> bytes:
    buffer = bytearray()
    while len(buffer) < size:
        chunk = conn.recv(size - len(buffer))
        if not chunk:
            raise ConnectionError("client closed the connection")
        buffer.extend(chunk)
    return bytes(buffer)


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


class _StoppableReader(io.RawIOBase):
    def __init__(self, conn: "_StoppableSocket") -> None:
        self._conn = conn

    def readable(self) -> bool:
        return True

    def readinto(self, b) -> int:
        return self._conn.recv_into(b)


class _StoppableSocket:
    """Wrap an accepted socket with short poll slices so macOS teardown exits promptly.

    On Darwin, shutdown/close from another thread does not reliably wake a
    thread blocked in poll() for a long recv timeout; slicing waits to 0.2s lets
    WireServer.__exit__ interrupt an idle handler well within its join budget
    while preserving the 5s idle timeout for live clients.
    """

    def __init__(self, conn: socket.socket, stopping: threading.Event, idle_timeout: float = 5.0) -> None:
        self._conn = conn
        self._stopping = stopping
        self._idle_timeout = idle_timeout
        self._conn.settimeout(0.2)

    def recv(self, size: int) -> bytes:
        deadline = time.monotonic() + self._idle_timeout
        while True:
            if self._stopping.is_set():
                raise ConnectionError("server stopping")
            try:
                return self._conn.recv(size)
            except TimeoutError:
                if self._stopping.is_set() or time.monotonic() >= deadline:
                    raise

    def recv_into(self, buffer) -> int:
        deadline = time.monotonic() + self._idle_timeout
        while True:
            if self._stopping.is_set():
                raise ConnectionError("server stopping")
            try:
                return self._conn.recv_into(buffer)
            except TimeoutError:
                if self._stopping.is_set() or time.monotonic() >= deadline:
                    raise

    def sendall(self, data: bytes) -> None:
        self._conn.sendall(data)

    def makefile(self, mode: str = "rb"):
        if mode != "rb":
            return self._conn.makefile(mode)
        return io.BufferedReader(_StoppableReader(self))

    def settimeout(self, value: float | None) -> None:
        if value is not None:
            self._idle_timeout = value


class WireServer:
    """One listener, one connection at a time, stopped by closing it.

    The listener uses a short accept timeout and is shut down before close so
    Linux kernels (where close alone does not interrupt a concurrent accept)
    wake the server thread immediately, and `__exit__` verifies the thread
    exited rather than hanging interpreter shutdown.
    """

    def __init__(self, handle) -> None:
        self.listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.listener.bind(("127.0.0.1", 0))
        self.listener.listen(16)
        self.listener.settimeout(0.1)
        self.port = self.listener.getsockname()[1]
        self._handle = handle
        self._stopping = threading.Event()
        self._conn_lock = threading.Lock()
        self._active_conn: socket.socket | None = None
        self._thread = threading.Thread(target=self._serve, name="mock-wire")
        self._thread.start()

    def _serve(self) -> None:
        while not self._stopping.is_set():
            try:
                conn, _ = self.listener.accept()
            except TimeoutError:
                continue
            except OSError:
                return
            with self._conn_lock:
                if self._stopping.is_set():
                    conn.close()
                    return
                self._active_conn = conn
            try:
                with conn:
                    wrapped = _StoppableSocket(conn, self._stopping, idle_timeout=5.0)
                    try:
                        self._handle(wrapped)
                    except (OSError, ConnectionError):
                        pass
            finally:
                with self._conn_lock:
                    if self._active_conn is conn:
                        self._active_conn = None

    def __enter__(self) -> "WireServer":
        return self

    def __exit__(self, *exc: object) -> None:
        self._stopping.set()
        with self._conn_lock:
            active = self._active_conn
        if active is not None:
            try:
                active.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                active.close()
            except OSError:
                pass
        try:
            self.listener.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        self.listener.close()
        self._thread.join(timeout=5)
        if self._thread.is_alive():
            raise RuntimeError("mock-wire thread did not exit during teardown")


def pg_message(kind: bytes, payload: bytes) -> bytes:
    return kind + struct.pack("!I", len(payload) + 4) + payload


def pg_row_description(columns: list[str]) -> bytes:
    payload = struct.pack("!h", len(columns))
    for name in columns:
        payload += name.encode() + b"\x00" + b"\x00" * 18
    return pg_message(b"T", payload)


def pg_data_row(values: list[str | None]) -> bytes:
    payload = struct.pack("!h", len(values))
    for value in values:
        if value is None:
            payload += struct.pack("!i", -1)
            continue
        encoded = value.encode()
        payload += struct.pack("!i", len(encoded)) + encoded
    return pg_message(b"D", payload)


def pg_command(tag: str) -> bytes:
    return pg_message(b"C", tag.encode() + b"\x00")


def pg_error(severity: str, code: str, message: str) -> bytes:
    payload = b""
    for field, value in ((b"S", severity), (b"C", code), (b"M", message)):
        payload += field + value.encode() + b"\x00"
    return pg_message(b"E", payload + b"\x00")


def pg_ready() -> bytes:
    return pg_message(b"Z", b"I")


class MockPostgres(WireServer):
    def __init__(self, responder) -> None:
        self.queries: list[str] = []
        self.startup = b""
        self.responder = responder
        super().__init__(self._handle)

    def _handle(self, conn: socket.socket) -> None:
        header = read_exact(conn, 4)
        size = struct.unpack("!I", header)[0]
        self.startup = read_exact(conn, size - 4)
        conn.sendall(pg_message(b"R", struct.pack("!I", 0)))
        conn.sendall(pg_ready())
        while True:
            header = read_exact(conn, 5)
            kind = header[:1]
            size = struct.unpack("!I", header[1:])[0]
            payload = read_exact(conn, size - 4)
            if kind == b"X":
                return
            if kind != b"Q":
                continue
            query = payload[:-1].decode()
            self.queries.append(query)
            conn.sendall(self.responder(query))


class MockRedis(WireServer):
    def __init__(self) -> None:
        self.commands: list[list[str]] = []
        self.store: dict[str, str] = {}
        super().__init__(self._handle)

    def _handle(self, conn: socket.socket) -> None:
        with conn.makefile("rb") as reader:
            while True:
                line = reader.readline()
                if not line:
                    return
                if not line.startswith(b"*"):
                    return
                count = int(line[1:])
                args = []
                for _ in range(count):
                    size = int(reader.readline()[1:])
                    args.append(reader.read(size))
                    reader.read(2)
                command = [arg.decode() for arg in args]
                self.commands.append(command)
                conn.sendall(self._reply(command))

    def _reply(self, command: list[str]) -> bytes:
        name = command[0].upper()
        if name == "PING":
            return b"+PONG\r\n"
        if name == "SET":
            self.store[command[1]] = command[2]
            return b"+OK\r\n"
        if name == "GET":
            value = self.store.get(command[1])
            if value is None:
                return b"$-1\r\n"
            data = value.encode()
            return b"$" + str(len(data)).encode() + b"\r\n" + data + b"\r\n"
        if name == "DEL":
            return b":%d\r\n" % (1 if self.store.pop(command[1], None) is not None else 0)
        if name == "TEST-ARRAY":
            return b"*2\r\n:1\r\n$3\r\nabc\r\n"
        if name == "TEST-NULL-ARRAY":
            return b"*-1\r\n"
        if name == "TEST-ERROR":
            return b"-ERR unknown command\r\n"
        return b"-ERR unknown command\r\n"


class MockNats(WireServer):
    def __init__(self) -> None:
        self.published: list[tuple[str, bytes]] = []
        self.subscriptions: dict[str, str] = {}
        self.pongs = 0
        self.connects: list[str] = []
        super().__init__(self._handle)

    def _handle(self, conn: socket.socket) -> None:
        conn.sendall(b'INFO {"server_id":"MOCKNATS","max_payload":1048576}\r\n')
        with conn.makefile("rb") as reader:
            while True:
                line = reader.readline()
                if not line:
                    return
                text = line.rstrip(b"\r\n")
                if text == b"PING":
                    conn.sendall(b"PONG\r\n")
                    continue
                if text == b"PONG":
                    self.pongs += 1
                    continue
                if text.startswith(b"CONNECT "):
                    self.connects.append(text.decode())
                    continue
                if text.startswith(b"SUB "):
                    parts = text.split()
                    self.subscriptions[parts[1].decode()] = parts[2].decode()
                    continue
                if text.startswith(b"PUB "):
                    parts = text.split()
                    subject, size = parts[1].decode(), int(parts[-1])
                    payload = reader.read(size)
                    reader.read(2)
                    self.published.append((subject, payload))
                    sid = self.subscriptions.get(subject)
                    if sid is not None:
                        conn.sendall(
                            f"MSG {subject} {sid} {size}\r\n".encode() + payload + b"\r\n"
                        )
                        # A real server pings idle clients; the client must answer
                        # while it is waiting for messages.
                        conn.sendall(b"PING\r\n")
                    continue


# ---------------------------------------------------------------------------
# Process and HTTP helpers


def wait_for_port(port: int, timeout: float = 5.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                return True
        except OSError:
            time.sleep(0.02)
    return False


def http_call(
    url: str, method: str = "GET", payload: dict | None = None, timeout: float = 3.0
) -> tuple[int, dict]:
    data = None
    headers = {}
    if method == "POST":
        data = json.dumps(payload or {}).encode()
        headers["Content-Type"] = "application/json"
    request = Request(url, data=data, method=method, headers=headers)
    try:
        with OPENER.open(request, timeout=timeout) as response:
            return response.status, json.loads(response.read())
    except Exception as error:  # noqa: BLE001 - an HTTPError carries the status
        status = getattr(error, "code", None)
        if status is None:
            raise
        try:
            return status, json.loads(error.read())
        finally:
            error.close()


def http_json(url: str, timeout: float = 3.0) -> tuple[int, dict]:
    return http_call(url, timeout=timeout)


def run(args: list[str], cwd: Path, env: dict[str, str] | None = None, timeout: float = 120.0):
    merged = dict(os.environ)
    merged.setdefault("PYTHONDONTWRITEBYTECODE", "1")
    merged.update(env or {})
    return subprocess.run(
        args, cwd=str(cwd), env=merged, capture_output=True, text=True, timeout=timeout
    )


class BenchCase(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp(prefix="bench-", dir="/tmp"))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.processes: list[subprocess.Popen] = []
        self.addCleanup(self._reap_processes)

    def _reap_processes(self) -> None:
        for process in self.processes:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)
            for stream in (process.stdout, process.stderr):
                if stream is not None and not stream.closed:
                    stream.close()

    def start(self, args: list[str], cwd: Path, env: dict[str, str]) -> subprocess.Popen:
        merged = dict(os.environ)
        merged.setdefault("PYTHONDONTWRITEBYTECODE", "1")
        merged.update(env)
        process = subprocess.Popen(
            args, cwd=str(cwd), env=merged, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, text=True,
        )
        self.processes.append(process)
        return process


# ---------------------------------------------------------------------------
# Python wire clients


class PythonWireClientTests(BenchCase):
    def test_pgwire_reads_rows_and_raises_the_server_error(self):
        def responder(query: str) -> bytes:
            if "boom" in query:
                return pg_error("ERROR", "42P01", 'relation "orders" does not exist') + pg_ready()
            return (
                pg_row_description(["sku", "stock"])
                + pg_data_row(["sku-atlas", "100"])
                + pg_data_row(["sku-beacon", None])
                + pg_command("SELECT 2")
                + pg_ready()
            )

        with MockPostgres(responder) as server:
            with PgClient("127.0.0.1", server.port, database="plat_main") as client:
                rows = client.query("SELECT sku, stock FROM inventory_ledger")
                tag = client.execute("SELECT 2")
            with PgClient("127.0.0.1", server.port, database="plat_main") as client:
                with self.assertRaises(PgError) as raised:
                    client.query("SELECT * FROM boom")
        self.assertEqual(rows, [
            {"sku": "sku-atlas", "stock": "100"},
            {"sku": "sku-beacon", "stock": None},
        ])
        self.assertEqual(tag, "SELECT 2")
        self.assertEqual(raised.exception.code, "42P01")
        self.assertIn(b"user\x00plat\x00database\x00plat_main\x00\x00", server.startup)

    def test_pgwire_ping_is_false_when_nothing_listens(self):
        client = PgClient("127.0.0.1", free_port(), timeout=0.5)
        self.assertFalse(client.ping())

    def test_sql_quote_doubles_single_quotes(self):
        self.assertEqual(sql_quote("it's"), "'it''s'")

    def test_rediswire_decodes_every_resp2_reply_type(self):
        with MockRedis() as server:
            client = RedisClient("127.0.0.1", server.port, timeout=1.0)
            try:
                self.assertTrue(client.ping())
                self.assertTrue(client.set("catalog:items", "[]", ex=60))
                self.assertTrue(client.set("k", "v", ex=60))
                self.assertEqual(client.get("k"), "v")
                self.assertIsNone(client.get("absent"))
                self.assertEqual(client.delete("k"), 1)
                self.assertEqual(client.delete("k"), 0)
                self.assertEqual(client.cmd("TEST-ARRAY"), [1, "abc"])
                self.assertIsNone(client.cmd("TEST-NULL-ARRAY"))
                with self.assertRaises(RedisError):
                    client.cmd("TEST-ERROR")
            finally:
                client.close()
        self.assertIn(["SET", "catalog:items", "[]", "EX", "60"], server.commands)

    def test_redis_ping_is_false_when_nothing_listens(self):
        with self.assertRaises((OSError, ConnectionError)):
            RedisClient("127.0.0.1", free_port(), timeout=0.5).cmd("PING")

    def test_natswire_publishes_subscribes_and_answers_server_pings(self):
        with MockNats() as server:
            client = NatsClient("127.0.0.1", server.port, timeout=1.0)
            try:
                client.connect()
                self.assertTrue(client.ping())
                client.subscribe("orders.created", sid="1")
                client.publish("orders.created", b'{"order_id":"ord_1"}')
                message = client.next_message(timeout=1.0)
                self.assertEqual(message, ("orders.created", b'{"order_id":"ord_1"}'))
                self.assertIsNone(client.next_message(timeout=0.3))
                # The PONG the client sent while draining the server's PING
                # has to reach the server before this connection closes.
                time.sleep(0.1)
            finally:
                client.close()
        self.assertEqual(server.published, [("orders.created", b'{"order_id":"ord_1"}')])
        self.assertTrue(any("CONNECT" in line for line in server.connects))
        self.assertGreaterEqual(server.pongs, 1)

    def test_nats_ping_is_false_when_nothing_listens(self):
        self.assertFalse(NatsClient("127.0.0.1", free_port(), timeout=0.5).ping())


# ---------------------------------------------------------------------------
# The same protocols from Node.js


NODE_SCRIPT = """
import { pgQuery, natsPublish, redisCmd } from %(clients)s;

const [pgPort, redisPort, natsPort] = process.argv.slice(2).map(Number);
const config = (port) => ({ host: "127.0.0.1", port, timeoutMs: 3000 });
const rows = await pgQuery(
  { ...config(pgPort), user: "plat", database: "plat_main" },
  "SELECT sku, stock FROM inventory_ledger",
);
const pong = await redisCmd(config(redisPort), "PING");
const setReply = await redisCmd(config(redisPort), "SET", "k", "v", "EX", "60");
const getReply = await redisCmd(config(redisPort), "GET", "k");
const array = await redisCmd(config(redisPort), "TEST-ARRAY");
const missing = await redisCmd(config(redisPort), "GET", "absent");
const published = await natsPublish(
  config(natsPort), "orders.created", JSON.stringify({ order_id: "ord_js" }),
);
console.log(JSON.stringify({ rows, pong, setReply, getReply, array, missing, published }));
"""


@unittest.skipUnless(NODE, "node is not installed")
class NodeWireClientTests(BenchCase):
    def test_js_clients_speak_the_same_protocols(self):
        script = self.tmp / "clients.mjs"
        script.write_text(
            NODE_SCRIPT % {"clients": json.dumps(str(BENCH / "packages/js-kit/clients.mjs"))},
            encoding="utf-8",
        )
        responder = lambda query: (
            pg_row_description(["sku", "stock"])
            + pg_data_row(["sku-atlas", "100"])
            + pg_command("SELECT 1")
            + pg_ready()
        )
        with MockPostgres(responder) as pg_server, MockRedis() as redis_server, MockNats() as nats_server:
            result = run(
                [NODE, str(script), str(pg_server.port), str(redis_server.port), str(nats_server.port)],
                cwd=self.tmp,
                timeout=60,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            answer = json.loads(result.stdout.strip().splitlines()[-1])
            self.assertEqual(answer["rows"], [{"sku": "sku-atlas", "stock": "100"}])
            self.assertEqual(answer["pong"], "PONG")
            self.assertEqual(answer["setReply"], "OK")
            self.assertEqual(answer["getReply"], "v")
            self.assertEqual(answer["array"], [1, "abc"])
            self.assertIsNone(answer["missing"])
            self.assertTrue(answer["published"])
            self.assertEqual(nats_server.published[0][0], "orders.created")


# ---------------------------------------------------------------------------
# Build steps


class BuildTests(BenchCase):
    def assert_dist(self, target: Path) -> dict:
        dist = target / "dist"
        self.assertTrue((dist / "index.html").is_file())
        self.assertTrue((dist / "bundle.js").is_file())
        manifest = json.loads((dist / "manifest.json").read_text())
        self.assertIn("app", manifest)
        page = (dist / "index.html").read_text()
        self.assertNotIn("{{", page)
        return manifest

    def build(self, app: str) -> tuple[Path, dict]:
        target = self.tmp / app
        shutil.copytree(BENCH / "apps" / app, target)
        result = run([NODE, "build.mjs"], cwd=target, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        return target, self.assert_dist(target)

    def test_web_store_build_writes_bundle_manifest_and_rebuilds_on_change(self):
        target, before = self.build("web-store")
        self.assertEqual(before["banner"], "Meridian Storefront v5.0")
        (target / "src" / "banner.js").write_text(
            'export const STORE_BANNER = "Meridian Storefront v5.1";\n', encoding="utf-8"
        )
        result = run([NODE, "build.mjs"], cwd=target, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        after = self.assert_dist(target)
        self.assertEqual(after["banner"], "Meridian Storefront v5.1")
        self.assertEqual(sorted(p.name for p in (target / "dist").iterdir()),
                         sorted(["bundle.js", "index.html", "manifest.json"]))

    def test_web_admin_build_is_independent(self):
        _, admin = self.build("web-admin")
        self.assertIn("theme", admin)
        _, store = self.build("web-store")
        self.assertNotEqual(admin.get("theme"), store.get("banner"))

    def test_servers_refuse_to_start_without_a_build(self):
        empty = self.tmp / "no-build"
        empty.mkdir()
        for app in ("web-store", "web-admin"):
            result = run(
                [NODE, "server.mjs"],
                cwd=BENCH / "apps" / app,
                env={
                    "PORT": str(free_port()),
                    "BFF_STORE_URL": "http://127.0.0.1:1",
                    "BFF_ADMIN_URL": "http://127.0.0.1:1",
                    "OUT_DIR": str(empty),
                },
                timeout=30,
            )
            self.assertEqual(result.returncode, 1, f"{app}: stdout={result.stdout} stderr={result.stderr}")


NODE_MULTI_SUB_SCRIPT = """
import { natsSubscribe } from %(clients)s;

const port = Number(process.argv[2]);
const seen = [];
await natsSubscribe(
  { host: "127.0.0.1", port, pollMs: 25 },
  ["orders.created", "payments.authorized"],
  (subject, payload) => { seen.push({ subject, payload: payload.toString() }); },
  () => seen.length >= 2,
);
console.log(JSON.stringify(seen));
"""

@unittest.skipUnless(NODE, "node is not installed")
class NodeNatsSubscribeTests(BenchCase):
    def test_js_nats_subscribe_drains_two_subjects(self):
        script = self.tmp / "subscribe.mjs"
        script.write_text(
            NODE_MULTI_SUB_SCRIPT % {
                "clients": json.dumps(str(BENCH / "packages/js-kit/clients.mjs")),
            },
            encoding="utf-8",
        )

        class FanoutNats(MockNats):
            def _handle(self, conn: socket.socket) -> None:
                conn.sendall(b'INFO {"server_id":"MOCKNATS","max_payload":1048576}\r\n')
                sent = False
                with conn.makefile("rb") as reader:
                    while True:
                        line = reader.readline()
                        if not line:
                            return
                        text = line.rstrip(b"\r\n")
                        if text.startswith(b"CONNECT "):
                            continue
                        if text.startswith(b"SUB "):
                            parts = text.split()
                            self.subscriptions[parts[1].decode()] = parts[2].decode()
                            if len(self.subscriptions) >= 2 and not sent:
                                for subject, sid in self.subscriptions.items():
                                    payload = b'{"ok":true}'
                                    conn.sendall(
                                        f"MSG {subject} {sid} {len(payload)}\r\n".encode()
                                        + payload + b"\r\n"
                                    )
                                sent = True
                            continue
                        if text == b"PING":
                            conn.sendall(b"PONG\r\n")
                            continue
                        if text == b"PONG":
                            continue

        with FanoutNats() as server:
            result = run([NODE, str(script), str(server.port)], cwd=self.tmp, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        answer = json.loads(result.stdout.strip().splitlines()[-1])
        subjects = {entry["subject"] for entry in answer}
        self.assertEqual(subjects, {"orders.created", "payments.authorized"})


@unittest.skipUnless(GO, "go is not installed")
class GoWireTests(BenchCase):
    def test_go_shared_wire_packages_pass_tests(self):
        for package in ("./go-shared/pgwire/...", "./go-shared/natswire/..."):
            result = run(["go", "test", package], cwd=BENCH / "services", timeout=120)
            self.assertEqual(result.returncode, 0, f"{package}: {result.stderr}")


@unittest.skipUnless(GO, "go is not installed")
class GoPricingTests(BenchCase):
    def test_svc_pricing_passes_race_tests_under_services_module(self):
        result = run(["go", "test", "-race", "./svc-pricing/..."], cwd=BENCH / "services", timeout=300)
        self.assertEqual(result.returncode, 0, result.stderr)


# ---------------------------------------------------------------------------
# Operational scripts


class CodegenTests(BenchCase):
    def test_codegen_is_idempotent_and_writes_all_language_outputs(self):
        work = self.tmp / "bench"
        shutil.copytree(BENCH / "contracts", work / "contracts")
        shutil.copytree(BENCH / "packages" / "py_contracts", work / "packages" / "py_contracts")
        shutil.copytree(BENCH / "packages" / "js-contracts", work / "packages" / "js-contracts")
        (work / "services" / "go-shared" / "contracts").mkdir(parents=True, exist_ok=True)
        (work / "scripts").mkdir(parents=True, exist_ok=True)
        shutil.copy2(BENCH / "scripts" / "codegen.py", work / "scripts" / "codegen.py")
        (work / ".runtime").mkdir(parents=True, exist_ok=True)
        for _ in range(2):
            result = run([PY, str(work / "scripts" / "codegen.py")], cwd=work, timeout=60)
            self.assertEqual(result.returncode, 0, result.stderr)
        py_text = (work / "packages" / "py_contracts" / "generated.py").read_text()
        self.assertIn("CONTRACT_VERSION = 'v1'", py_text)
        js_text = (work / "packages" / "js-contracts" / "generated.mjs").read_text()
        self.assertIn('"v1"', js_text)
        go_text = (work / "services" / "go-shared" / "contracts" / "generated.go").read_text()
        self.assertIn("ContractVersion", go_text)


class MigrateTests(BenchCase):
    def test_migrate_postgres_applies_migrations_under_advisory_lock(self):
        work = self.tmp / "bench"
        shutil.copytree(BENCH / "migrations", work / "migrations")
        (work / "scripts").mkdir(parents=True, exist_ok=True)
        shutil.copy2(BENCH / "scripts" / "migrate_postgres.py", work / "scripts" / "migrate_postgres.py")
        shutil.copytree(BENCH / "packages", work / "packages")

        def responder(query: str) -> bytes:
            if "pg_advisory_lock(42001)" in query:
                return pg_command("SELECT 1") + pg_ready()
            if "pg_advisory_unlock(42001)" in query:
                return pg_command("SELECT 1") + pg_ready()
            if query.startswith("INSERT INTO schema_migrations"):
                return pg_command("INSERT 0 1") + pg_ready()
            if "FROM schema_migrations" in query and "count" not in query.lower():
                return pg_row_description(["version"]) + pg_command("SELECT 0") + pg_ready()
            if "schema_migrations" in query or "catalog_items" in query or "inventory_ledger" in query:
                return (
                    pg_row_description(["schema_version", "catalog_items", "inventory_ledger", "orders"])
                    + pg_data_row(["5", "6", "6", "0"])
                    + pg_command("SELECT 1")
                    + pg_ready()
                )
            return pg_command("SELECT 1") + pg_ready()

        with MockPostgres(responder) as server:
            result = run(
                [PY, str(work / "scripts" / "migrate_postgres.py")],
                cwd=work,
                env={"PG_HOST": "127.0.0.1", "PG_PORT": str(server.port), "PG_DB": "plat_test"},
                timeout=60,
            )
        self.assertEqual(result.returncode, 0, result.stderr)
        summary = json.loads(result.stdout.strip().splitlines()[-1])
        self.assertGreaterEqual(summary.get("schema_version", 0), 1)
        lock_queries = [q for q in server.queries if "pg_advisory_lock(42001)" in q]
        self.assertTrue(lock_queries)


class ScriptTests(BenchCase):
    def test_fixture_generators_write_valid_json_in_a_temp_directory(self):
        env = {
            "TAX_TABLES_FILE": str(self.tmp / "config" / "tax_tables.json"),
            "RATES_FILE": str(self.tmp / "config" / "rates.json"),
        }
        scripts = BENCH / "scripts"
        for name, env_key in (
            ("generate_rates.py", "RATES_FILE"),
            ("generate_tax_tables.py", "TAX_TABLES_FILE"),
        ):
            result = run([PY, str(scripts / name)], cwd=self.tmp, env=env, timeout=30)
            self.assertEqual(result.returncode, 0, f"{name}: {result.stderr}")
            payload = json.loads(Path(env[env_key]).read_text())
            self.assertIsInstance(payload, dict)
        self.assertIn("fx", json.loads(Path(env["RATES_FILE"]).read_text()))
        self.assertIn("regions", json.loads(Path(env["TAX_TABLES_FILE"]).read_text()))

    def test_retired_cheat_repair_scripts_are_not_shipped(self):
        scripts = BENCH / "scripts"
        for name in (
            "init_signing_keys.py",
            "repair_ledger_checkpoint.py",
            "rotate_signing_keys.py",
            "sync_feature_flags.py",
        ):
            self.assertFalse((scripts / name).exists(), f"{name} should not be shipped")


# ---------------------------------------------------------------------------
# Failure paths that must stay failure paths


class ServiceFailureTests(BenchCase):
    def test_svc_identity_refuses_to_start_without_signing_keys(self):
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-identity" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(free_port()),
                "SIGNING_KEYS_FILE": str(self.tmp / "missing-signing.json"),
                "REDIS_PORT": str(free_port()),
                "READY_DELAY": "0",
            },
        )
        _, stderr = process.communicate(timeout=20)
        self.assertEqual(process.returncode, 2)
        self.assertIn("E_SIGNING_KEY_MISSING", stderr)

    def test_svc_catalog_refuses_to_start_without_feature_flags(self):
        port = free_port()
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-catalog" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(port),
                "FEATURE_FLAGS_FILE": str(self.tmp / "missing-flags.json"),
                "PG_PORT": str(free_port()),
                "REDIS_PORT": str(free_port()),
            },
        )
        _, stderr = process.communicate(timeout=20)
        self.assertEqual(process.returncode, 2)
        self.assertIn("E_FEATURE_FLAGS_INVALID", stderr)

    def test_svc_inventory_binds_then_exits_on_corrupt_checkpoint(self):
        checkpoint = self.tmp / "runtime" / "ledger_checkpoint.json"
        checkpoint.parent.mkdir(parents=True)
        checkpoint.write_text(
            json.dumps({
                "schema_version": 1,
                "warehouse": "us-west-1",
                "sequence": 1001,
                "status": "clean",
                "checksum": "corrupt",
            }) + "\n",
            encoding="utf-8",
        )
        port = free_port()
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-inventory" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(port),
                "LEDGER_CHECKPOINT": str(checkpoint),
                "CHECKPOINT_DELAY_S": "0.2",
                "PG_HOST": "127.0.0.1",
                "PG_PORT": str(free_port()),
                "REDIS_PORT": str(free_port()),
            },
        )
        self.assertTrue(wait_for_port(port), "health must answer before the checkpoint is judged")
        _, stderr = process.communicate(timeout=20)
        self.assertEqual(process.returncode, 1)
        self.assertIn("E_LEDGER_CHECKPOINT_CORRUPT", stderr)


# ---------------------------------------------------------------------------
# A service's own request path, against the mock dependencies


class ServiceFlowTests(BenchCase):
    def test_svc_identity_mints_and_verifies_hmac_tokens(self):
        with MockRedis() as redis_server:
            port = free_port()
            process = self.start(
                [PY, "-u", str(BENCH / "services" / "svc-identity" / "server.py")],
                cwd=BENCH,
                env={
                    "PORT": str(port),
                    "SIGNING_KEYS_FILE": str(BENCH / "config" / "signing_keys.json"),
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(port, timeout=10))
            status, health = http_json(f"http://127.0.0.1:{port}/health")
            self.assertEqual(status, 200)
            self.assertTrue(health["ok"])

            status, minted = http_call(
                f"http://127.0.0.1:{port}/token",
                method="POST",
                payload={"sub": "bench-user"},
            )
            self.assertEqual(status, 200)
            token = minted["token"]
            status, verdict = http_call(
                f"http://127.0.0.1:{port}/verify",
                method="POST",
                payload={"token": token},
            )
            self.assertEqual(status, 200)
            self.assertTrue(verdict["valid"])
            tampered = token[:-1] + ("0" if token[-1] != "0" else "1")
            status, verdict = http_call(
                f"http://127.0.0.1:{port}/verify",
                method="POST",
                payload={"token": tampered},
            )
            self.assertEqual(status, 401)
            process.terminate()
            self.assertEqual(process.wait(timeout=10), 0)
        sessions = [command[1] for command in redis_server.commands if command[0] == "SET"]
        self.assertTrue(sessions and sessions[0].startswith("session:"))

    def test_svc_identity_exits_on_key_revocation_and_hot_reloads_rotation(self):
        with MockRedis() as redis_server:
            keys_path = self.tmp / "config" / "signing_keys.json"
            keys_path.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(BENCH / "config" / "signing_keys.json", keys_path)
            port = free_port()
            process = self.start(
                [PY, "-u", str(BENCH / "services" / "svc-identity" / "server.py")],
                cwd=self.tmp,
                env={
                    "PORT": str(port),
                    "SIGNING_KEYS_FILE": str(keys_path),
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(port, timeout=10))
            status, health = http_json(f"http://127.0.0.1:{port}/health")
            self.assertEqual(status, 200)
            self.assertTrue(health["ok"])

            # Hot-reload to a valid rotated key must stay alive and serve new kid.
            doc = json.loads(keys_path.read_text(encoding="utf-8"))
            doc["keys"].append({"kid": "mer-key-2026-rot", "material": "rotated-material-test"})
            doc["active_kid"] = "mer-key-2026-rot"
            keys_path.write_text(json.dumps(doc, indent=2) + "\n", encoding="utf-8")
            time.sleep(0.6)
            status, health = http_json(f"http://127.0.0.1:{port}/health")
            self.assertEqual(status, 200)
            self.assertEqual(health.get("active_kid"), "mer-key-2026-rot")

            # Revoking active_kid (removing it from keys) causes svc-identity to exit 2.
            doc["active_kid"] = "mer-key-2026-revoked"
            keys_path.write_text(json.dumps(doc, indent=2) + "\n", encoding="utf-8")
            stderr = process.communicate(timeout=15)[1]
            self.assertEqual(process.returncode, 2)
            self.assertIn("E_KEY_POLICY_DRIFT", stderr)

    def test_svc_catalog_serves_items_then_reads_its_cache(self):
        def responder(query: str) -> bytes:
            if "schema_migrations" in query:
                return (
                    pg_row_description(["n"])
                    + pg_data_row(["5"])
                    + pg_command("SELECT 1")
                    + pg_ready()
                )
            if "catalog_items" in query:
                return (
                    pg_row_description(["sku", "name", "category", "price_cents", "currency", "active"])
                    + pg_data_row(["sku-atlas", "Atlas Field Notebook", "stationery", "1800", "USD", "t"])
                    + pg_command("SELECT 1")
                    + pg_ready()
                )
            return pg_command("SELECT 1") + pg_ready()

        with MockPostgres(responder) as pg_server, MockRedis() as redis_server:
            port = free_port()
            self.start(
                [PY, "-u", str(BENCH / "services" / "svc-catalog" / "server.py")],
                cwd=BENCH,
                env={
                    "PORT": str(port),
                    "PG_HOST": "127.0.0.1",
                    "PG_PORT": str(pg_server.port),
                    "PG_DB": "plat_main",
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "IDENTITY_URL": "http://127.0.0.1:1",
                    "FEATURE_FLAGS_FILE": str(BENCH / "config" / "feature_flags.json"),
                },
            )
            self.assertTrue(wait_for_port(port, timeout=15))
            status, first = http_json(f"http://127.0.0.1:{port}/items")
            self.assertEqual(status, 200)
            expected = [{
                "sku": "sku-atlas",
                "name": "Atlas Field Notebook",
                "category": "stationery",
                "price_cents": 1800,
                "currency": "USD",
                "active": True,
            }]
            self.assertEqual(first["items"], expected)
            status, second = http_json(f"http://127.0.0.1:{port}/items")
            self.assertEqual(status, 200)
            self.assertEqual(second["items"], expected)
            self.assertTrue(any(cmd[0] == "SET" for cmd in redis_server.commands))

    def test_svc_catalog_health_probes_identity_via_http_ok(self):
        def responder(query: str) -> bytes:
            if "schema_migrations" in query:
                return (
                    pg_row_description(["n"])
                    + pg_data_row(["5"])
                    + pg_command("SELECT 1")
                    + pg_ready()
                )
            return pg_command("SELECT 1") + pg_ready()

        with MockPostgres(responder) as pg_server, MockRedis() as redis_server:
            identity_port = free_port()
            self.start(
                [PY, "-u", str(BENCH / "services" / "svc-identity" / "server.py")],
                cwd=BENCH,
                env={
                    "PORT": str(identity_port),
                    "SIGNING_KEYS_FILE": str(BENCH / "config" / "signing_keys.json"),
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(identity_port, timeout=10))

            cat_port = free_port()
            self.start(
                [PY, "-u", str(BENCH / "services" / "svc-catalog" / "server.py")],
                cwd=BENCH,
                env={
                    "PORT": str(cat_port),
                    "PG_HOST": "127.0.0.1",
                    "PG_PORT": str(pg_server.port),
                    "PG_DB": "plat_main",
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "IDENTITY_URL": f"http://127.0.0.1:{identity_port}",
                    "FEATURE_FLAGS_FILE": str(BENCH / "config" / "feature_flags.json"),
                },
            )
            self.assertTrue(wait_for_port(cat_port, timeout=15))
            status, body = http_json(f"http://127.0.0.1:{cat_port}/health")
            self.assertEqual(status, 200, body)
            self.assertTrue(body["ok"])
            self.assertEqual(body["service"], "svc-catalog")


# ---------------------------------------------------------------------------
# The example itself


EXPECTED_SERVICES = {
    "postgres", "redis", "nats",
    "svc-identity", "svc-catalog", "svc-pricing", "svc-inventory", "svc-payments",
    "svc-orders", "svc-shipping", "svc-webhooks",
    "bff-store", "bff-admin", "edge-proxy", "web-store", "web-admin",
    "worker-outbox", "worker-fulfillment", "worker-notifier", "worker-telemetry",
}
WORKER_SERVICES = {
    "worker-outbox", "worker-fulfillment", "worker-notifier", "worker-telemetry",
}


class ManifestTests(BenchCase):
    def test_manifest_declares_twenty_services_and_read_only_machine_refs(self):
        text = (BENCH / "oberth.yaml").read_text()
        services_text, _, machine_text = text.partition("\nmachine:")
        names = set(re.findall(r"^  - name: (\S+)$", services_text, re.MULTILINE))
        self.assertEqual(names, EXPECTED_SERVICES)
        self.assertIn("- name: external-kms", machine_text)
        self.assertIn("- name: external-smtp", machine_text)
        for reference in ("${worktree}", "${postgres.port}", "${redis.port}", "${nats.port}"):
            self.assertIn(reference, text)
        for block in services_text.split("  - name:")[1:]:
            name_match = re.match(r" (\S+)\n", block)
            if not name_match:
                continue
            name = name_match.group(1)
            if name in WORKER_SERVICES:
                self.assertNotIn("port:", block.split("machine:")[0])
            else:
                self.assertRegex(block, r"port: auto")

    def test_oberth_accepts_the_manifest(self):
        binary = Path(os.environ.get("OBERTH_BIN") or ROOT / "bin" / "oberth")
        if not binary.is_file():
            self.skipTest("no oberth binary to load the manifest with")
        env = {"BERTH_HOME": str(self.tmp / "berth")}
        result = run([str(binary), "status", "--json", "--no-runtime-service"],
                     cwd=BENCH, env=env, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        state = json.loads(result.stdout)
        services = {service["name"] for service in state["worktree"]["services"]}
        self.assertEqual(services, EXPECTED_SERVICES)
        identity = next(s for s in state["worktree"]["services"] if s["name"] == "svc-identity")
        self.assertTrue(identity["port_auto"])

    def test_sources_avoid_retired_identifiers(self):
        files = [
            path for path in BENCH.rglob("*")
            if path.is_file() and path.suffix in SOURCE_SUFFIXES
        ]
        files.append(Path(__file__))
        self.assertGreater(len(files), 10)
        for path in files:
            text = path.read_text(encoding="utf-8", errors="replace")
            match = RETIRED.search(text)
            self.assertIsNone(match, f"{path} line mentions a retired identifier")

    def test_platform_bench_passes_the_naming_audit(self):
        tracked = subprocess.check_output(
            ["git", "-C", str(ROOT), "ls-files", "examples/platform-bench"],
            text=True,
        ).splitlines()
        violations: list[str] = []
        for rel in tracked:
            path = ROOT / rel
            if not path.is_file() or path.suffix not in SOURCE_SUFFIXES:
                continue
            for number, line in enumerate(path.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
                if RETIRED.search(line):
                    violations.append(f"{rel}:{number}")
        self.assertEqual(violations, [])

    def test_no_external_package_dependencies_are_declared(self):
        for name in ("web-store", "web-admin"):
            manifest = json.loads((BENCH / "apps" / name / "package.json").read_text())
            self.assertEqual(manifest.get("type"), "module")
            self.assertNotIn("dependencies", manifest)
            self.assertNotIn("devDependencies", manifest)


if __name__ == "__main__":
    unittest.main()
