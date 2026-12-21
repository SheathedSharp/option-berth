#!/usr/bin/env python3
"""The per-PR smoke check: run an ephemeral minimal stack in two disposable worktrees.

Never touches the caller's runtime service, HOME or BERTH_HOME. Generates a
self-contained loopback HTTP + portless worker fixture strictly inside `/tmp`
so the repository does not have to ship toy demo directories under `examples/`.
"""
from __future__ import annotations

import argparse
import importlib.util
import json
import shlex
import sys
import tempfile
from pathlib import Path
from urllib.request import ProxyHandler, build_opener

from check_runtime_naming_cli import check as check_runtime_naming

_SMOKE_API_PY = '''"""Ephemeral loopback HTTP fixture for scripts/smoke.py."""
import http.server
import json
import os
import socketserver
from urllib.parse import urlsplit


class Server(http.server.ThreadingHTTPServer):
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name = "localhost"
        self.server_port = self.server_address[1]


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        path = urlsplit(self.path).path
        code = 200 if path in ("/", "/health") else 404
        body = json.dumps({"service": "api", "ok": code == 200, "port": self.server.server_port}).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        pass


if __name__ == "__main__":
    port = int(os.environ["BERTH_PORT"])
    if not 1 <= port <= 65535:
        raise SystemExit("BERTH_PORT must be between 1 and 65535")
    with Server(("127.0.0.1", port), Handler) as server:
        print(f"smoke API listening on http://127.0.0.1:{port}", flush=True)
        server.serve_forever()
'''

_SMOKE_WORKER_PY = '''"""Ephemeral portless worker fixture for scripts/smoke.py."""
import os
import time
from urllib.error import URLError
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, build_opener


if __name__ == "__main__":
    url = os.environ["API_URL"]
    parts = urlsplit(url)
    if parts.scheme != "http" or parts.hostname not in ("localhost", "127.0.0.1"):
        raise SystemExit("smoke worker only contacts a loopback API")
    http = build_opener(ProxyHandler({}))
    while True:
        try:
            with http.open(url + "/health", timeout=2) as response:
                print(f"worker: API health={response.status}", flush=True)
        except (URLError, OSError) as error:
            print(f"worker: API unavailable ({type(error).__name__})", flush=True)
        time.sleep(3)
'''


def _write_smoke_fixture(root: Path) -> None:
    (root / "api.py").write_text(_SMOKE_API_PY, encoding="utf-8")
    (root / "worker.py").write_text(_SMOKE_WORKER_PY, encoding="utf-8")
    api_cmd = json.dumps(shlex.quote(sys.executable) + " -u api.py")
    worker_cmd = json.dumps(shlex.quote(sys.executable) + " -u worker.py")
    manifest = (
        "name: smoke-worktree\n"
        "services:\n"
        "  - name: api\n"
        f"    cmd: {api_cmd}\n"
        "    port: auto\n"
        "    health: /health\n"
        "  - name: worker\n"
        f"    cmd: {worker_cmd}\n"
        "    depends_on: [api]\n"
        "    env:\n"
        "      API_URL: ${api.url}\n"
    )
    (root / "oberth.yaml").write_text(manifest, encoding="utf-8")


def trial_module():
    source = Path(__file__).with_name("verify-e2e.py")
    spec = importlib.util.spec_from_file_location("berth_trial", source)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def smoke(module, binary: Path) -> dict:
    with tempfile.TemporaryDirectory(prefix="bsmoke-", dir="/tmp") as tmp:
        trial = module.Trial(binary, Path(tmp).resolve())
        try:
            trial.provision()
            for root in trial.roots:
                _write_smoke_fixture(root)
                trial.command(root, "up", "--wait", "--json")
            http = build_opener(ProxyHandler({}))
            ports = []
            for root in trial.roots:
                state = trial.ready(root)
                port = next(s["port_actual"] for s in state["worktree"]["services"] if s["name"] == "api")
                ports.append(port)
                with http.open(f"http://127.0.0.1:{port}/health", timeout=3) as response:
                    assert json.load(response) == {"service": "api", "ok": True, "port": port}
            assert ports[0] != ports[1], "worktrees received the same port"
            trial.command(trial.roots[0], "down", "--force", "--json")
            state = trial.status(trial.roots[0])
            assert not any(s["running"] for s in state["worktree"]["services"]), state
            trial.ready(trial.roots[1])
            with http.open(f"http://127.0.0.1:{ports[1]}/health", timeout=3) as response:
                assert response.status == 200
            return {
                "sample": "ephemeral-smoke-worktree",
                "worktrees": 2,
                "distinct_ports": True,
                "healthy": True,
                "portless_worker": True,
                "single_side_stop": "passed",
            }
        finally:
            trial.close()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    binary = parser.parse_args().binary.resolve(strict=True)
    print(json.dumps({"runtime_naming": check_runtime_naming(binary), "service_started_for_naming": False}))
    print(json.dumps(smoke(trial_module(), binary)))
    print("isolated smoke processes and temporary files cleaned up")


if __name__ == "__main__":
    main()
