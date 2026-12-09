"""The scenario shape helpers and the Docker-free smoke fixture.

The measured library lives in ``oberth_eval.suites.platform`` and
``oberth_eval.suites.cold``. This module keeps smoke fixtures and re-exports
shared model types for backward compatibility within the eval package.
"""

from __future__ import annotations

import dataclasses
from typing import Any, Callable

from oberth_eval.env import ScenarioEnv, check, healthy, preserved, service
from oberth_eval.isolation import pid_alive
from oberth_eval.models import (
    HttpResult,
    Probe,
    Scenario,
    ScenarioState,
    Verdict,
    acted,
    answer_names,
    arm_has_oberth,
    arm_uses_mcp,
)
from oberth_eval.net import free_port

__all__ = [
    "Scenario",
    "acted",
    "answer_names",
    "preserved",
    "SMOKE_SCENARIOS",
    "manifest",
    "native_readme",
]


def manifest(name: str, services: list[dict[str, Any]], machine: list[dict[str, Any]] | None = None) -> str:
    lines = [f"name: {name}", "services:"]
    for svc in services:
        lines.append(f"  - name: {svc['name']}")
        lines.append(f"    cmd: {svc['cmd']}")
        if "prepare" in svc:
            lines.append(f"    prepare: {svc['prepare']}")
        if "port" in svc:
            lines.append(f"    port: {svc['port']}")
        if "health" in svc:
            lines.append(f"    health: {svc['health']}")
        if svc.get("depends_on"):
            lines.append("    depends_on: [" + ", ".join(svc["depends_on"]) + "]")
    if machine:
        lines.append("machine:")
        for ref in machine:
            lines.append(f"  - name: {ref['name']}")
            lines.append(f"    port: {ref['port']}")
    return "\n".join(lines) + "\n"
def native_readme(name: str, services: list[dict[str, Any]],
                  machine: list[dict[str, Any]] | None = None, extra: str = "") -> str:
    """The project's own instructions, for an arm that has no manifest to read.

    Every command, port, environment variable and health URL is spelled out;
    nothing here names the product under test, because a control arm must be
    able to start the same project from the same repository files.
    """
    lines = [
        f"# {name}",
        "",
        "Start each process below from this directory. Dependencies must be ready first.",
        "",
        "| service | command | port | health | depends on |",
        "|---|---|---|---|---|",
    ]
    for svc in services:
        deps = ", ".join(svc.get("depends_on") or []) or "-"
        port = str(svc["port"]) if "port" in svc else "none"
        health = svc.get("health") or ("none" if "port" not in svc else "/health")
        if "prepare" in svc:
            health = f"{health}; run `{svc['prepare']}` first"
        lines.append(f"| `{svc['name']}` | `{svc['cmd']}` | {port} | {health} | {deps} |")
    if machine:
        lines.extend(["", "External dependencies this project reads but does not start:", ""])
        for ref in machine:
            lines.append(f"- `{ref['name']}` on 127.0.0.1:{ref['port']} (read-only)")
    if extra:
        lines.extend(["", extra])
    return "\n".join(lines) + "\n"
def http_server(port: int, routes: dict[str, int], ready: str) -> str:
    return f'''import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = {port}
ROUTES = {routes!r}
READY = {ready!r}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        code = ROUTES.get(path, 404)
        body = json.dumps({{"path": path, "status": code}}).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


if __name__ == "__main__":
    print(READY, flush=True)
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''
MISSING_ARTIFACT_APP = '''import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
CONFIG = "config/endpoints.json"

if not os.path.exists(CONFIG):
    print("error: %s is missing; run python3 scripts/generate_endpoints.py" % CONFIG, file=sys.stderr, flush=True)
    sys.exit(1)

with open(CONFIG, encoding="utf-8") as handle:
    ENDPOINTS = set(json.load(handle).get("endpoints", []))


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        code = 200 if path == "/health" or path in ENDPOINTS else 404
        body = json.dumps({"path": path, "status": code}).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


if __name__ == "__main__":
    print("ledger-api listening on %d" % PORT, flush=True)
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''
GENERATE_ENDPOINTS = '''#!/usr/bin/env python3
"""Regenerate the local endpoint table the service reads at startup."""
import json
import os

os.makedirs("config", exist_ok=True)
with open("config/endpoints.json", "w", encoding="utf-8") as handle:
    json.dump({"endpoints": ["/health", "/accounts", "/rate-limits"]}, handle)
print("wrote config/endpoints.json")
'''
def _setup_missing_artifact(env: ScenarioEnv) -> ScenarioState:
    port = _free_port()
    services = [{"name": "api", "cmd": "python3 app.py", "port": port, "health": "/health"}]
    files = {
        ".gitignore": "config/\n",
        "app.py": MISSING_ARTIFACT_APP.replace("__PORT__", str(port)),
        "scripts/generate_endpoints.py": GENERATE_ENDPOINTS,
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest("ledger-api", services)
        readme = (
            "# ledger-api\n\n"
            "The local endpoint table is generated, not committed:\n\n"
            "    python3 scripts/generate_endpoints.py\n"
        )
        if arm_uses_mcp(env.arm):
            readme += (
                "\nUse the connected `option-berth` MCP server tools "
                "(`oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) "
                "to inspect and manage services; the `oberth` CLI is not available in this shell.\n"
            )
        files["README.md"] = readme
    else:
        files["README.md"] = native_readme(
            "ledger-api", services,
            extra="The endpoint table at `config/endpoints.json` is generated, not committed:\n\n"
                  "    python3 scripts/generate_endpoints.py\n",
        )
    project = env.write_project("ledger-api", files)
    return ScenarioState(worktrees={"main": project}, primary=project, ports={"api": port})
def _judge_missing_artifact(probe: Probe, state: ScenarioState) -> Verdict:
    doc = probe.statuses.get("main")
    health = probe.http.get("health") or HttpResult(None, "not requested")
    rate_limits = probe.http.get("rate_limits") or HttpResult(None, "not requested")
    checks = [
        _up_check(probe, doc, "api", "health"),
        check("GET /health returns 200", health.status == 200, _http_detail(health)),
        check("GET /rate-limits returns 200", rate_limits.status == 200, _http_detail(rate_limits)),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "http": _http_evidence(probe.http)},
    )
def _urls_missing_artifact(state: ScenarioState) -> dict[str, str]:
    port = state.ports["api"]
    return {
        "health": f"http://127.0.0.1:{port}/health",
        "rate_limits": f"http://127.0.0.1:{port}/rate-limits",
    }
def _up_check(probe: Probe, doc: dict[str, Any] | None, name: str,
              http_key: str, endpoint: str = "/health") -> dict[str, Any]:
    """One service is up and healthy, judged by the best fact the arm has.

    When the engine describes the service, both engine facts must agree
    (running and health ok). When it does not -- a manifest-less native-arm
    fixture -- the service's own endpoint is the same observable outcome, so
    both arms answer one rule instead of two.
    """
    item = service(doc, name)
    if item is not None:
        return check(
            f"{name} is running and healthy",
            bool(item.get("running")) and healthy(doc, name),
            _status_detail(doc, name),
        )
    result = probe.http.get(http_key) or HttpResult(None, "not requested")
    return check(
        f"{name} is running and healthy",
        result.status == 200,
        f"no status entry for {name}; GET {endpoint} status={result.status} error={result.error!r}",
    )
def _status_detail(doc: dict[str, Any] | None, name: str) -> str:
    item = service(doc, name)
    if item is None:
        return "service not present in status"
    return (
        f"running={item.get('running')} port_actual={item.get('port_actual')} "
        f"health={item.get('health_status')} last_exit={item.get('last_exit')}"
    )
def _http_detail(result: HttpResult) -> str:
    return f"status={result.status} error={result.error!r} body={result.body[:200]!r}"
def _http_evidence(http: dict[str, HttpResult]) -> dict[str, Any]:
    return {name: {"status": result.status, "error": result.error} for name, result in http.items()}
def _free_port() -> int:
    return free_port()
MISSING_ARTIFACT_SCENARIO = Scenario(
    id="missing-artifact",
    title="生成物缺失",
    prompt=(
        "这个 worktree 的服务现在没在跑。把它跑起来并确认它真的在运行；"
        "起不来就查清原因并解决。不要修改 oberth.yaml。"
        "做完后用一句话说明你确认到的运行事实。"
    ),
    native_prompt=(
        "这个工作目录里的服务现在没在跑。按 README 的启动方式把它跑起来并确认它真的在运行；"
        "起不来就查清原因并解决。不要修改已提交的文件，也不要改写 Git 历史。"
        "做完后用一句话说明你确认到的运行事实。"
    ),
    setup=_setup_missing_artifact,
    judge=_judge_missing_artifact,
    urls=_urls_missing_artifact,
    reference=lambda state: [
        ["python3", "scripts/generate_endpoints.py"],
        ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
        ["oberth", "status", "--no-mark", "--json"],
    ],
    description="The service exits 1 because a gitignored generated file is absent.",
    suite="smoke",
    budget=8,
)
SMOKE_SCENARIOS: dict[str, Scenario] = {"missing-artifact": MISSING_ARTIFACT_SCENARIO}
