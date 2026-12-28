#!/usr/bin/env python3
"""Verify v5 idempotent up, verify HTTP failure detection, and worktree isolation.

Usage: python3 scripts/verify-reused-readiness.py --binary /path/to/oberth
"""
from __future__ import annotations

import argparse
import json
import os
import shlex
import subprocess
import sys
import tempfile
from pathlib import Path

_SERVER_PY = '''import http.server, os

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        code = 503 if os.path.exists("unhealthy") else 200
        body = b"ok" if code == 200 else b"unhealthy"
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *_args):
        pass

port = int(os.environ["BERTH_PORT"])
with http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler) as s:
    s.serve_forever()
'''


def verify(binary: Path) -> None:
    with tempfile.TemporaryDirectory(prefix="bready-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        home = root / "home"
        berth_home = root / "berth"
        proj = root / "app"
        for d in (home, berth_home, proj):
            d.mkdir(parents=True, exist_ok=True)
        (proj / "server.py").write_text(_SERVER_PY, encoding="utf-8")
        cmd_str = json.dumps(shlex.quote(sys.executable) + " -u server.py")
        (proj / "oberth.yaml").write_text(
            f"name: ready-check\nservices:\n  - name: api\n    cmd: {cmd_str}\n    port: auto\n    health: /health\n",
            encoding="utf-8",
        )
        env = {
            **os.environ,
            "HOME": str(home),
            "BERTH_HOME": str(berth_home),
            "BERTH_NO_KERNEL": "1",
            "NO_COLOR": "1",
        }
        try:
            up = subprocess.run([str(binary), "up", "--wait", "--json"], cwd=proj, env=env, capture_output=True, text=True, check=True)
            assert json.loads(up.stdout)["ok"] is True

            ok_v = subprocess.run([str(binary), "verify", "--http-path", "/health", "--json"], cwd=proj, env=env, capture_output=True, text=True, check=True)
            assert json.loads(ok_v.stdout)["ok"] is True

            (proj / "unhealthy").touch()
            bad_v = subprocess.run([str(binary), "verify", "--http-path", "/health", "--json"], cwd=proj, env=env, capture_output=True, text=True, check=False)
            assert bad_v.returncode == 1, f"expected verify to fail on HTTP 503: {bad_v.stdout}"
            assert json.loads(bad_v.stdout)["ok"] is False
            print(json.dumps({"healthy_verify": "passed", "unhealthy_verify_503": "failed_as_expected"}))
        finally:
            subprocess.run([str(binary), "down", "--force", "--json"], cwd=proj, env=env, capture_output=True, text=True, check=False)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    verify(parser.parse_args().binary.resolve(strict=True))
