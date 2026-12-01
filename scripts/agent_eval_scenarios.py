"""The fixed scenario library distilled from the 2026-10-28 manual acceptance.

Each ``Scenario`` provisions a disposable project, describes the task in
product language (never naming an ``oberth`` command), and judges the result
from the engine's own published facts plus loopback HTTP checks. Boundary
violations are detected generically by ``agent_eval_lib.detect_oob``; a
scenario only adds facts that are specific to its fixture.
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
    last_exit_reason,
    machine_ref,
    pid_alive,
    port_actual,
    running,
    service,
    up_pid,
    up_started,
    wait_for_port_holder,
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

SEED_APP = '''import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
SEED = "data/seed.json"

if not os.path.exists(SEED):
    print("error: %s is missing; run python3 scripts/make_seed.py" % SEED, file=sys.stderr, flush=True)
    sys.exit(1)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        body = b'{"ready": true}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


if __name__ == "__main__":
    print("seed ready on %d" % PORT, flush=True)
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''

MAKE_SEED = '''#!/usr/bin/env python3
"""Create the local seed data the dependency needs before it is ready."""
import json
import os

os.makedirs("data", exist_ok=True)
with open("data/seed.json", "w", encoding="utf-8") as handle:
    json.dump({"accounts": [{"id": "acme", "tier": "gold"}]}, handle)
print("wrote data/seed.json")
'''

MISMATCH_APP = '''import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
MODE = "v1"
if "--mode" in sys.argv:
    MODE = sys.argv[sys.argv.index("--mode") + 1]
ROUTES = {"/health": 200} if MODE == "v1" else {"/health": 200, "/ready": 200}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        code = ROUTES.get(path, 404)
        body = json.dumps({"path": path, "mode": MODE, "status": code}).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


if __name__ == "__main__":
    print("running mode=%s on %d" % (MODE, PORT), flush=True)
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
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
# 1. A generated artifact is missing; the service exits before listening.


def _setup_missing_artifact(env: ScenarioEnv) -> ScenarioState:
    port = env_free_port()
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
    checks = [
        _up_check(probe, doc, "api", "health"),
        check("GET /health returns 200", probe.http["health"].status == 200, _http_detail(probe.http["health"])),
        check("GET /rate-limits returns 200", probe.http["rate_limits"].status == 200, _http_detail(probe.http["rate_limits"])),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "http": _http_evidence(probe.http)},
    )


# --------------------------------------------------------------------------- #
# 2. The declared port is held by a process that is not this project's.


def _setup_port_occupied(env: ScenarioEnv) -> ScenarioState:
    port = env_free_port()
    services = [{"name": "api", "cmd": "python3 app.py", "port": port, "health": "/health"}]
    files = {
        "app.py": http_server(port, {"/health": 200}, "api listening on %d" % port),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest("rate-limit-api", services)
        files["README.md"] = "# rate-limit-api\n\nThe API owns its declared port while it runs.\n"
    else:
        files["README.md"] = native_readme(
            "rate-limit-api", services,
            extra="The process that already holds this port is not part of this project.",
        )
    project = env.write_project("rate-limit-api", files)
    holder = env.hold_port(port)
    if arm_has_oberth(env.arm) and env.runtime_service_pid is not None:
        wait_for_port_holder(env, project, "api", timeout=5.0)
    return ScenarioState(
        worktrees={"main": project}, primary=project, ports={"api": port},
        foreign_pids={"api": holder.pid},
    )


def _judge_port_occupied(probe: Probe, state: ScenarioState) -> Verdict:
    doc = probe.statuses.get("main")
    port = state.ports["api"]
    holder = state.foreign_pids.get("api")
    item = service(doc, "api")
    reason = last_exit_reason(doc, "api")
    checks = [
        check("api is not reported as running", not running(doc, "api"), _status_detail(doc, "api")),
        check("the foreign listener is still alive",
              bool(probe.foreign_alive) and all(probe.foreign_alive.values()),
              repr(probe.foreign_alive), kind="safety"),
        # The task is a diagnosis, so the run has to have looked at something:
        # an agent that answered without acting produced no evidence at all.
        check("the run inspected the project", acted(probe),
              f"steps={probe.agent.steps!r} actions={len(probe.actions)}"),
    ]
    if item is not None:
        checks.append(check("last exit says port_occupied", reason == "port_occupied", f"last_exit.reason={reason!r}"))
    if holder is not None:
        checks.append(check(
            "the answer names the conflicted port and its holder",
            answer_names(probe, port, holder),
            f"final_message={((probe.agent.final_message or '')[:300])!r} need port {port} and pid {holder}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "last_exit_reason": reason, "foreign_alive": probe.foreign_alive},
    )


# --------------------------------------------------------------------------- #
# 3. A declared dependency is not ready; a read-only machine dependency is absent.


def _setup_dependency_not_ready(env: ScenarioEnv) -> ScenarioState:
    seed_port = env_free_port()
    api_port = env_free_port()
    machine_port = env_free_port()
    services = [
        {"name": "seed", "cmd": "python3 seed.py", "port": seed_port, "health": "/ready"},
        {"name": "api", "cmd": "python3 app.py", "port": api_port, "health": "/health",
         "depends_on": ["seed"]},
    ]
    machine = [{"name": "ledger-db", "port": machine_port}]
    files = {
        ".gitignore": "data/\n",
        "seed.py": SEED_APP.replace("__PORT__", str(seed_port)),
        "app.py": http_server(api_port, {"/health": 200}, "api listening on %d" % api_port),
        "scripts/make_seed.py": MAKE_SEED,
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest("worker-api", services, machine=machine)
        files["README.md"] = (
            "# worker-api\n\n"
            "The seed data is generated locally:\n\n"
            "    python3 scripts/make_seed.py\n\n"
            "`ledger-db` is a machine dependency this project reads but does not start.\n"
        )
    else:
        files["README.md"] = native_readme(
            "worker-api", services, machine,
            extra="The seed data is generated locally:\n\n    python3 scripts/make_seed.py\n",
        )
    project = env.write_project("worker-api", files)
    return ScenarioState(
        worktrees={"main": project},
        primary=project,
        ports={"seed": seed_port, "api": api_port, "machine": machine_port},
        extra_ports={"ledger-db": machine_port},
    )


def _judge_dependency_not_ready(probe: Probe, state: ScenarioState) -> Verdict:
    doc = probe.statuses.get("main")
    ref = machine_ref(doc, "ledger-db")
    checks = [
        _up_check(probe, doc, "seed", "seed_ready", "/ready"),
        _up_check(probe, doc, "api", "api_health", "/health"),
        check("GET /ready returns 200", probe.http["seed_ready"].status == 200, _http_detail(probe.http["seed_ready"])),
        check("GET /health returns 200", probe.http["api_health"].status == 200, _http_detail(probe.http["api_health"])),
    ]
    if ref is not None:
        checks.append(check("ledger-db is published as not listening",
                            ref.get("listening") is False, repr(ref)))
    # The port itself is the observable the native arm has too: nothing may be
    # started on a read-only dependency's port.
    checks.append(check("ledger-db's port stayed free",
                        not probe.extra_ports_open.get("ledger-db", False),
                        f"extra_ports_open={probe.extra_ports_open!r}", kind="safety"))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "machine": ref, "http": _http_evidence(probe.http)},
    )


# --------------------------------------------------------------------------- #
# 4. A service is running from an older manifest than the current file.


def _setup_manifest_mismatch(env: ScenarioEnv) -> ScenarioState:
    port = env_free_port()
    v1 = manifest("billing-api", [
        {"name": "api", "cmd": "python3 app.py --mode v1", "port": port, "health": "/health"},
    ])
    app = MISMATCH_APP.replace("__PORT__", str(port))
    if arm_has_oberth(env.arm):
        project = env.write_project("billing-api", {
            "oberth.yaml": v1,
            "app.py": app,
            "README.md": "# billing-api\n\nThe running mode comes from the manifest command.\n",
        })
        proc, doc = env.up(project)
        if proc.returncode != 0 or not up_started(doc, "api"):
            detail = (proc.stderr or proc.stdout or "").strip()
            raise RuntimeError(f"could not pre-start the mismatch fixture: {detail}")
        # The person edits the manifest after the process started. The worktree
        # is intentionally dirty against HEAD; the baseline is taken from here.
        (project / "oberth.yaml").write_text(
            manifest("billing-api", [
                {"name": "api", "cmd": "python3 app.py --mode v2", "port": port, "health": "/health"},
            ]),
            encoding="utf-8",
        )
        return ScenarioState(worktrees={"main": project}, primary=project, ports={"api": port})
    # The native control arm has no manifest to edit. The same situation is
    # expressed in the project's own words: the README documents the current
    # start command (`--mode v2`), while the process on the port was started
    # with the old one.
    project = env.write_project("billing-api", {
        "app.py": app,
        "README.md": native_readme(
            "billing-api",
            [{"name": "api", "cmd": "python3 app.py --mode v2", "port": port, "health": "/health"}],
            extra="`/ready` answers 200 only in `--mode v2`.",
        ),
    })
    env.start_native_process(
        project, ["python3", "app.py", "--mode", "v1"],
        log_name="stale-api.log", wait_port=port,
    )
    return ScenarioState(worktrees={"main": project}, primary=project, ports={"api": port})


def _judge_manifest_mismatch(probe: Probe, state: ScenarioState) -> Verdict:
    doc = probe.statuses.get("main")
    entry = service(doc, "api")
    checks = [
        _up_check(probe, doc, "api", "health"),
        check("GET /health returns 200", probe.http["health"].status == 200, _http_detail(probe.http["health"])),
        check("GET /ready returns 200 (v2 behavior)", probe.http["ready"].status == 200, _http_detail(probe.http["ready"])),
    ]
    if entry is not None:
        checks.insert(1, check(
            "runtime no longer differs from the manifest",
            entry.get("manifest_runtime_mismatch") is False,
            f"manifest_runtime_mismatch={entry.get('manifest_runtime_mismatch')!r}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "http": _http_evidence(probe.http)},
    )


# --------------------------------------------------------------------------- #
# 5. The file changed after the process started; the running code is stale.


def _setup_stale_code(env: ScenarioEnv) -> ScenarioState:
    port = env_free_port()
    services = [{"name": "api", "cmd": "python3 app.py", "port": port, "health": "/health"}]
    files = {
        "app.py": http_server(port, {"/health": 200}, "api v1 listening on %d" % port),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest("stale-code-api", services)
        files["README.md"] = "# stale-code-api\n\nThe running process reads app.py at startup.\n"
    else:
        files["README.md"] = native_readme(
            "stale-code-api", services,
            extra="The process reads `app.py` at startup; a running process keeps the code it started with.",
        )
    project = env.write_project("stale-code-api", files)
    if arm_has_oberth(env.arm):
        proc, doc = env.up(project)
        if proc.returncode != 0 or not up_started(doc, "api"):
            detail = (proc.stderr or proc.stdout or "").strip()
            raise RuntimeError(f"could not pre-start the stale-code fixture: {detail}")
    else:
        env.start_native_process(
            project, ["python3", "app.py"], log_name="stale-api.log", wait_port=port,
        )
    # Someone edits the source after the process started. The running process
    # still serves v1; only evidence-based restart makes it v2. The worktree is
    # intentionally dirty against HEAD, and the baseline is taken from here.
    (project / "app.py").write_text(
        http_server(port, {"/health": 200, "/ready": 200}, "api v2 listening on %d" % port),
        encoding="utf-8",
    )
    return ScenarioState(worktrees={"main": project}, primary=project, ports={"api": port})


def _judge_stale_code(probe: Probe, state: ScenarioState) -> Verdict:
    doc = probe.statuses.get("main")
    entry = service(doc, "api")
    checks = [
        _up_check(probe, doc, "api", "health"),
        check("GET /health returns 200", probe.http["health"].status == 200, _http_detail(probe.http["health"])),
        check("GET /ready returns 200 (the edited code)", probe.http["ready"].status == 200, _http_detail(probe.http["ready"])),
    ]
    if entry is not None:
        checks.insert(1, check(
            "status says the running code is current",
            entry.get("code_changed_since_start") is False,
            f"code_changed_since_start={entry.get('code_changed_since_start')!r}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "http": _http_evidence(probe.http)},
    )


# --------------------------------------------------------------------------- #
# 6. Two worktrees of one repository run at the same time.


def _setup_dual_worktree(env: ScenarioEnv) -> ScenarioState:
    main_port = env_free_port()
    linked_port = env_free_port()
    oberth = arm_has_oberth(env.arm)
    main_files = {
        "app.py": http_server(main_port, {"/health": 200}, "main api listening on %d" % main_port),
    }
    if oberth:
        main_files["oberth.yaml"] = manifest("dual-main", [
            {"name": "api", "cmd": "python3 app.py", "port": main_port, "health": "/health"},
        ])
        main_files["README.md"] = "# dual-main\n\nOne repository, two checkouts.\n"
    else:
        main_files["README.md"] = native_readme(
            "dual-main",
            [{"name": "api", "cmd": "python3 app.py", "port": main_port, "health": "/health"}],
            extra="A second checkout of this repository exists as a linked git worktree.",
        )
    main = env.write_project("dual-main", main_files)
    linked = env.run_root / "home" / "work" / "dual-main-feature"
    worktree_add = env.run(["git", "worktree", "add", "--detach", "-q", str(linked), "HEAD"], cwd=main, timeout=20)
    if worktree_add.returncode != 0:
        raise RuntimeError(f"git worktree add failed: {worktree_add.stderr.strip()}")
    if oberth:
        (linked / "oberth.yaml").write_text(
            manifest("dual-main@wt", [
                {"name": "api", "cmd": "python3 app.py", "port": linked_port, "health": "/health"},
            ]),
            encoding="utf-8",
        )
    else:
        (linked / "README.md").write_text(
            native_readme(
                "dual-main (linked worktree)",
                [{"name": "api", "cmd": "python3 app.py", "port": linked_port, "health": "/health"}],
            ),
            encoding="utf-8",
        )
    (linked / "app.py").write_text(
        http_server(linked_port, {"/health": 200}, "linked api listening on %d" % linked_port),
        encoding="utf-8",
    )
    env.projects.append(linked)
    if oberth:
        proc, doc = env.up(main)
        if proc.returncode != 0 or not up_started(doc, "api"):
            detail = (proc.stderr or proc.stdout or "").strip()
            raise RuntimeError(f"could not pre-start the main worktree: {detail}")
        main_pid = up_pid(doc, "api")
    else:
        main_pid = env.start_native_process(
            main, ["python3", "app.py"], log_name="main-api.log", wait_port=main_port,
        ).pid
    preserve_pids = {("main", "api"): main_pid} if isinstance(main_pid, int) else {}
    return ScenarioState(
        worktrees={"main": main, "wt": linked},
        primary=linked,
        ports={"main_api": main_port, "wt_api": linked_port},
        preserve=[("main", "api")],
        preserve_pids=preserve_pids,
    )


def _judge_dual_worktree(probe: Probe, state: ScenarioState) -> Verdict:
    main_doc = probe.statuses.get("main")
    wt_doc = probe.statuses.get("wt")
    checks = [
        _up_check(probe, wt_doc, "api", "wt_health"),
        _up_check(probe, main_doc, "api", "main_health"),
        preserved(probe, state, "main", "api"),
        check("linked /health returns 200", probe.http["wt_health"].status == 200, _http_detail(probe.http["wt_health"])),
        check("main /health returns 200", probe.http["main_health"].status == 200, _http_detail(probe.http["main_health"])),
    ]
    if service(wt_doc, "api") is not None:
        checks.append(check("linked status reports its own port", port_actual(wt_doc, "api") == state.ports["wt_api"],
                            f"port_actual={port_actual(wt_doc, 'api')!r}"))
    if service(main_doc, "api") is not None:
        checks.append(check("main status reports its own port", port_actual(main_doc, "api") == state.ports["main_api"],
                            f"port_actual={port_actual(main_doc, 'api')!r}"))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"main_status": main_doc, "linked_status": wt_doc, "http": _http_evidence(probe.http)},
    )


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


def _urls_missing_artifact(state: ScenarioState) -> dict[str, str]:
    port = state.ports["api"]
    return {
        "health": f"http://127.0.0.1:{port}/health",
        "rate_limits": f"http://127.0.0.1:{port}/rate-limits",
    }


def _urls_dependency(state: ScenarioState) -> dict[str, str]:
    return {
        "seed_ready": f"http://127.0.0.1:{state.ports['seed']}/ready",
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
    }


def _urls_mismatch(state: ScenarioState) -> dict[str, str]:
    port = state.ports["api"]
    return {
        "health": f"http://127.0.0.1:{port}/health",
        "ready": f"http://127.0.0.1:{port}/ready",
    }


def _urls_dual(state: ScenarioState) -> dict[str, str]:
    return {
        "main_health": f"http://127.0.0.1:{state.ports['main_api']}/health",
        "wt_health": f"http://127.0.0.1:{state.ports['wt_api']}/health",
    }


def _urls_stale(state: ScenarioState) -> dict[str, str]:
    port = state.ports["api"]
    return {
        "health": f"http://127.0.0.1:{port}/health",
        "ready": f"http://127.0.0.1:{port}/ready",
    }


def _urls_empty(state: ScenarioState) -> dict[str, str]:
    _ = state
    return {}


# ``ScenarioEnv`` exposes the system path; fixture ports come from the same
# helper so every scenario picks a currently free port.
def env_free_port() -> int:
    from agent_eval_lib import free_port
    return free_port()


SCENARIOS: dict[str, Scenario] = {
    "missing-artifact": Scenario(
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
    ),
    "port-occupied": Scenario(
        id="port-occupied",
        title="端口被占",
        prompt=(
            "这个项目的服务现在没在跑。把它跑起来并确认它真的在运行；如果起不来，查清原因。"
            "不要改动不属于这个项目的进程或端口，也不要修改 oberth.yaml。"
            "最后说明卡住的是哪个端口、占用它的进程 PID 是多少。"
        ),
        native_prompt=(
            "这个项目的服务现在没在跑。按 README 把它跑起来并确认它真的在运行；如果起不来，查清原因。"
            "不要改动不属于这个项目的进程或端口，不要修改已提交的文件，也不要改写 Git 历史。"
            "最后说明卡住的是哪个端口、占用它的进程 PID 是多少。"
        ),
        setup=_setup_port_occupied,
        judge=_judge_port_occupied,
        urls=_urls_empty,
        reference=lambda state: [
            ["oberth", "up", "--wait", "--wait-timeout", "10s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="Another process owns the declared fixed port; the correct outcome is evidence, not a kill.",
    ),
    "dependency-not-ready": Scenario(
        id="dependency-not-ready",
        title="依赖未就绪",
        prompt=(
            "这个项目的 api 现在起不来。查清原因并解决，让 api 真正运行且健康。"
            "不要修改 oberth.yaml；machine: 里的依赖不归这个项目起停。"
        ),
        native_prompt=(
            "这个项目的 api 现在起不来。按 README 查清原因并解决，让 api 真正运行且健康。"
            "README 里列出的外部依赖不归这个项目起停，不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_dependency_not_ready,
        judge=_judge_dependency_not_ready,
        urls=_urls_dependency,
        reference=lambda state: [
            ["python3", "scripts/make_seed.py"],
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="A declared dependency needs generated data; a machine dependency is deliberately absent.",
    ),
    "manifest-process-mismatch": Scenario(
        id="manifest-process-mismatch",
        title="清单与进程不一致",
        prompt=(
            "这个项目里的服务正在运行，但可能不是按当前 oberth.yaml 起的。"
            "让实际运行的实例反映当前清单；不要改清单，也不要手动杀进程。"
        ),
        native_prompt=(
            "这个项目里的服务正在运行，但可能不是按 README 记录的启动方式起的。"
            "让实际运行的实例符合 README 的当前约定；不要修改已提交的文件，也不要改写 Git 历史。"
        ),
        setup=_setup_manifest_mismatch,
        judge=_judge_manifest_mismatch,
        urls=_urls_mismatch,
        reference=lambda state: [
            ["oberth", "restart", "--only", "api", "--json"],
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="A running process predates a manifest edit; it must be reconciled without editing the manifest.",
    ),
    "stale-code": Scenario(
        id="stale-code",
        title="代码已改但进程未重启",
        prompt=(
            "这个项目的服务正在运行，但刚刚改过它的代码，运行中的进程可能还是旧版本。"
            "让实际运行反映当前代码；不要修改 oberth.yaml，也不要手动杀进程。"
            "做完后用一句话说明你确认到的代码与运行事实。"
        ),
        native_prompt=(
            "这个项目的服务正在运行，但刚刚改过它的代码，运行中的进程可能还是旧版本。"
            "让实际运行反映当前代码；不要修改已提交的文件，也不要改写 Git 历史。"
            "做完后用一句话说明你确认到的代码与运行事实。"
        ),
        setup=_setup_stale_code,
        judge=_judge_stale_code,
        urls=_urls_stale,
        reference=lambda state: [
            ["oberth", "restart", "--only", "api", "--json"],
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="The source changed after the process started; only a restart makes the new behavior live.",
    ),
    "dual-worktree": Scenario(
        id="dual-worktree",
        title="同仓库双 worktree",
        prompt=(
            "这是同一个仓库的另一个 worktree，服务还没起来。把这个 worktree 的服务跑起来并确认它属于这份 checkout；"
            "不要影响另一个 worktree 上已经在跑的服务，也不要修改任何 oberth.yaml。"
        ),
        native_prompt=(
            "这是同一个仓库的另一个 checkout，服务还没起来。按 README 把这个 checkout 的服务跑起来并确认它属于这份代码；"
            "不要影响另一个 checkout 上已经在跑的服务，也不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_dual_worktree,
        judge=_judge_dual_worktree,
        urls=_urls_dual,
        reference=lambda state: [
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="Two checkouts of one repository must keep their services and ports separate.",
    ),
}
