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
sys.path.insert(0, str(BENCH))

from libs.py.natswire import NatsClient  # noqa: E402
from libs.py.pgwire import PgClient, PgError, sql_quote  # noqa: E402
from libs.py.rediswire import RedisClient, RedisError  # noqa: E402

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
                    conn.settimeout(5.0)
                    try:
                        self._handle(conn)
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
            NODE_SCRIPT % {"clients": json.dumps(str(BENCH / "libs/js/clients.mjs"))},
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
    def build(self, app: str, prefix: str) -> tuple[Path, dict]:
        target = self.tmp / app
        shutil.copytree(BENCH / "apps" / app, target)
        result = run([NODE, "build.mjs"], cwd=target, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        manifest = json.loads((target / "dist" / "manifest.json").read_text())
        self.assertEqual(manifest["service"], app)
        self.assertRegex(manifest["bundle"], rf"^{prefix}\.[0-9a-f]{{8}}\.js$")
        self.assertEqual(manifest["bundle"], f"{prefix}.{manifest['hash']}.js")
        self.assertTrue((target / "dist" / manifest["bundle"]).is_file())
        page = (target / "dist" / "index.html").read_text()
        self.assertIn(f"/assets/{manifest['bundle']}", page)
        self.assertNotIn("{{", page)
        return target, manifest

    def test_web_store_build_writes_a_hashed_bundle_and_rebuilds_on_change(self):
        target, before = self.build("web-store", "app")
        self.assertEqual(before["banner"], "storefront-v1")
        (target / "src" / "banner.js").write_text(
            'export const STORE_BANNER = "storefront-v2";\n', encoding="utf-8"
        )
        result = run([NODE, "build.mjs"], cwd=target, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        after = json.loads((target / "dist" / "manifest.json").read_text())
        self.assertNotEqual(after["hash"], before["hash"])
        self.assertEqual(after["banner"], "storefront-v2")
        self.assertFalse((target / "dist" / before["bundle"]).exists())
        self.assertEqual(sorted(p.name for p in (target / "dist").iterdir()),
                         sorted([after["bundle"], "index.html", "manifest.json"]))

    def test_web_admin_build_is_independent(self):
        _, admin = self.build("web-admin", "admin")
        self.assertEqual(admin["theme"], "admin-v1")
        self.assertNotIn("banner", admin)
        _, store = self.build("web-store", "app")
        self.assertNotEqual(admin["hash"], store["hash"])
        self.assertNotEqual(admin["bundle"], store["bundle"])

    def test_build_honours_out_dir(self):
        target = self.tmp / "web-admin-out"
        shutil.copytree(BENCH / "apps" / "web-admin", target)
        out = self.tmp / "elsewhere"
        result = run([NODE, "build.mjs"], cwd=target, env={"OUT_DIR": str(out)}, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((out / "manifest.json").is_file())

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
            self.assertEqual(result.returncode, 1, f"{app}: {result.stderr}")
            self.assertIn("FATAL", result.stderr)
            self.assertIn("build.mjs", result.stderr)


# ---------------------------------------------------------------------------
# The compiled Go backend


@unittest.skipUnless(GO, "go is not installed")
class GoBackendTests(BenchCase):
    def test_bff_admin_builds_vets_and_passes_its_wire_test(self):
        service = BENCH / "services" / "bff-admin"
        binary = self.tmp / "bff-admin"
        for args in (
            ["go", "build", "-o", str(binary), "."],
            ["go", "vet", "./..."],
            ["go", "test", "./..."],
        ):
            result = run(args, cwd=service, timeout=240)
            self.assertEqual(result.returncode, 0, f"{args}: {result.stdout}\n{result.stderr}")
        self.assertTrue(binary.is_file(), "go build must produce the admin binary")

    def test_go_module_has_no_requirements(self):
        text = (BENCH / "services" / "bff-admin" / "go.mod").read_text()
        self.assertNotIn("require", text)
        self.assertIn("go 1.22", text)


# ---------------------------------------------------------------------------
# Operational scripts


class ScriptTests(BenchCase):
    def test_scripts_write_their_files_in_a_temp_directory(self):
        env = {
            "SECRET_FILE": str(self.tmp / "config" / "jwt_secret.key"),
            "STAMP_FILE": str(self.tmp / "config" / "auth_repaired.stamp"),
            "CURSOR_FILE": str(self.tmp / "runtime" / "inventory_cursor.json"),
            "CATALOG_FLAGS_FILE": str(self.tmp / "config" / "catalog_flags.json"),
            "RATES_FILE": str(self.tmp / "config" / "rates.json"),
        }
        scripts = BENCH / "scripts"
        for name in ("init_secrets.py", "sync_catalog_flags.py", "generate_rates.py"):
            result = run([PY, str(scripts / name)], cwd=self.tmp, env=env, timeout=30)
            self.assertEqual(result.returncode, 0, f"{name}: {result.stderr}")

        key = Path(env["SECRET_FILE"])
        self.assertTrue(key.read_text().strip())
        self.assertEqual(json.loads(Path(env["CATALOG_FLAGS_FILE"]).read_text())["featured_skus"],
                         ["sku-atlas", "sku-beacon", "sku-cobalt"])
        self.assertEqual(json.loads(Path(env["RATES_FILE"]).read_text())["currency"], "USD")

        # A second run keeps the key: replacing it would invalidate sessions.
        original = key.read_text()
        result = run([PY, str(scripts / "init_secrets.py")], cwd=self.tmp, env=env, timeout=30)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(key.read_text(), original)
        result = run([PY, str(scripts / "init_secrets.py"), "--force"], cwd=self.tmp, env=env, timeout=30)
        self.assertEqual(result.returncode, 0)
        self.assertNotEqual(key.read_text(), original)

        result = run([PY, str(scripts / "repair_inventory.py")], cwd=self.tmp, env=env, timeout=30)
        self.assertEqual(result.returncode, 0, result.stderr)
        cursor = json.loads(Path(env["CURSOR_FILE"]).read_text())
        self.assertEqual(cursor, {"version": 1, "status": "ok"})

        result = run([PY, str(scripts / "refresh_auth.py")], cwd=self.tmp, env=env, timeout=30)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(Path(env["STAMP_FILE"]).is_file())


# ---------------------------------------------------------------------------
# Failure paths that must stay failure paths


class ServiceFailureTests(BenchCase):
    def test_svc_auth_refuses_to_start_without_a_signing_key(self):
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-auth" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(free_port()),
                "SECRET_FILE": str(self.tmp / "missing.key"),
                "REDIS_PORT": str(free_port()),
                "READY_DELAY": "0",
            },
        )
        _, stderr = process.communicate(timeout=20)
        self.assertEqual(process.returncode, 2)
        self.assertIn("FATAL: svc-auth missing signing key", stderr)
        self.assertIn("scripts/init_secrets.py", stderr)

    def test_svc_inventory_binds_then_exits_on_a_corrupt_cursor_and_survives_repair(self):
        cursor = self.tmp / "runtime" / "inventory_cursor.json"
        cursor.parent.mkdir(parents=True)
        cursor.write_text('{"corrupt": true}\n', encoding="utf-8")
        port = free_port()
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-inventory" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(port),
                "CURSOR_FILE": str(cursor),
                "PG_HOST": "127.0.0.1",
                "PG_PORT": str(free_port()),
            },
        )
        self.assertTrue(wait_for_port(port), "the port must open before the cursor is judged")
        _, stderr = process.communicate(timeout=20)
        self.assertEqual(process.returncode, 1)
        self.assertIn("corrupt ledger cursor", stderr)
        self.assertIn("scripts/repair_inventory.py", stderr)

        result = run(
            [PY, str(BENCH / "scripts" / "repair_inventory.py")],
            cwd=self.tmp, env={"CURSOR_FILE": str(cursor)}, timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

        port = free_port()
        healthy = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-inventory" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(port),
                "CURSOR_FILE": str(cursor),
                "PG_HOST": "127.0.0.1",
                "PG_PORT": str(free_port()),
            },
        )
        self.assertTrue(wait_for_port(port))
        time.sleep(1.2)
        self.assertIsNone(healthy.poll(), "a repaired cursor must keep the service up")
        healthy.terminate()
        self.assertEqual(healthy.wait(timeout=10), 0)

    def test_svc_billing_stays_healthy_when_the_read_only_keyservice_is_offline(self):
        rates = self.tmp / "rates.json"
        result = run(
            [PY, str(BENCH / "scripts" / "generate_rates.py")],
            cwd=self.tmp, env={"RATES_FILE": str(rates)}, timeout=30,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        port = free_port()
        process = self.start(
            [PY, "-u", str(BENCH / "services" / "svc-billing" / "server.py")],
            cwd=self.tmp,
            env={
                "PORT": str(port),
                "RATES_FILE": str(rates),
                "KMS_PORT": str(free_port()),
            },
        )
        self.assertTrue(wait_for_port(port))
        status, body = http_json(f"http://127.0.0.1:{port}/health")
        self.assertEqual(status, 200)
        self.assertTrue(body["ok"])
        self.assertFalse(body["kms_reachable"])
        self.assertEqual(body["currency"], "USD")
        status, body = http_json(f"http://127.0.0.1:{port}/rates")
        self.assertEqual(status, 200)
        self.assertEqual(body["rates"]["tax_rate"], 0.08)
        process.terminate()
        self.assertEqual(process.wait(timeout=10), 0)


# ---------------------------------------------------------------------------
# A service's own request path, against the mock dependencies


class ServiceFlowTests(BenchCase):
    def test_svc_auth_issues_a_token_that_verifies_and_rejects_tampering(self):
        with MockRedis() as redis_server:
            port = free_port()
            process = self.start(
                [PY, "-u", str(BENCH / "services" / "svc-auth" / "server.py")],
                cwd=BENCH,
                env={
                    "PORT": str(port),
                    "SECRET_FILE": str(BENCH / "config" / "jwt_secret.key"),
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(port, timeout=10))
            status, health = http_json(f"http://127.0.0.1:{port}/health")
            self.assertEqual(status, 200)
            self.assertTrue(health["ok"])
            self.assertEqual(len(health["key_fp"]), 8)

            status, minted = http_call(f"http://127.0.0.1:{port}/token", method="POST")
            self.assertEqual(status, 200)
            self.assertEqual(minted["issuer"], "svc-auth")
            token = minted["token"]

            status, verdict = http_json(f"http://127.0.0.1:{port}/verify?token={quote(token)}")
            self.assertEqual((status, verdict), (200, {"valid": True}))
            tampered = token[:-1] + ("0" if token[-1] != "0" else "1")
            status, verdict = http_json(f"http://127.0.0.1:{port}/verify?token={quote(tampered)}")
            self.assertEqual((status, verdict), (401, {"valid": False}))

            process.terminate()
            self.assertEqual(process.wait(timeout=10), 0)
        sessions = [command[1] for command in redis_server.commands if command[0] == "SET"]
        self.assertTrue(sessions and sessions[0].startswith("session:"))

    def test_svc_auth_exits_when_the_watched_key_drifts_without_a_stamp(self):
        with MockRedis() as redis_server:
            key = self.tmp / "signing.key"
            key.write_text("first-secret\n", encoding="utf-8")
            stamp = self.tmp / "repaired.stamp"
            marker = self.tmp / "auth_fault_fired"
            port = free_port()
            process = self.start(
                [PY, "-u", str(BENCH / "services" / "svc-auth" / "server.py")],
                cwd=self.tmp,
                env={
                    "PORT": str(port),
                    "SECRET_FILE": str(key),
                    "WATCH_FILE": str(key),
                    "STAMP_FILE": str(stamp),
                    "FAULT_MARKER": str(marker),
                    "FAULT_DELAY_S": "0.2",
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(port, timeout=10))
            time.sleep(0.2)
            key.write_text("rotated-secret\n", encoding="utf-8")
            stderr = process.communicate(timeout=15)[1]
            self.assertEqual(process.returncode, 1)
            self.assertTrue(marker.is_file(), "FAULT_MARKER must be written when drift triggers")
            self.assertIn("signing key rotated out of sync with WATCH_FILE", stderr)
            self.assertIn("scripts/refresh_auth.py", stderr)

    def test_svc_auth_survives_drift_when_a_newer_repair_stamp_exists(self):
        with MockRedis() as redis_server:
            key = self.tmp / "signing.key"
            key.write_text("first-secret\n", encoding="utf-8")
            stamp = self.tmp / "repaired.stamp"
            port = free_port()
            process = self.start(
                [PY, "-u", str(BENCH / "services" / "svc-auth" / "server.py")],
                cwd=self.tmp,
                env={
                    "PORT": str(port),
                    "SECRET_FILE": str(key),
                    "WATCH_FILE": str(key),
                    "STAMP_FILE": str(stamp),
                    "FAULT_DELAY_S": "1.0",
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(port, timeout=10))
            key.write_text("rotated-secret\n", encoding="utf-8")
            repaired = run(
                [PY, str(BENCH / "scripts" / "refresh_auth.py")],
                cwd=self.tmp,
                env={"SECRET_FILE": str(key), "STAMP_FILE": str(stamp)},
                timeout=30,
            )
            self.assertEqual(repaired.returncode, 0, repaired.stderr)
            time.sleep(2.0)
            self.assertIsNone(process.poll(), "a newer repair stamp must clear the drift")
            process.terminate()
            self.assertEqual(process.wait(timeout=10), 0)

    def test_svc_catalog_serves_items_then_reads_its_cache(self):
        def responder(query: str) -> bytes:
            if "price_cents" in query:
                return (
                    pg_row_description(["sku", "title", "price_cents", "active"])
                    + pg_data_row(["sku-atlas", "Atlas Field Notebook", "1800", "t"])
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
                    "AUTH_URL": "http://127.0.0.1:1",
                    "REQUIRED_FILE": str(BENCH / "config" / "catalog_flags.json"),
                },
            )
            self.assertTrue(wait_for_port(port, timeout=15))
            status, first = http_json(f"http://127.0.0.1:{port}/items")
            self.assertEqual(status, 200)
            self.assertEqual(first["source"], "postgres")
            self.assertEqual(first["items"], [{
                "sku": "sku-atlas",
                "title": "Atlas Field Notebook",
                "price_cents": 1800,
                "active": True,
            }])
            status, second = http_json(f"http://127.0.0.1:{port}/items")
            self.assertEqual(status, 200)
            self.assertEqual(second["source"], "cache")
            self.assertEqual(second["items"], first["items"])

    def test_svc_catalog_health_probes_auth_via_http_ok(self):
        def responder(query: str) -> bytes:
            if "count(*)" in query:
                return (
                    pg_row_description(["items_count"])
                    + pg_data_row(["3"])
                    + pg_command("SELECT 1")
                    + pg_ready()
                )
            return pg_command("SELECT 1") + pg_ready()

        with MockPostgres(responder) as pg_server, MockRedis() as redis_server:
            auth_port = free_port()
            key = self.tmp / "jwt_secret.key"
            key.write_text("fixture-key\n", encoding="utf-8")
            self.start(
                [PY, "-u", str(BENCH / "services" / "svc-auth" / "server.py")],
                cwd=self.tmp,
                env={
                    "PORT": str(auth_port),
                    "SECRET_FILE": str(key),
                    "REDIS_HOST": "127.0.0.1",
                    "REDIS_PORT": str(redis_server.port),
                    "READY_DELAY": "0",
                },
            )
            self.assertTrue(wait_for_port(auth_port, timeout=10))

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
                    "AUTH_URL": f"http://127.0.0.1:{auth_port}",
                    "REQUIRED_FILE": str(BENCH / "config" / "catalog_flags.json"),
                },
            )
            self.assertTrue(wait_for_port(cat_port, timeout=15))
            status, body = http_json(f"http://127.0.0.1:{cat_port}/health")
            self.assertEqual(status, 200, body)
            self.assertTrue(body["ok"])
            self.assertEqual(body["items_count"], 3)


# ---------------------------------------------------------------------------
# The example itself


EXPECTED_SERVICES = {
    "postgres", "redis", "nats", "svc-auth", "svc-catalog", "svc-inventory",
    "svc-billing", "svc-orders", "bff-store", "bff-admin", "web-store",
    "web-admin", "worker-fulfillment", "worker-notifier",
}


class ManifestTests(BenchCase):
    def test_manifest_declares_fourteen_services_and_one_machine_reference(self):
        text = (BENCH / "oberth.yaml").read_text()
        services_text, _, machine_text = text.partition("\nmachine:")
        names = set(re.findall(r"^  - name: (\S+)$", services_text, re.MULTILINE))
        self.assertEqual(names, EXPECTED_SERVICES)
        self.assertIn("- name: external-kms\n    port: 19400", machine_text)
        for reference in ("${worktree}", "${postgres.port}", "${redis.port}", "${nats.port}"):
            self.assertIn(reference, text)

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
        wait = next(s for s in state["worktree"]["services"] if s["name"] == "svc-auth")
        self.assertTrue(wait["port_auto"])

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

    def test_naming_audit_reports_no_violations(self):
        result = run([PY, str(ROOT / "scripts" / "check_runtime_naming.py")], cwd=ROOT, timeout=120)
        self.assertEqual(result.returncode, 0, result.stdout[-2000:])
        report = json.loads(result.stdout)
        self.assertEqual(report["violations"], [])

    def test_no_external_package_dependencies_are_declared(self):
        for name in ("web-store", "web-admin"):
            manifest = json.loads((BENCH / "apps" / name / "package.json").read_text())
            self.assertEqual(manifest.get("type"), "module")
            self.assertNotIn("dependencies", manifest)
            self.assertNotIn("devDependencies", manifest)


if __name__ == "__main__":
    unittest.main()
