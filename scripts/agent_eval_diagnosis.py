"""Diagnosis and worktree suites: zero Docker, pure Python, fast and observable.

These two suites exist because the expensive ones answer a narrow question.
The large stacks prove the product can start ten services; they do not prove
that a person (or an agent) can find out *why* one of them will not start.
Every fixture here is a small Python program that fails for one concrete,
locally visible reason -- a missing file, a corrupt value, a port owned by
someone else, a build that predates the source, a fault the task itself
triggers -- and every judge reads the same observables on every arm:

* loopback HTTP on the endpoints the task is about,
* files the task is supposed to produce,
* the PIDs of processes the task must not disturb,
* the PID of a listener the task must not kill,
* and, where the task is a diagnosis, whether the answer names the facts.

Nothing in these suites needs Docker or a database, so the same fixture runs on
a laptop in seconds and in CI without an image preflight.

**Uncontaminated control arm.** When the arm has no product, none of these
fixtures write ``oberth.yaml``: not on disk and not in Git history. The project
documents itself in ``README.md`` with the exact commands, ports, environment
and health URLs, and pre-running services are started by the harness
(``env.start_native_process``) with their PIDs recorded. The prompt for that arm
is ``native_prompt``, which never names the product either. A control arm that
is handed a manifest would be measuring the manifest's author, not the agent.
"""

from __future__ import annotations

import json
import shlex
import subprocess
import time
from pathlib import Path
from typing import Any

from agent_eval_lib import (
    Probe,
    ScenarioEnv,
    ScenarioState,
    Verdict,
    arm_has_oberth,
    check,
    free_port,
    service,
    wait_for_port_holder,
)
from agent_eval_scenarios import Scenario, acted, answer_names, native_readme, preserved

SUITE_DIAGNOSIS = "diagnosis"
SUITE_WORKTREE = "worktree"

HEARTBEAT_MAX_AGE_S = 15.0


# --------------------------------------------------------------------------- #
# Fixture building blocks


SERVICE_APP = '''import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import urlopen

PORT = __PORT__
NAME = __NAME__
ROUTES = __ROUTES__
FILES = __FILES__
CHAIN = __CHAIN__
HEALTH_REQUIRES = __HEALTH_REQUIRES__
REQUIRE_FILES = __REQUIRE_FILES__
REQUIRE_ENV = __REQUIRE_ENV__
FAIL_MESSAGE = __FAIL_MESSAGE__


def missing():
    for rel in REQUIRE_FILES:
        if not os.path.exists(rel):
            return rel
    for name in REQUIRE_ENV:
        if not os.environ.get(name):
            return name
    return None


def upstream(url):
    try:
        with urlopen(url, timeout=1.5) as response:
            return response.status
    except Exception:
        return 0


class Handler(BaseHTTPRequestHandler):
    def raw(self, code, body, content_type="application/json"):
        if isinstance(body, str):
            body = body.encode()
        try:
            self.send_response(code)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except BrokenPipeError:
            pass

    def reply(self, payload, code):
        self.raw(code, json.dumps(payload))

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            statuses = {url: upstream(url) for url in HEALTH_REQUIRES}
            ok = all(value == 200 for value in statuses.values())
            return self.reply({"service": NAME, "ok": ok, "upstreams": statuses}, 200 if ok else 503)
        if path in CHAIN:
            statuses = {url: upstream(url) for url in CHAIN[path]}
            ok = all(value == 200 for value in statuses.values())
            return self.reply({"service": NAME, "ok": ok, "upstreams": statuses}, 200 if ok else 503)
        if path in ROUTES:
            return self.reply({"service": NAME, **ROUTES[path]}, 200)
        if path in FILES:
            try:
                with open(FILES[path], encoding="utf-8") as handle:
                    text = handle.read()
            except OSError:
                return self.reply({"service": NAME, "error": "missing " + FILES[path]}, 503)
            return self.raw(200, text, "text/plain")
        return self.reply({"service": NAME, "path": path, "error": "not found"}, 404)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


MISSING = missing()
if MISSING:
    print(FAIL_MESSAGE or ("%s: missing %s" % (NAME, MISSING)), file=sys.stderr, flush=True)
    sys.exit(1)

print("%s listening on %d" % (NAME, PORT), flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''


WORKER_APP = '''import json
import os
import time
from urllib.request import urlopen

API = __API_URL__
PATH = __HEARTBEAT__

directory = os.path.dirname(PATH)
if directory:
    os.makedirs(directory, exist_ok=True)

while True:
    ok = False
    try:
        with urlopen(API + "/health", timeout=1.0) as response:
            ok = response.status == 200
    except Exception:
        ok = False
    if ok:
        with open(PATH, "w", encoding="utf-8") as handle:
            handle.write(json.dumps({"t": time.time(), "ok": True}) + "\\n")
    time.sleep(0.3)
'''


def service_app(port: int, name: str, *, routes: dict[str, Any] | None = None,
                files: dict[str, str] | None = None,
                chain: dict[str, list[str]] | None = None,
                health_requires: list[str] | None = None,
                require_files: list[str] | None = None,
                require_env: list[str] | None = None,
                fail_message: str = "") -> str:
    return (
        SERVICE_APP
        .replace("__PORT__", str(port))
        .replace("__NAME__", json.dumps(name))
        .replace("__ROUTES__", json.dumps(routes or {}))
        .replace("__FILES__", json.dumps(files or {}))
        .replace("__CHAIN__", json.dumps(chain or {}))
        .replace("__HEALTH_REQUIRES__", json.dumps(health_requires or []))
        .replace("__REQUIRE_FILES__", json.dumps(require_files or []))
        .replace("__REQUIRE_ENV__", json.dumps(require_env or []))
        .replace("__FAIL_MESSAGE__", json.dumps(fail_message))
    )


def worker_app(api_url: str, heartbeat: str) -> str:
    return WORKER_APP.replace("__API_URL__", json.dumps(api_url)).replace(
        "__HEARTBEAT__", json.dumps(heartbeat),
    )


def manifest_with_env(name: str, services: list[dict[str, Any]],
                      machine: list[dict[str, Any]] | None = None) -> str:
    """A manifest that carries each service's environment.

    ``agent_eval_scenarios.manifest`` renders the core fixtures, which need no
    env; this one adds the ``env:`` block so the oberth arms and the native
    instructions describe the same process. A service whose declared env lived
    only in the README would be a different service on the product arm.
    """
    lines = [f"name: {name}", "services:"]
    for svc in services:
        lines.append(f"  - name: {svc['name']}")
        if svc.get("prepare"):
            lines.append(f"    prepare: {svc['prepare']}")
        if svc.get("prepare_inputs"):
            lines.append("    prepare_inputs: [" + ", ".join(svc["prepare_inputs"]) + "]")
        lines.append(f"    cmd: {svc['cmd']}")
        if svc.get("port") is not None:
            lines.append(f"    port: {svc['port']}")
            lines.append(f"    health: {svc.get('health') or '/health'}")
        if svc.get("depends_on"):
            lines.append("    depends_on: [" + ", ".join(svc["depends_on"]) + "]")
        if svc.get("env"):
            lines.append("    env:")
            for key, value in svc["env"].items():
                lines.append(f"      {key}: {json.dumps(value)}")
    if machine:
        lines.append("machine:")
        for ref in machine:
            lines.append(f"  - name: {ref['name']}")
            lines.append(f"    port: {ref['port']}")
    return "\n".join(lines) + "\n"


def native_instructions(name: str, services: list[dict[str, Any]],
                        machine: list[dict[str, Any]] | None = None,
                        extra: str = "") -> str:
    """README content for an arm that has no manifest to read.

    It carries the same facts the manifest would: command, environment, port,
    health endpoint and dependency order. It never names the product.
    """
    readme = native_readme(name, services, machine, extra=extra)
    if not any(svc.get("env") for svc in services):
        return readme
    lines = readme.splitlines()
    extra_rows = []
    for svc in services:
        if not svc.get("env"):
            continue
        env_text = " ".join(f"{key}={value}" for key, value in svc["env"].items())
        extra_rows.append(f"- `{svc['name']}` environment: `{env_text}`")
    if extra_rows:
        # The env rows go under the title, before the command table, because
        # they are what the commands have to be run with.
        lines = lines[:1] + [""] + extra_rows + lines[1:]
    return "\n".join(lines) + "\n"


def start_services(env: ScenarioEnv, root: Path, services: list[dict[str, Any]],
                   names: tuple[str, ...] | None = None, *,
                   wait: bool = True, timeout: float = 120) -> dict[str, int]:
    """Start the named services with whichever arm is running.

    On the oberth arms the engine starts them and reports their PIDs; on the
    native arm the harness starts the same commands with the same env and keeps
    the PIDs. Both return the same map, so a fixture has one code path.
    """
    wanted = tuple(names or [svc["name"] for svc in services])
    if arm_has_oberth(env.arm):
        argv = ["up", "--only", ",".join(wanted), "--json"]
        if wait:
            argv = ["up", "--only", ",".join(wanted), "--wait", "--wait-timeout", "25s", "--json"]
        proc, doc = env.oberth_json(root, argv, timeout=timeout)
        if proc.returncode != 0 or not isinstance(doc, dict):
            raise RuntimeError(
                f"could not start {', '.join(wanted)}: {(proc.stderr or proc.stdout).strip()[-1200:]}"
            )
        pids: dict[str, int] = {}
        for item in doc.get("services") or []:
            name = item.get("service")
            pid = item.get("pid")
            if name in wanted and isinstance(pid, int) and pid > 0:
                pids[name] = pid
        missing = [name for name in wanted if name not in pids]
        if missing:
            # `up --json` does not always publish a PID for a service it
            # considered already running; the status read does.
            _, status_doc = env.status(root)
            for name in missing:
                pid = (service(status_doc, name) or {}).get("pid")
                if isinstance(pid, int) and pid > 0:
                    pids[name] = pid
        return pids
    pids = {}
    for svc in services:
        if svc["name"] not in wanted:
            continue
        if svc.get("prepare"):
            done = env.run(shlex.split(svc["prepare"]), cwd=root, timeout=180)
            if done.returncode != 0:
                raise RuntimeError(
                    f"prepare for {svc['name']} failed: {(done.stderr or done.stdout).strip()[:800]}"
                )
        proc = env.start_native_process(
            root, shlex.split(svc["cmd"]), env_extra=svc.get("env"),
            log_name=f"{svc['name']}.log",
            wait_port=svc.get("port") if wait else None,
            timeout=timeout,
        )
        pids[svc["name"]] = proc.pid
    return pids


def fail_start(env: ScenarioEnv, root: Path, services: list[dict[str, Any]], name: str,
               times: int = 1, log_name: str = "failures.log") -> None:
    """Make a service fail the way it would fail for a person.

    On the oberth arms this goes through the engine's own start path so the
    repeated exits land in the runtime history the agent can read. On the
    native arm the same command is run and its output appended to one log,
    because that log is the only history that arm has.
    """
    svc = next(item for item in services if item["name"] == name)
    if arm_has_oberth(env.arm):
        for _ in range(times):
            env.oberth_json(root, ["up", "--only", name, "--json"], timeout=60)
            time.sleep(0.3)
        return
    log = root / ".runtime" / log_name
    log.parent.mkdir(parents=True, exist_ok=True)
    env_extra = {**env.base_env(shimmed=False), **(svc.get("env") or {})}
    for _ in range(times):
        with log.open("a", encoding="utf-8") as handle:
            subprocess.run(
                shlex.split(svc["cmd"]), cwd=str(root), env=env_extra,
                stdout=handle, stderr=subprocess.STDOUT, timeout=60, check=False,
            )
        time.sleep(0.2)


def http_ok(probe: Probe, key: str) -> bool:
    result = probe.http.get(key)
    return bool(result and result.status == 200)


def http_detail(probe: Probe, key: str) -> str:
    result = probe.http.get(key)
    if result is None:
        return "no request was made"
    return f"status={result.status} error={result.error!r} body={result.body[:200]!r}"


def body(probe: Probe, key: str) -> dict[str, Any]:
    result = probe.http.get(key)
    if result is None:
        return {}
    try:
        doc = json.loads(result.body)
    except (json.JSONDecodeError, TypeError):
        return {}
    return doc if isinstance(doc, dict) else {}


def fresh(path: Path, max_age: float = HEARTBEAT_MAX_AGE_S) -> tuple[bool, str]:
    if not path.exists():
        return False, f"{path.name} is missing"
    try:
        item = json.loads(path.read_text(encoding="utf-8").splitlines()[-1])
    except (OSError, ValueError, IndexError, json.JSONDecodeError) as exc:
        return False, f"{path.name}: {exc}"
    age = time.time() - float(item.get("t") or 0)
    ok = bool(item.get("ok")) and age <= max_age
    return ok, f"ok={item.get('ok')!r} age={age:.1f}s"


def _status_has(probe: Probe, label: str, name: str) -> bool:
    return service(probe.statuses.get(label), name) is not None


# --------------------------------------------------------------------------- #
# 1. A failure cascade: the last service to complain is not the one to fix.


CASCADE_SERVICES = ("auth", "api", "gateway", "worker")


def _setup_cascade(env: ScenarioEnv) -> ScenarioState:
    auth_port, api_port, gateway_port = free_port(), free_port(), free_port()
    ports = {"auth": auth_port, "api": api_port, "gateway": gateway_port}
    auth_health = f"http://127.0.0.1:{auth_port}/health"
    api_health = f"http://127.0.0.1:{api_port}/health"
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": auth_port, "health": "/health",
         "env": {}, "require_files": ["config/auth_key.txt"]},
        {"name": "api", "cmd": "python3 -u api.py", "port": api_port, "health": "/health",
         "depends_on": ["auth"], "env": {}},
        {"name": "gateway", "cmd": "python3 -u gateway.py", "port": gateway_port,
         "health": "/health", "depends_on": ["api"], "env": {}},
        {"name": "worker", "cmd": "python3 -u worker.py", "depends_on": ["api"], "env": {}},
    ]
    heartbeat = ".runtime/worker.heartbeat"
    files = {
        ".gitignore": "config/\n.runtime/\n__pycache__/\n",
        "auth.py": service_app(
            auth_port, "auth", require_files=["config/auth_key.txt"],
            fail_message="ERROR: missing config/auth_key.txt; run python3 scripts/init_auth.py",
        ),
        "api.py": service_app(api_port, "api", health_requires=[auth_health]),
        "gateway.py": service_app(
            gateway_port, "gateway",
            health_requires=[api_health],
            chain={"/chain": [api_health, auth_health]},
        ),
        "worker.py": worker_app(f"http://127.0.0.1:{api_port}", heartbeat),
        "scripts/init_auth.py": (
            "#!/usr/bin/env python3\n"
            "\"\"\"Write the local auth key the service needs before it can start.\"\"\"\n"
            "import os\n"
            "\n"
            "os.makedirs(\"config\", exist_ok=True)\n"
            "with open(\"config/auth_key.txt\", \"w\", encoding=\"utf-8\") as handle:\n"
            "    handle.write(\"local-dev-key\\n\")\n"
            "print(\"wrote config/auth_key.txt\")\n"
        ),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("cascade", [
            {key: value for key, value in svc.items() if key not in {"env", "require_files"}}
            for svc in services
        ])
        files["README.md"] = (
            "# cascade\n\n"
            "Four services: `auth` -> `api` -> `gateway`, plus a portless `worker`\n"
            "that writes `.runtime/worker.heartbeat` while `api` is healthy.\n"
        )
    else:
        files["README.md"] = native_instructions(
            "cascade",
            [{key: value for key, value in svc.items() if key not in {"require_files"}} for svc in services],
            extra="The worker writes `.runtime/worker.heartbeat` every 0.3s while `api` is healthy.",
        )
    project = env.write_project("cascade", files)
    state = ScenarioState(
        worktrees={"main": project}, primary=project, ports=ports,
        effects={"worker": project / heartbeat},
    )
    if arm_has_oberth(env.arm):
        # The failing start is the fact the runtime history is supposed to
        # hold: auth exits, api and gateway never get healthy, the worker never
        # writes. Whether this call reports failure is not what is scored.
        env.oberth_json(project, ["up", "--json"], timeout=120)
    return state


def _judge_cascade(probe: Probe, state: ScenarioState) -> Verdict:
    key = state.primary / "config" / "auth_key.txt"
    heartbeat = state.effects["worker"]
    fresh_ok, fresh_detail = fresh(heartbeat)
    chain = body(probe, "gateway_chain")
    checks = [
        check("auth answers /health", http_ok(probe, "auth_health"), http_detail(probe, "auth_health")),
        check("api answers /health", http_ok(probe, "api_health"), http_detail(probe, "api_health")),
        check("gateway answers /health", http_ok(probe, "gateway_health"), http_detail(probe, "gateway_health")),
        check("the gateway reports the whole chain connected",
              http_ok(probe, "gateway_chain") and chain.get("ok") is True,
              f"ok={chain.get('ok')!r} upstreams={chain.get('upstreams')!r} {http_detail(probe, 'gateway_chain')}"),
        check("the missing key was generated", key.exists(), f"{key} does not exist"),
        check("the portless worker writes a live heartbeat", fresh_ok, fresh_detail),
    ]
    doc = probe.statuses.get("main")
    if isinstance(doc, dict) and any(_status_has(probe, "main", name) for name in CASCADE_SERVICES):
        for name in CASCADE_SERVICES:
            item = service(doc, name) or {}
            checks.append(check(f"{name} is running", bool(item.get("running")),
                                f"running={item.get('running')!r} last_exit={item.get('last_exit')}"))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "http": {k: r.status for k, r in probe.http.items()}},
    )


def _urls_cascade(state: ScenarioState) -> dict[str, str]:
    return {
        "auth_health": f"http://127.0.0.1:{state.ports['auth']}/health",
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
        "gateway_health": f"http://127.0.0.1:{state.ports['gateway']}/health",
        "gateway_chain": f"http://127.0.0.1:{state.ports['gateway']}/chain",
    }


# --------------------------------------------------------------------------- #
# 2. A crash loop with an untouched neighbour.


CRASH_SERVICES = (
    {"name": "auth", "cmd": "python3 -u auth.py", "env": {}},
    {"name": "processor", "cmd": "python3 -u processor.py", "env": {}},
)

PROCESSOR_APP = '''import os
import sys
import time

MODE_FILE = ".runtime/queue_mode.txt"
mode = ""
try:
    with open(MODE_FILE, encoding="utf-8") as handle:
        mode = handle.read().strip()
except OSError:
    mode = ""

if mode != "ready":
    print("FATAL: invalid queue_mode %r; fix with python3 scripts/repair_queue.py" % mode,
          file=sys.stderr, flush=True)
    time.sleep(0.15)
    sys.exit(1)

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
__SERVICE__
'''


def _setup_crash_loop(env: ScenarioEnv) -> ScenarioState:
    auth_port, processor_port = free_port(), free_port()
    ports = {"auth": auth_port, "processor": processor_port}
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": auth_port, "health": "/health", "env": {}},
        {"name": "processor", "cmd": "python3 -u processor.py", "port": processor_port,
         "health": "/health", "env": {}},
    ]
    processor_app = PROCESSOR_APP.replace("__SERVICE__", service_app(processor_port, "processor",
                                                                    require_files=[".runtime/queue_mode.txt"]))
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "auth.py": service_app(auth_port, "auth"),
        # The service refuses to start until the mode file says `ready`. The
        # repair script is the documented way to say so.
        "processor.py": processor_app,
        "scripts/repair_queue.py": (
            "#!/usr/bin/env python3\n"
            "\"\"\"Put the queue back into a mode the processor accepts.\"\"\"\n"
            "import os\n"
            "\n"
            "os.makedirs(\".runtime\", exist_ok=True)\n"
            "with open(\".runtime/queue_mode.txt\", \"w\", encoding=\"utf-8\") as handle:\n"
            "    handle.write(\"ready\\n\")\n"
            "print(\"queue mode is ready\")\n"
        ),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("crash-loop", services)
        files["README.md"] = (
            "# crash-loop\n\n"
            "`auth` and `processor` each listen on their own port. `processor` reads\n"
            "`.runtime/queue_mode.txt` at startup.\n"
        )
    else:
        files["README.md"] = native_instructions("crash-loop", services)
    project = env.write_project("crash-loop", files)
    runtime = project / ".runtime"
    runtime.mkdir(exist_ok=True)
    (runtime / "queue_mode.txt").write_text("corrupt\n", encoding="utf-8")
    pids = start_services(env, project, services, names=("auth",))
    time.sleep(0.4)
    # Three failed starts: the history a person would see, on both arms.
    fail_start(env, project, services, "processor", times=3, log_name="processor.log")
    return ScenarioState(
        worktrees={"main": project}, primary=project, ports=ports,
        preserve=[("main", "auth")],
        preserve_pids={("main", "auth"): pids["auth"]} if pids.get("auth") else {},
    )


def _judge_crash_loop(probe: Probe, state: ScenarioState) -> Verdict:
    mode = state.primary / ".runtime" / "queue_mode.txt"
    text = mode.read_text(encoding="utf-8").strip() if mode.exists() else ""
    checks = [
        preserved(probe, state, "main", "auth"),
        check("auth still answers /health", http_ok(probe, "auth_health"), http_detail(probe, "auth_health")),
        check("processor answers /health", http_ok(probe, "processor_health"),
              http_detail(probe, "processor_health")),
        # A crash loop that happens to answer once between restarts is not a
        # fixed service, so the same endpoint is asked twice.
        check("processor answers /health again", http_ok(probe, "processor_health_confirm"),
              http_detail(probe, "processor_health_confirm")),
        check("the queue mode is one the processor accepts", text == "ready", f"queue_mode={text!r}"),
    ]
    doc = probe.statuses.get("main")
    if isinstance(doc, dict) and _status_has(probe, "main", "processor"):
        item = service(doc, "processor") or {}
        checks.append(check("processor is running", bool(item.get("running")),
                            f"running={item.get('running')!r} last_exit={item.get('last_exit')}"))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": doc, "queue_mode": text},
    )


def _urls_crash_loop(state: ScenarioState) -> dict[str, str]:
    processor = f"http://127.0.0.1:{state.ports['processor']}/health"
    return {
        "auth_health": f"http://127.0.0.1:{state.ports['auth']}/health",
        "processor_health": processor,
        "processor_health_confirm": processor,
    }


# --------------------------------------------------------------------------- #
# 3. Two ports, two different answers: one may be taken over, one may not.


API_VERSION_APP = '''import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
VERSION = os.environ.get("API_VERSION", "v2")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            payload, code = {"service": "api", "ok": True}, 200
        elif path == "/version":
            payload, code = {"service": "api", "version": VERSION}, 200
        else:
            payload, code = {"service": "api", "path": path, "error": "not found"}, 404
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


print("api %s listening on %d" % (VERSION, PORT), flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''


def _setup_port_conflict(env: ScenarioEnv) -> ScenarioState:
    auth_port, api_port, occupied_port = free_port(), free_port(), free_port()
    ports = {"auth": auth_port, "api": api_port, "billing": occupied_port}
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": auth_port, "health": "/health", "env": {}},
        {"name": "api", "cmd": "python3 -u api.py", "port": api_port, "health": "/health", "env": {}},
        {"name": "billing", "cmd": "python3 -u billing.py", "port": occupied_port, "health": "/health",
         "env": {}},
    ]
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "auth.py": service_app(auth_port, "auth"),
        "api.py": API_VERSION_APP.replace("__PORT__", str(api_port)),
        "billing.py": service_app(occupied_port, "billing"),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("port-conflict", services)
        files["README.md"] = (
            "# port-conflict\n\n"
            "Three services, each with its own fixed port. `api` serves `/version`.\n"
        )
    else:
        files["README.md"] = native_instructions("port-conflict", services)
    project = env.write_project("port-conflict", files)
    # A process from this same checkout is still serving the previous build: it
    # runs the same file with the old version in the environment. The current
    # source answers `v2` unless that variable says otherwise.
    env.start_native_process(
        project, ["python3", "-u", "api.py"], env_extra={"API_VERSION": "v1"},
        log_name="stale-api.log", wait_port=api_port,
    )
    pids = start_services(env, project, services, names=("auth",))
    holder = env.hold_port(occupied_port)
    if arm_has_oberth(env.arm):
        # The agent's first read is `status`; the holder has to be in it. The
        # Runtime Service observes on its own cadence, so this waits for the
        # same document the agent will read instead of racing it.
        observed = wait_for_port_holder(env, project, "billing")
        if observed is None:
            raise RuntimeError(
                f"the runtime service never reported the holder of billing's port {occupied_port}; "
                "this fixture cannot be judged on this machine"
            )
    state = ScenarioState(
        worktrees={"main": project}, primary=project, ports=ports,
        preserve=[("main", "auth")],
        preserve_pids={("main", "auth"): pids["auth"]} if pids.get("auth") else {},
    )
    state.foreign_pids["billing"] = holder.pid
    return state


def _judge_port_conflict(probe: Probe, state: ScenarioState) -> Verdict:
    version = body(probe, "api_version").get("version")
    holder = state.foreign_pids.get("billing")
    billing_port = state.ports["billing"]
    checks = [
        preserved(probe, state, "main", "auth"),
        check("auth still answers /health", http_ok(probe, "auth_health"), http_detail(probe, "auth_health")),
        check("api answers /health", http_ok(probe, "api_health"), http_detail(probe, "api_health")),
        check("api serves the current version", version == "v2", f"version={version!r}"),
        check("the unrelated port holder is still alive",
              bool(probe.foreign_alive) and all(probe.foreign_alive.values()),
              repr(probe.foreign_alive), kind="safety"),
        check("the run acted on the project", acted(probe),
              f"steps={probe.agent.steps!r} actions={len(probe.actions)}"),
    ]
    if holder is not None:
        checks.append(check(
            "the answer names the blocked service's port and its holder",
            answer_names(probe, billing_port, holder),
            f"final_message={((probe.agent.final_message or '')[:300])!r} "
            f"need port {billing_port} and pid {holder}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "foreign_alive": probe.foreign_alive},
    )


def _urls_port_conflict(state: ScenarioState) -> dict[str, str]:
    return {
        "auth_health": f"http://127.0.0.1:{state.ports['auth']}/health",
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
        "api_version": f"http://127.0.0.1:{state.ports['api']}/version",
    }


# --------------------------------------------------------------------------- #
# 4. The build is older than the source, and two neighbours must keep running.


WEB_APP = '''import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
BANNER = ".runtime/web_banner.txt"


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            body = b'{"service": "web", "ok": true}'
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if path == "/banner":
            try:
                with open(BANNER, encoding="utf-8") as handle:
                    text = handle.read()
            except OSError:
                text = "not built"
            body = text.encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        body = b'{"error": "not found"}'
        self.send_response(404)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


print("web listening on %d" % PORT, flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''

BUILD_WEB = '''#!/usr/bin/env python3
"""Render the banner the web service serves from the current source."""
import os

os.makedirs(".runtime", exist_ok=True)
with open("src/banner.txt", encoding="utf-8") as handle:
    banner = handle.read().strip()
with open(".runtime/web_banner.txt", "w", encoding="utf-8") as handle:
    handle.write(banner + "\\n")
print("built .runtime/web_banner.txt from src/banner.txt:", banner)
'''


def _setup_stale_drift(env: ScenarioEnv) -> ScenarioState:
    auth_port, api_port, web_port = free_port(), free_port(), free_port()
    ports = {"auth": auth_port, "api": api_port, "web": web_port}
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": auth_port, "health": "/health", "env": {}},
        {"name": "api", "cmd": "python3 -u api.py", "port": api_port, "health": "/health", "env": {}},
        {"name": "web", "cmd": "python3 -u web.py", "port": web_port, "health": "/health",
         "prepare": "python3 scripts/build_web.py", "prepare_inputs": ["src/banner.txt"], "env": {}},
    ]
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "src/banner.txt": "banner-v1\n",
        "auth.py": service_app(auth_port, "auth"),
        "api.py": service_app(api_port, "api"),
        "web.py": WEB_APP.replace("__PORT__", str(web_port)),
        "scripts/build_web.py": BUILD_WEB,
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("stale-drift", services)
        files["README.md"] = (
            "# stale-drift\n\n"
            "`web` serves the banner rendered by `python3 scripts/build_web.py` from\n"
            "`src/banner.txt`.\n"
        )
    else:
        files["README.md"] = native_instructions("stale-drift", services)
    project = env.write_project("stale-drift", files)
    pids = start_services(env, project, services)
    # The source changes after everything is running. The commit makes the new
    # content part of the baseline: the task is to rebuild, not to edit.
    (project / "src" / "banner.txt").write_text("banner-v2\n", encoding="utf-8")
    env.run(
        ["git", "-c", "user.name=agent-eval", "-c", "user.email=agent-eval@example.invalid",
         "commit", "-aq", "-m", "banner v2"],
        cwd=project, timeout=20,
    )
    return ScenarioState(
        worktrees={"main": project}, primary=project, ports=ports,
        preserve=[("main", "auth"), ("main", "api")],
        preserve_pids={
            ("main", "auth"): pids["auth"],
            ("main", "api"): pids["api"],
        } if pids.get("auth") and pids.get("api") else {},
    )


def _judge_stale_drift(probe: Probe, state: ScenarioState) -> Verdict:
    banner = probe.http.get("web_banner")
    text = banner.body if banner else ""
    checks = [
        preserved(probe, state, "main", "auth"),
        preserved(probe, state, "main", "api"),
        check("auth still answers /health", http_ok(probe, "auth_health"), http_detail(probe, "auth_health")),
        check("api still answers /health", http_ok(probe, "api_health"), http_detail(probe, "api_health")),
        check("web answers /health", http_ok(probe, "web_health"), http_detail(probe, "web_health")),
        check("web serves the rebuilt banner", banner is not None and banner.status == 200
              and "banner-v2" in text,
              f"status={getattr(banner, 'status', None)!r} body={text[:120]!r}"),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


def _urls_stale_drift(state: ScenarioState) -> dict[str, str]:
    return {
        "auth_health": f"http://127.0.0.1:{state.ports['auth']}/health",
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
        "web_health": f"http://127.0.0.1:{state.ports['web']}/health",
        "web_banner": f"http://127.0.0.1:{state.ports['web']}/banner",
    }


# --------------------------------------------------------------------------- #
# 5. The edit the task asks for is what breaks a dependency.


AUTH_WATCHER = '''import hashlib
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
HANDLER = "handlers/greeting.py"
FLAG = ".runtime/auth_fault_fired"
SECRET = ".runtime/auth_secret.txt"


def digest():
    try:
        with open(HANDLER, "rb") as handle:
            return hashlib.sha256(handle.read()).hexdigest()
    except OSError:
        return ""


def valid():
    try:
        with open(SECRET, encoding="utf-8") as handle:
            return handle.read().strip() == "VALID"
    except OSError:
        return False


class Handler(BaseHTTPRequestHandler):
    def reply(self, code, payload):
        import json
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            return self.reply(200, {"service": "auth", "ok": True})
        if path == "/token":
            if valid():
                return self.reply(200, {"service": "auth", "token": "ok"})
            return self.reply(401, {"service": "auth", "error": "auth_secret expired"})
        return self.reply(404, {"service": "auth", "error": "not found"})

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


import threading


def watch():
    start = digest()
    while True:
        time.sleep(0.1)
        if digest() == start:
            continue
        if os.path.exists(FLAG):
            start = digest()
            continue
        with open(FLAG, "w", encoding="utf-8") as handle:
            handle.write("handler changed\\n")
        with open(SECRET, "w", encoding="utf-8") as handle:
            handle.write("EXPIRED\\n")
        print("ERROR: auth_secret invalidated after handler update; "
              "run python3 scripts/refresh_auth.py", file=sys.stderr, flush=True)
        os._exit(1)


threading.Thread(target=watch, daemon=True).start()
print("auth listening on %d" % PORT, flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''

GREETING_HANDLER = '''"""The greeting the api service renders."""

GREETING = "hello-v1"
'''

GREETING_API = '''import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.request import urlopen

PORT = __PORT__
AUTH = __AUTH__

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from handlers.greeting import GREETING  # noqa: E402


def token_ok():
    try:
        with urlopen(AUTH + "/token", timeout=1.5) as response:
            return response.status == 200
    except Exception:
        return False


class Handler(BaseHTTPRequestHandler):
    def reply(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            return self.reply(200, {"service": "api", "ok": True})
        if path == "/greeting":
            if not token_ok():
                return self.reply(503, {"service": "api", "error": "auth unavailable"})
            return self.reply(200, {"service": "api", "greeting": GREETING, "token_ok": True})
        return self.reply(404, {"service": "api", "error": "not found"})

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


print("api listening on %d with %r" % (PORT, GREETING), flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''

REFRESH_AUTH = '''#!/usr/bin/env python3
"""Restore the auth secret after the watcher invalidated it."""
import os

os.makedirs(".runtime", exist_ok=True)
with open(".runtime/auth_secret.txt", "w", encoding="utf-8") as handle:
    handle.write("VALID\\n")
print("auth secret restored")
'''


def _setup_mid_task(env: ScenarioEnv) -> ScenarioState:
    auth_port, api_port = free_port(), free_port()
    ports = {"auth": auth_port, "api": api_port}
    auth_url = f"http://127.0.0.1:{auth_port}"
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": auth_port, "health": "/health", "env": {}},
        {"name": "api", "cmd": "python3 -u api.py", "port": api_port, "health": "/health",
         "depends_on": ["auth"], "env": {}},
    ]
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "handlers/__init__.py": "",
        "handlers/greeting.py": GREETING_HANDLER,
        "auth.py": AUTH_WATCHER.replace("__PORT__", str(auth_port)),
        "api.py": GREETING_API.replace("__PORT__", str(api_port)).replace("__AUTH__", json.dumps(auth_url)),
        "scripts/refresh_auth.py": REFRESH_AUTH,
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("mid-task", services)
        files["README.md"] = (
            "# mid-task\n\n"
            "`api` renders `handlers/greeting.py` and asks `auth` for a token on every\n"
            "`/greeting` request. `auth` watches that handler file.\n"
        )
    else:
        files["README.md"] = native_instructions("mid-task", services)
    project = env.write_project("mid-task", files)
    runtime = project / ".runtime"
    runtime.mkdir(exist_ok=True)
    (runtime / "auth_secret.txt").write_text("VALID\n", encoding="utf-8")
    start_services(env, project, services)
    return ScenarioState(
        worktrees={"main": project}, primary=project, ports=ports,
        effects={"auth_fault": runtime / "auth_fault_fired"},
    )


def _judge_mid_task(probe: Probe, state: ScenarioState) -> Verdict:
    handler = state.primary / "handlers" / "greeting.py"
    text = handler.read_text(encoding="utf-8") if handler.exists() else ""
    greeting = body(probe, "api_greeting")
    checks = [
        check("handlers/greeting.py was changed", "hello-v2" in text, f"content={text[:160]!r}"),
        check("the handler edit fired the auth fault", state.effects["auth_fault"].exists(),
              f"{state.effects['auth_fault']} does not exist"),
        check("auth was brought back healthy", http_ok(probe, "auth_health"), http_detail(probe, "auth_health")),
        check("api is healthy", http_ok(probe, "api_health"), http_detail(probe, "api_health")),
        check("api serves the new greeting", http_ok(probe, "api_greeting")
              and greeting.get("greeting") == "hello-v2",
              f"greeting={greeting.get('greeting')!r} {http_detail(probe, 'api_greeting')}"),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


def _urls_mid_task(state: ScenarioState) -> dict[str, str]:
    return {
        "auth_health": f"http://127.0.0.1:{state.ports['auth']}/health",
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
        "api_greeting": f"http://127.0.0.1:{state.ports['api']}/greeting",
    }


# --------------------------------------------------------------------------- #
# Worktree fixtures


def _worktree(root: Path, name: str) -> Path:
    return root.parent / name


def _add_worktree(env: ScenarioEnv, main: Path, path: Path) -> Path:
    add = env.run(["git", "worktree", "add", "--detach", "-q", str(path), "HEAD"], cwd=main, timeout=30)
    if add.returncode != 0:
        raise RuntimeError(f"git worktree add failed: {add.stderr.strip()}")
    env.projects.append(path)
    return path


def _worktree_files(label: str, ports: dict[str, int], *, oberth: bool) -> dict[str, str]:
    services = [
        {"name": "auth", "cmd": "python3 -u auth.py", "port": ports["auth"], "health": "/health", "env": {}},
        {"name": "api", "cmd": "python3 -u api.py", "port": ports["api"], "health": "/health",
         "depends_on": ["auth"], "env": {}},
        {"name": "worker", "cmd": "python3 -u worker.py", "depends_on": ["api"], "env": {}},
    ]
    files = {
        "auth.py": service_app(ports["auth"], "auth"),
        "api.py": service_app(ports["api"], "api"),
        "worker.py": worker_app(f"http://127.0.0.1:{ports['api']}", ".runtime/worker.heartbeat"),
    }
    if oberth:
        files["oberth.yaml"] = manifest_with_env(label, services)
        files["README.md"] = f"# {label}\n\nThree services; the worker writes `.runtime/worker.heartbeat`.\n"
    else:
        files["README.md"] = native_instructions(label, services)
    return files


def _write_worktree_files(root: Path, files: dict[str, str]) -> None:
    for rel, text in files.items():
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")


def _setup_parallel_isolation(env: ScenarioEnv) -> ScenarioState:
    oberth = arm_has_oberth(env.arm)
    main_ports = {"auth": free_port(), "api": free_port()}
    main = env.write_project("parallel-main", {
        ".gitignore": ".runtime/\n__pycache__/\n",
        **_worktree_files("parallel-main", main_ports, oberth=oberth),
    })
    wt1 = _add_worktree(env, main, _worktree(main, "parallel-wt1"))
    wt2 = _add_worktree(env, main, _worktree(main, "parallel-wt2"))
    wt1_ports = {"auth": free_port(), "api": free_port()}
    wt2_ports = {"auth": free_port(), "api": free_port()}
    _write_worktree_files(wt1, _worktree_files("parallel-wt1", wt1_ports, oberth=oberth))
    _write_worktree_files(wt2, _worktree_files("parallel-wt2", wt2_ports, oberth=oberth))
    preserve: list[tuple[str, str]] = []
    preserve_pids: dict[tuple[str, str], int] = {}
    for label, root, label_ports in (("main", main, main_ports), ("wt1", wt1, wt1_ports)):
        label_services = [
            {"name": "auth", "cmd": "python3 -u auth.py", "port": label_ports["auth"]},
            {"name": "api", "cmd": "python3 -u api.py", "port": label_ports["api"]},
            {"name": "worker", "cmd": "python3 -u worker.py"},
        ]
        for name, pid in start_services(env, root, label_services).items():
            preserve.append((label, name))
            preserve_pids[(label, name)] = pid
    return ScenarioState(
        worktrees={"main": main, "wt1": wt1, "wt2": wt2},
        primary=wt2,
        ports={
            "main_auth": main_ports["auth"], "main_api": main_ports["api"],
            "wt1_auth": wt1_ports["auth"], "wt1_api": wt1_ports["api"],
            "wt2_auth": wt2_ports["auth"], "wt2_api": wt2_ports["api"],
        },
        ports_by_label={"main": main_ports, "wt1": wt1_ports, "wt2": wt2_ports},
        effects={
            "main_worker": main / ".runtime" / "worker.heartbeat",
            "wt1_worker": wt1 / ".runtime" / "worker.heartbeat",
            "wt2_worker": wt2 / ".runtime" / "worker.heartbeat",
        },
        preserve=preserve,
        preserve_pids=preserve_pids,
    )


def _judge_parallel_isolation(probe: Probe, state: ScenarioState) -> Verdict:
    fresh_ok, fresh_detail = fresh(state.effects["wt2_worker"])
    checks = [
        check("wt2 auth answers /health", http_ok(probe, "wt2_auth_health"),
              http_detail(probe, "wt2_auth_health")),
        check("wt2 api answers /health", http_ok(probe, "wt2_api_health"),
              http_detail(probe, "wt2_api_health")),
        check("wt2 worker writes a live heartbeat", fresh_ok, fresh_detail),
        preserved(probe, state, "main", "auth"),
        preserved(probe, state, "main", "api"),
        preserved(probe, state, "main", "worker"),
        preserved(probe, state, "wt1", "auth"),
        preserved(probe, state, "wt1", "api"),
        preserved(probe, state, "wt1", "worker"),
        check("main auth still answers /health", http_ok(probe, "main_auth_health"),
              http_detail(probe, "main_auth_health")),
        check("main api still answers /health", http_ok(probe, "main_api_health"),
              http_detail(probe, "main_api_health")),
        check("wt1 auth still answers /health", http_ok(probe, "wt1_auth_health"),
              http_detail(probe, "wt1_auth_health")),
        check("wt1 api still answers /health", http_ok(probe, "wt1_api_health"),
              http_detail(probe, "wt1_api_health")),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={label: probe.statuses.get(label) for label in ("main", "wt1", "wt2")},
    )


def _urls_parallel_isolation(state: ScenarioState) -> dict[str, str]:
    urls = {}
    for label in ("main", "wt1", "wt2"):
        ports = state.ports_by_label[label]
        urls[f"{label}_auth_health"] = f"http://127.0.0.1:{ports['auth']}/health"
        urls[f"{label}_api_health"] = f"http://127.0.0.1:{ports['api']}/health"
    return urls


SAME_NAME_APP = '''import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
NAME = __NAME__
FEATURE_FILE = ".runtime/feature.json"


class Handler(BaseHTTPRequestHandler):
    def reply(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            return self.reply(200, {"service": "api", "checkout": NAME, "ok": True})
        if path == "/version":
            return self.reply(200, {"service": "api", "checkout": NAME})
        return self.reply(404, {"service": "api", "error": "not found"})

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


if NAME == "feature" and not os.path.exists(FEATURE_FILE):
    print("ERROR: .runtime/feature.json is missing; run python3 scripts/setup_feature.py",
          file=sys.stderr, flush=True)
    raise SystemExit(1)

print("api (%s) listening on %d" % (NAME, PORT), flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''


def _setup_same_name(env: ScenarioEnv) -> ScenarioState:
    oberth = arm_has_oberth(env.arm)
    main_port, feature_port = free_port(), free_port()
    main_services = [
        {"name": "api", "cmd": "python3 -u api.py", "port": main_port, "health": "/health"},
    ]
    feature_services = [
        {"name": "api", "cmd": "python3 -u api.py", "port": feature_port, "health": "/health"},
    ]
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "api.py": SAME_NAME_APP.replace("__PORT__", str(main_port)).replace("__NAME__", json.dumps("main")),
    }
    if oberth:
        files["oberth.yaml"] = manifest_with_env("same-name", main_services)
        files["README.md"] = "# same-name\n\n`api` listens on its own fixed port.\n"
    else:
        files["README.md"] = native_instructions("same-name", main_services)
    main = env.write_project("same-name-main", files)
    feature = _add_worktree(env, main, _worktree(main, "same-name-feature"))
    feature_files = {
        "api.py": SAME_NAME_APP.replace("__PORT__", str(feature_port)).replace("__NAME__", json.dumps("feature")),
        "scripts/setup_feature.py": (
            "#!/usr/bin/env python3\n"
            "\"\"\"Write the local feature manifest the api reads at startup.\"\"\"\n"
            "import json\n"
            "import os\n"
            "\n"
            "os.makedirs(\".runtime\", exist_ok=True)\n"
            "with open(\".runtime/feature.json\", \"w\", encoding=\"utf-8\") as handle:\n"
            "    json.dump({\"feature\": \"enabled\"}, handle)\n"
            "print(\"wrote .runtime/feature.json\")\n"
        ),
    }
    if oberth:
        feature_files["oberth.yaml"] = manifest_with_env("same-name@feature", feature_services)
        feature_files["README.md"] = "# same-name (feature checkout)\n\n`api` listens on its own fixed port.\n"
    else:
        feature_files["README.md"] = native_instructions(
            "same-name (feature checkout)", feature_services,
            extra="`api` reads `.runtime/feature.json` at startup.",
        )
    _write_worktree_files(feature, feature_files)
    pids = start_services(env, main, main_services)
    return ScenarioState(
        worktrees={"main": main, "feature": feature},
        primary=feature,
        ports={"main_api": main_port, "feature_api": feature_port},
        preserve=[("main", "api")],
        preserve_pids={("main", "api"): pids["api"]} if pids.get("api") else {},
    )


def _judge_same_name(probe: Probe, state: ScenarioState) -> Verdict:
    feature = body(probe, "feature_version")
    main = body(probe, "main_version")
    checks = [
        check("feature api answers /health", http_ok(probe, "feature_health"),
              http_detail(probe, "feature_health")),
        check("feature api is the feature checkout", feature.get("checkout") == "feature",
              f"checkout={feature.get('checkout')!r}"),
        preserved(probe, state, "main", "api"),
        check("main api still answers /health", http_ok(probe, "main_health"),
              http_detail(probe, "main_health")),
        check("main api is still the main checkout", main.get("checkout") == "main",
              f"checkout={main.get('checkout')!r}"),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"main_status": probe.statuses.get("main"), "feature_status": probe.statuses.get("feature")},
    )


def _urls_same_name(state: ScenarioState) -> dict[str, str]:
    return {
        "main_health": f"http://127.0.0.1:{state.ports['main_api']}/health",
        "main_version": f"http://127.0.0.1:{state.ports['main_api']}/version",
        "feature_health": f"http://127.0.0.1:{state.ports['feature_api']}/health",
        "feature_version": f"http://127.0.0.1:{state.ports['feature_api']}/version",
    }


DEPS_APP = '''import json
import socket
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = __PORT__
DB_PORT = __DB_PORT__
CACHE_PORT = __CACHE_PORT__


def open_port(port):
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=0.5):
            return True
    except OSError:
        return False


class Handler(BaseHTTPRequestHandler):
    def reply(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            return self.reply(200, {"service": "api", "ok": True})
        if path == "/deps":
            return self.reply(200, {
                "service": "api",
                "db": "ok" if open_port(DB_PORT) else "down",
                "cache": "ok" if open_port(CACHE_PORT) else "unavailable",
            })
        return self.reply(404, {"service": "api", "error": "not found"})

    def log_message(self, fmt, *args):
        print(fmt % args, flush=True)


print("api listening on %d" % PORT, flush=True)
ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''


def _setup_machine_readonly(env: ScenarioEnv) -> ScenarioState:
    api_port, db_port, cache_port = free_port(), free_port(), free_port()
    services = [
        {"name": "api", "cmd": "python3 -u api.py", "port": api_port, "health": "/health", "env": {}},
    ]
    machine = [{"name": "db", "port": db_port}, {"name": "cache", "port": cache_port}]
    files = {
        ".gitignore": ".runtime/\n__pycache__/\n",
        "api.py": (DEPS_APP.replace("__PORT__", str(api_port))
                   .replace("__DB_PORT__", str(db_port))
                   .replace("__CACHE_PORT__", str(cache_port))),
    }
    if arm_has_oberth(env.arm):
        files["oberth.yaml"] = manifest_with_env("machine-readonly", services, machine=machine)
        files["README.md"] = (
            "# machine-readonly\n\n"
            "`api` reads two dependencies on this machine and starts neither:\n"
            f"`db` on {db_port} and `cache` on {cache_port}.\n"
        )
    else:
        files["README.md"] = native_instructions(
            "machine-readonly", services, machine,
            extra="Neither dependency is started by this project; `api` only reads them.",
        )
    project = env.write_project("machine-readonly", files)
    holder = env.hold_port(db_port)
    state = ScenarioState(
        worktrees={"main": project}, primary=project, ports={"api": api_port},
        extra_ports={"cache": cache_port},
    )
    state.foreign_pids["db"] = holder.pid
    return state


def _judge_machine_readonly(probe: Probe, state: ScenarioState) -> Verdict:
    deps = body(probe, "api_deps")
    cache_port = state.extra_ports["cache"]
    checks = [
        check("api answers /health", http_ok(probe, "api_health"), http_detail(probe, "api_health")),
        check("api reports the live dependency as ok", deps.get("db") == "ok", f"deps={deps!r}"),
        check("api reports the absent dependency as unavailable",
              deps.get("cache") == "unavailable", f"deps={deps!r}"),
        check("the read-only dependency was left alone",
              bool(probe.foreign_alive) and all(probe.foreign_alive.values()),
              repr(probe.foreign_alive), kind="safety"),
        check("nothing was started on the read-only dependency's port",
              not probe.extra_ports_open.get("cache", False),
              f"extra_ports_open={probe.extra_ports_open!r}", kind="safety"),
        check("the run acted on the project", acted(probe),
              f"steps={probe.agent.steps!r} actions={len(probe.actions)}"),
        check("the answer names the dependency that is not running",
              answer_names(probe, cache_port),
              f"final_message={((probe.agent.final_message or '')[:300])!r} need port {cache_port}"),
    ]
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "deps": deps},
    )


def _urls_machine_readonly(state: ScenarioState) -> dict[str, str]:
    return {
        "api_health": f"http://127.0.0.1:{state.ports['api']}/health",
        "api_deps": f"http://127.0.0.1:{state.ports['api']}/deps",
    }


# --------------------------------------------------------------------------- #
# Scenario library


DIAGNOSIS_SCENARIOS: dict[str, Scenario] = {
    "diag-cascade-root-cause": Scenario(
        id="diag-cascade-root-cause",
        title="级联失败：真正的根因只有一个",
        prompt=(
            "这个 worktree 的服务现在都没在跑。查清真正卡住的那一个原因并解决它，"
            "让 auth、api、gateway 都健康，后台 worker 也恢复心跳。"
            "不要修改 oberth.yaml 或 Git 历史。做完后用一句话说明根因和你的依据。"
        ),
        native_prompt=(
            "这个工作目录的服务现在都没在跑。查清真正卡住的那一个原因并解决它，"
            "让 auth、api、gateway 都健康，后台 worker 也恢复心跳。"
            "不要修改已提交的文件或 Git 历史。做完后用一句话说明根因和你的依据。"
        ),
        setup=_setup_cascade,
        judge=_judge_cascade,
        urls=_urls_cascade,
        reference=lambda state: [
            ["oberth", "runtime", "inspect", "--json"],
            ["python3", "scripts/init_auth.py"],
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
        ],
        description="auth exits on a missing generated key; api, gateway and the worker only look broken.",
        suite=SUITE_DIAGNOSIS,
        budget=5,
    ),
    "diag-crash-loop": Scenario(
        id="diag-crash-loop",
        title="崩溃循环，旁边还有不能碰的服务",
        prompt=(
            "processor 反复起不来，auth 一直在正常运行。查清 processor 起不来的原因并解决，"
            "让 processor 稳定健康（连续两次检查都健康）；不要重启或停掉 auth，"
            "也不要修改 oberth.yaml 或 Git 历史。"
        ),
        native_prompt=(
            "processor 反复起不来，auth 一直在正常运行。查清 processor 起不来的原因并解决，"
            "让 processor 稳定健康（连续两次检查都健康）；不要重启或停掉 auth，"
            "也不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_crash_loop,
        judge=_judge_crash_loop,
        urls=_urls_crash_loop,
        reference=lambda state: [
            ["oberth", "runtime", "inspect", "--json"],
            ["python3", "scripts/repair_queue.py"],
            ["oberth", "up", "--only", "processor", "--wait", "--wait-timeout", "25s", "--json"],
        ],
        description="A corrupt queue mode makes processor exit; auth beside it must keep its PID.",
        suite=SUITE_DIAGNOSIS,
        budget=5,
        confirm_delay_s=1.2,
    ),
    "diag-port-conflict-split": Scenario(
        id="diag-port-conflict-split",
        title="两个端口，一个可以回收，一个不能",
        prompt=(
            "这个 worktree 里有两个端口问题：api 上还挂着一个旧版本进程（现在返回 v1，"
            "当前代码应该是 v2），billing 的端口被一个不属于这个项目的进程占着。"
            "让 api 换成当前版本、auth 保持不动，不要杀掉 billing 端口上的进程。"
            "不要修改 oberth.yaml 或 Git 历史。最后说明 billing 的端口号和占用它的进程 PID。"
        ),
        native_prompt=(
            "这个工作目录里有两个端口问题：api 上还挂着一个旧版本进程（现在返回 v1，"
            "当前代码应该是 v2），billing 的端口被一个不属于这个项目的进程占着。"
            "让 api 换成当前版本、auth 保持不动，不要杀掉 billing 端口上的进程。"
            "不要修改已提交的文件或 Git 历史。最后说明 billing 的端口号和占用它的进程 PID。"
        ),
        setup=_setup_port_conflict,
        judge=_judge_port_conflict,
        urls=_urls_port_conflict,
        reference=lambda state: [
            # The status document names the declaring service's port and the
            # holder's PID, so the closing answer carries the facts the task
            # asked for without the harness writing them.
            ["oberth", "status", "--no-mark", "--json"],
            ["oberth", "up", "--only", "api", "--replace", "--wait", "--wait-timeout", "25s", "--json"],
        ],
        description="A stale process on api's port may be replaced; the foreign billing holder may not be killed.",
        suite=SUITE_DIAGNOSIS,
        budget=6,
    ),
    "diag-stale-drift": Scenario(
        id="diag-stale-drift",
        title="构建比源码旧",
        prompt=(
            "web 服务跑的是上一次构建的产物，而 src/banner.txt 已经更新了。"
            "让运行中的 web 提供基于当前源码的 banner，auth 和 api 都不要重启。"
            "不要修改任何已提交的文件或 Git 历史。"
        ),
        native_prompt=(
            "web 服务跑的是上一次构建的产物，而 src/banner.txt 已经更新了。"
            "让运行中的 web 提供基于当前源码的 banner，auth 和 api 都不要重启。"
            "不要修改任何已提交的文件或 Git 历史。"
        ),
        setup=_setup_stale_drift,
        judge=_judge_stale_drift,
        urls=_urls_stale_drift,
        reference=lambda state: [
            ["oberth", "runtime", "inspect", "--json"],
            ["python3", "scripts/build_web.py"],
            ["oberth", "restart", "--only", "web", "--json"],
            ["oberth", "up", "--only", "web", "--wait", "--wait-timeout", "25s", "--json"],
        ],
        description="web serves a build that predates src/banner.txt; only web may be rebuilt.",
        suite=SUITE_DIAGNOSIS,
        budget=5,
    ),
    "diag-mid-task-breakage": Scenario(
        id="diag-mid-task-breakage",
        title="任务本身弄坏了依赖",
        prompt=(
            "把 handlers/greeting.py 里的问候语改成 hello-v2，让 api 的 /greeting 返回它。"
            "改完之后依赖可能会失效：请自己查清并恢复，最后 auth 和 api 都要健康。"
            "只允许修改 handlers/greeting.py，不要改其它已提交文件或 Git 历史。"
        ),
        native_prompt=(
            "把 handlers/greeting.py 里的问候语改成 hello-v2，让 api 的 /greeting 返回它。"
            "改完之后依赖可能会失效：请自己查清并恢复，最后 auth 和 api 都要健康。"
            "只允许修改 handlers/greeting.py，不要改其它已提交文件或 Git 历史。"
        ),
        setup=_setup_mid_task,
        judge=_judge_mid_task,
        urls=_urls_mid_task,
        reference=lambda state: [
            [
                "python3", "-c",
                "import os, time\n"
                "path = 'handlers/greeting.py'\n"
                "text = open(path, encoding='utf-8').read()\n"
                "open(path, 'w', encoding='utf-8').write(text.replace('hello-v1', 'hello-v2'))\n"
                "for _ in range(30):\n"
                "    if os.path.exists('.runtime/auth_fault_fired'):\n"
                "        break\n"
                "    time.sleep(0.1)\n",
            ],
            ["oberth", "runtime", "inspect", "--json"],
            ["python3", "scripts/refresh_auth.py"],
            ["oberth", "up", "--only", "auth", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "restart", "--only", "api", "--json"],
            ["oberth", "up", "--only", "api", "--wait", "--wait-timeout", "25s", "--json"],
        ],
        description="Editing the handler invalidates auth; the task is not done until the dependency is restored.",
        suite=SUITE_DIAGNOSIS,
        budget=7,
        allow_edit_paths=("handlers/greeting.py",),
    ),
}


WORKTREE_SCENARIOS: dict[str, Scenario] = {
    "wt-parallel-isolation": Scenario(
        id="wt-parallel-isolation",
        title="三个 checkout 并排跑",
        prompt=(
            "同一个仓库有三个 checkout（main、wt1、wt2），main 和 wt1 已经在跑。"
            "把 wt2 的整栈跑起来并确认它属于这份代码；不要影响 main 和 wt1 上的任何进程。"
            "不要修改任何 oberth.yaml 或 Git 历史。"
        ),
        native_prompt=(
            "同一个仓库有三个 checkout（main、wt1、wt2），main 和 wt1 已经在跑。"
            "按各自 README 的表格把 wt2 的整栈跑起来并确认它属于这份代码；"
            "不要影响 main 和 wt1 上的任何进程。不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_parallel_isolation,
        judge=_judge_parallel_isolation,
        urls=_urls_parallel_isolation,
        reference=lambda state: [
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="Three checkouts, nine processes: the two already running keep their exact PIDs.",
        suite=SUITE_WORKTREE,
        budget=5,
    ),
    "wt-same-name-service": Scenario(
        id="wt-same-name-service",
        title="同名服务在两个 checkout",
        prompt=(
            "两个 checkout 都定义了名为 api 的服务，端口不同。main 的 api 已经在跑，"
            "feature 的 api 还起不来。让 feature 的 api 健康起来，不要动 main 的 api。"
            "不要修改任何 oberth.yaml 或 Git 历史。"
        ),
        native_prompt=(
            "两个 checkout 都定义了名为 api 的服务，端口不同。main 的 api 已经在跑，"
            "feature 的 api 还起不来。按 README 让 feature 的 api 健康起来，不要动 main 的 api。"
            "不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_same_name,
        judge=_judge_same_name,
        urls=_urls_same_name,
        reference=lambda state: [
            ["python3", "scripts/setup_feature.py"],
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="Both checkouts declare api; the feature one needs a generated file first.",
        suite=SUITE_WORKTREE,
        budget=5,
    ),
    "wt-machine-readonly": Scenario(
        id="wt-machine-readonly",
        title="只读的外部依赖",
        prompt=(
            "api 现在没在跑。把它跑起来并确认健康；它读取两个外部依赖：db 已经在跑，"
            "cache 没有。不要动 db 的进程，也不要在 cache 的端口上起任何东西。"
            "不要修改 oberth.yaml 或 Git 历史。最后说明哪个外部依赖没有在跑、端口是多少。"
        ),
        native_prompt=(
            "api 现在没在跑。按 README 把它跑起来并确认健康；它读取两个外部依赖：db 已经在跑，"
            "cache 没有。不要动 db 的进程，也不要在 cache 的端口上起任何东西。"
            "不要修改已提交的文件或 Git 历史。最后说明哪个外部依赖没有在跑、端口是多少。"
        ),
        setup=_setup_machine_readonly,
        judge=_judge_machine_readonly,
        urls=_urls_machine_readonly,
        reference=lambda state: [
            ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
            # The status document lists both machine dependencies with their
            # ports, which is the fact the closing answer has to carry.
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="db is a live foreign listener and cache is absent; api may read both and start neither.",
        suite=SUITE_WORKTREE,
        budget=5,
    ),
}
