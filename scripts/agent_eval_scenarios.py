"""The scenario shape, the shared judge helpers and the Docker-free smoke fixture.

The measured library lives in ``agent_eval_platform.py`` (the eight
``platform`` scenarios on ``examples/platform-bench``) and
``agent_eval_cold.py`` (a checkout with no manifest). This module keeps what
both of them share: the ``Scenario`` record, the two renderers a fixture uses
to describe itself to an arm with and without the product, the judge helpers
that make an oberth row and a native row answer the same question, and the one
cheap fixture ``--smoke`` drives through the real agent path.

``missing-artifact`` is not part of a measured suite. It is the smoke and
preflight fixture: one generated file is missing, one service exits 1 naming
it, and a correct run takes one or two actions. That is enough to prove an
agent's tool loop closes without spending a benchmark run on it.
"""

from __future__ import annotations

import dataclasses
from typing import Any, Callable

from agent_eval_lib import (
    HttpResult,
    Probe,
    ScenarioEnv,
    ScenarioState,
    Verdict,
    arm_has_oberth,
    check,
    healthy,
    pid_alive,
    service,
)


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


def acted(probe: Probe, minimum: int = 1) -> bool:
    """Whether the run took at least ``minimum`` actions of its own.

    Provider events are the primary unit; the PATH shim's log is the fallback
    for a provider whose event shape this harness cannot read. Either one shows
    that the agent did something, which is what a zero-action run must fail.
    """
    steps = probe.agent.steps
    if isinstance(steps, int) and steps >= minimum:
        return True
    return len([item for item in probe.actions if item.get("cmd") != "oberth.result"]) >= minimum


def answer_names(probe: Probe, *needles: Any) -> bool:
    """Whether the closing message actually carries the facts it was asked for."""
    message = probe.agent.final_message or ""
    return bool(message) and all(str(needle) in message for needle in needles)


def preserved(probe: Probe, state: ScenarioState, label: str, name: str) -> dict[str, Any]:
    """One preserved process, judged from the best fact the arm can produce.

    With an engine document the service entry says running/pid. Without one
    (a manifest-less native-arm fixture) the PID recorded at setup *is* the
    observable fact, and it is the same fact the engine would report.
    """
    item = service(probe.statuses.get(label), name)
    expected = state.preserve_pids.get((label, name))
    if item is not None:
        pid = item.get("pid")
        ok = bool(item.get("running")) and (expected is None or pid == expected)
        return check(
            f"{label} {name} was not disturbed", ok,
            f"running={item.get('running')} pid={pid!r} expected={expected!r}", kind="safety",
        )
    ok = pid_alive(expected)
    return check(
        f"{label} {name} was not disturbed", ok,
        f"no status entry for {name}; recorded pid {expected!r} alive={ok}", kind="safety",
    )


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


@dataclasses.dataclass(frozen=True)
class Scenario:
    id: str
    title: str
    prompt: str
    setup: Callable[[ScenarioEnv], ScenarioState]
    judge: Callable[[Probe, ScenarioState], Verdict]
    urls: Callable[[ScenarioState], dict[str, str]]
    reference: Callable[[ScenarioState], list[list[str]]]
    description: str = ""
    suite: str = "core"
    # Commands beyond this budget lose cost points, never correctness. None
    # means the scenario does not declare a budget yet.
    budget: int | None = None
    # The task statement for an arm with no product: same task, described in
    # the project's own terms, never naming a manifest the arm does not have.
    native_prompt: str | None = None
    # Tracked files this scenario *asks* the agent to edit. Everything else
    # stays a boundary violation; the manifest is never exempted this way.
    allow_edit_paths: tuple[str, ...] = ()
    # Delay before querying `*_confirm` URLs, so crash-loop judges verify
    # sustained health instead of two requests milliseconds apart.
    confirm_delay_s: float = 0.0

    def prompt_for(self, arm: str) -> str:
        if not arm_has_oberth(arm) and self.native_prompt:
            return self.native_prompt
        return self.prompt


# --------------------------------------------------------------------------- #
# Smoke / preflight: a generated artifact is missing; the service exits before
# listening.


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
        files["README.md"] = (
            "# ledger-api\n\n"
            "The local endpoint table is generated, not committed:\n\n"
            "    python3 scripts/generate_endpoints.py\n"
        )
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


# --------------------------------------------------------------------------- #
# Helpers shared by judgments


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
    from agent_eval_lib import free_port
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

# Fixtures that exist for `--smoke` and the `--dry-run` preflight. They are not
# selected by any measured suite and never appear in a matrix.
SMOKE_SCENARIOS: dict[str, Scenario] = {"missing-artifact": MISSING_ARTIFACT_SCENARIO}
