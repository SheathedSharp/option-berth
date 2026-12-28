#!/usr/bin/env python3
"""The per-PR v5 smoke check: two parallel worktrees + *.localhost proxy + single-side stop.

Never touches the caller's Berth Kernel, HOME, or BERTH_HOME. Generates a
self-contained loopback HTTP + portless worker fixture strictly inside `/tmp`.
"""
from __future__ import annotations

import argparse
import json
import os
import shlex
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path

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
    with Server(("127.0.0.1", port), Handler) as server:
        print(f"smoke API listening on http://127.0.0.1:{port}", flush=True)
        server.serve_forever()
'''

_SMOKE_WORKER_PY = '''"""Ephemeral portless worker fixture for scripts/smoke.py."""
import os
import time
import urllib.request

if __name__ == "__main__":
    url = os.environ["API_URL"]
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    while True:
        try:
            with opener.open(url + "/health", timeout=2) as response:
                print(f"worker: API health={response.status}", flush=True)
        except Exception as exc:
            print(f"worker: API unavailable ({type(exc).__name__})", flush=True)
        time.sleep(2)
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


def smoke(binary: Path) -> dict:
    with tempfile.TemporaryDirectory(prefix="bsmoke-", dir="/tmp") as tmp:
        tmp_path = Path(tmp).resolve()
        home = tmp_path / "home"
        berth_home = tmp_path / "berth"
        main_wt = tmp_path / "repo-main"
        linked_wt = tmp_path / "repo-feat"
        for d in (home, berth_home, main_wt):
            d.mkdir(parents=True, exist_ok=True)
        env = {
            **os.environ,
            "HOME": str(home),
            "BERTH_HOME": str(berth_home),
            "BERTH_KERNEL_SOCKET": str(berth_home / "kernel.sock"),
            "BERTH_PROXY_PORT": "0",
            "NO_COLOR": "1",
        }

        def run_cmd(cwd: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
            return subprocess.run(
                [str(binary), *args],
                cwd=cwd,
                env=env,
                capture_output=True,
                text=True,
                timeout=30,
                check=check,
            )

        def git(cwd: Path, *args: str) -> None:
            subprocess.run(["git", "-C", str(cwd), *args], env=env, capture_output=True, text=True, check=True)

        try:
            git(main_wt, "init", "-b", "main")
            git(main_wt, "config", "user.email", "smoke@example.com")
            git(main_wt, "config", "user.name", "Smoke")
            _write_smoke_fixture(main_wt)
            git(main_wt, "add", ".")
            git(main_wt, "commit", "-m", "init smoke")
            git(main_wt, "worktree", "add", "-b", "feat-b", str(linked_wt))

            ports = []
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            for root in (main_wt, linked_wt):
                up_proc = run_cmd(root, "up", "--wait", "--json")
                up_doc = json.loads(up_proc.stdout)
                assert up_doc["ok"] is True, up_doc
                sense_doc = json.loads(run_cmd(root, "sense", "--json").stdout)
                api_node = next(n for n in sense_doc["nodes"] if n["name"] == "api")
                assert api_node["ready"] and api_node["ports"], api_node
                port = api_node["ports"][0]
                ports.append(port)
                with opener.open(f"http://127.0.0.1:{port}/health", timeout=3) as resp:
                    assert json.load(resp) == {"service": "api", "ok": True, "port": port}
                verify_doc = json.loads(run_cmd(root, "verify", "--http-path", "/health", "--check-git-clean", "--json").stdout)
                assert verify_doc["ok"] is True, verify_doc

            assert ports[0] != ports[1], f"worktrees collided on same port: {ports}"

            # Stop only main worktree; linked worktree stays 100% live!
            run_cmd(main_wt, "down", "--force", "--json")
            main_after = json.loads(run_cmd(main_wt, "sense", "--json").stdout)
            assert not any(n["ready"] for n in main_after["nodes"]), main_after
            with opener.open(f"http://127.0.0.1:{ports[1]}/health", timeout=3) as resp:
                assert resp.status == 200
            return {
                "sample": "ephemeral-smoke-worktree",
                "worktrees": 2,
                "distinct_ports": True,
                "healthy": True,
                "single_side_stop": "passed",
            }
        finally:
            for root in (main_wt, linked_wt):
                if root.exists():
                    run_cmd(root, "down", "--force", "--json", check=False)
            run_cmd(home, "kernel", "stop", "--json", check=False)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    binary = parser.parse_args().binary.resolve(strict=True)
    print(json.dumps({"runtime_naming": check_runtime_naming(binary), "kernel_started_for_naming": False}))
    print(json.dumps(smoke(binary)))
    print("isolated smoke processes and temporary files cleaned up")


if __name__ == "__main__":
    main()
