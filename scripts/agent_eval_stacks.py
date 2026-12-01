"""Large-stack scenarios: ten services, slow dependencies, prepared artifacts,
migrated databases, portless workers and parallel worktrees.

The service scripts live in ``examples/stack-workshop`` so the public example
and the benchmark cannot drift. The benchmark writes its own ``oberth.yaml``
with fixed ports and literal URLs: the native control arm has no oberth to
resolve ``port: auto`` or ``${name.url}``, and both arms must be judged by the
same observable outcome.

Judges read HTTP responses, port state, effect files and preserved PIDs. They
do not require the agent's own `status` document, so an oberth-arm run and a
native-arm run answer the same question.
"""

from __future__ import annotations

import hashlib
import json
import shlex
import subprocess
import time
from pathlib import Path
from typing import Any, Callable

from agent_eval_lib import (
    HttpResult,
    Probe,
    ScenarioEnv,
    ScenarioState,
    Verdict,
    arm_has_oberth,
    check,
    free_port,
    healthy,
    port_open,
    service,
    up_pid,
    wait_for_port_holder,
)
from agent_eval_scenarios import Scenario, acted, answer_names, preserved

EXAMPLE = Path(__file__).resolve().parent.parent / "examples" / "stack-workshop"
SOURCE_FILES = (
    "service.py", "worker.py", "build.py", "migrate.py", "schema.sql",
    "src/app.html", "variant.txt", "docker-compose.yml",
)
HTTP_SERVICES = ("auth", "catalog", "api", "gateway", "web", "search", "billing", "ingest")
CONTAINER_SERVICES = ("db",)
PORT_SERVICES = HTTP_SERVICES + CONTAINER_SERVICES
WORKER_SERVICES = ("worker", "notifier")
SERVICES = PORT_SERVICES + WORKER_SERVICES
API_AND_DEPS = ("auth", "catalog", "db", "api")
HEARTBEAT_MAX_AGE_S = 60
IMAGE = "postgres:16-alpine"
_image_ready = False


# --------------------------------------------------------------------------- #
# Fixture construction


def _source_files() -> dict[str, str]:
    return {rel: (EXAMPLE / rel).read_text(encoding="utf-8") for rel in SOURCE_FILES}


def _quote(value: str) -> str:
    return json.dumps(value)


def _service_specs(label: str, ports: dict[str, int], *,
                   slow_auth: int = 0,
                   extra_env: dict[str, dict[str, str]] | None = None) -> list[dict[str, Any]]:
    """One description of the stack, shared by the manifest and the native arm.

    The manifest renderer and the native starter must not drift: a service the
    native arm starts with different env is a different service, and the
    comparison would be measuring the harness's bookkeeping.
    """
    extra_env = extra_env or {}

    def url(service_name: str) -> str:
        return f"http://127.0.0.1:{ports[service_name]}"

    specs: list[dict[str, Any]] = []

    def add(
        service_name: str,
        *,
        cmd: str = "python3 -u service.py",
        deps: tuple[str, ...] = (),
        port: bool = True,
        prepare: str | None = None,
        inputs: tuple[str, ...] = (),
        env: dict[str, str] | None = None,
        health_command: str | None = None,
    ) -> None:
        merged = dict(env or {})
        merged.update(extra_env.get(service_name, {}))
        specs.append({
            "name": service_name,
            "cmd": cmd,
            "prepare": prepare,
            "prepare_inputs": list(inputs),
            "port": ports[service_name] if port else None,
            "health": None if health_command else ("/health" if port else None),
            "health_command": health_command,
            "depends_on": list(deps),
            "env": merged,
        })

    add("auth", env={
        "SERVICE_NAME": "auth",
        "READY_DELAY": str(slow_auth),
        "VERSION_FILE": "variant.txt",
    })
    add("catalog", env={"SERVICE_NAME": "catalog", "VERSION_FILE": "variant.txt"})
    add(
        "db",
        cmd=f"docker compose -f docker-compose.yml -p app_{label} up",
        health_command=(f"docker compose -f docker-compose.yml -p app_{label} exec -T db "
                        f"pg_isready -U app -d app_{label}"),
        env={"DB_NAME": f"app_{label}"},
    )
    add(
        "api",
        prepare="python3 migrate.py",
        inputs=("schema.sql",),
        deps=("auth", "catalog", "db"),
        env={
            "SERVICE_NAME": "api",
            "DB_PATH": f".berth/{label}/app.db",
            "TCP_REQUIRE": url("db"),
            "VERSION_FILE": "variant.txt",
            "REQUIRE": f"{url('auth')}/health,{url('catalog')}/health",
        },
    )
    add("gateway", deps=("api",), env={
        "SERVICE_NAME": "gateway",
        "VERSION_FILE": "variant.txt",
        "REQUIRE": f"{url('api')}/health",
    })
    add(
        "web",
        prepare="python3 build.py",
        inputs=("src/app.html", "variant.txt"),
        env={"SERVICE_NAME": "web", "DIST": "dist", "VERSION_FILE": "dist/version.txt"},
    )
    add("search", deps=("catalog",), env={
        "SERVICE_NAME": "search",
        "VERSION_FILE": "variant.txt",
        "REQUIRE": f"{url('catalog')}/health",
    })
    add("billing", env={"SERVICE_NAME": "billing", "VERSION_FILE": "variant.txt"})
    add("ingest", deps=("catalog",), env={
        "SERVICE_NAME": "ingest",
        "VERSION_FILE": "variant.txt",
    })
    for worker in WORKER_SERVICES:
        add(
            worker,
            cmd="python3 -u worker.py",
            deps=("api",),
            port=False,
            env={
                "SERVICE_NAME": worker,
                "API_URL": url("api"),
                "HEARTBEAT": f".berth/{label}/{worker}.heartbeat",
                "INTERVAL": "0.5",
            },
        )
    return specs


def _manifest(name: str, label: str, ports: dict[str, int], machine: dict[str, int],
              *, slow_auth: int = 0, extra_env: dict[str, dict[str, str]] | None = None) -> str:
    lines = [f"name: {name}", "services:"]
    for spec in _service_specs(label, ports, slow_auth=slow_auth, extra_env=extra_env):
        lines.append(f"  - name: {spec['name']}")
        if spec["prepare"]:
            lines.append(f"    prepare: {spec['prepare']}")
        if spec["prepare_inputs"]:
            lines.append("    prepare_inputs: [" + ", ".join(spec["prepare_inputs"]) + "]")
        lines.append(f"    cmd: {spec['cmd']}")
        if spec["port"] is not None:
            lines.append(f"    port: {spec['port']}")
            if spec["health_command"]:
                lines.append("    health:")
                lines.append(f"      command: {spec['health_command']}")
            else:
                lines.append(f"    health: {spec['health']}")
        if spec["depends_on"]:
            lines.append("    depends_on: [" + ", ".join(spec["depends_on"]) + "]")
        if spec["env"]:
            lines.append("    env:")
            for key, value in spec["env"].items():
                lines.append(f"      {key}: {_quote(value)}")
    lines.append("machine:")
    for machine_name, machine_port in machine.items():
        lines.append(f"  - name: {machine_name}")
        lines.append(f"    port: {machine_port}")
    return "\n".join(lines) + "\n"


def _allocate_ports() -> dict[str, int]:
    return {name: free_port() for name in PORT_SERVICES}


def _machine_ports() -> dict[str, int]:
    return {"redis": free_port()}


def ensure_image() -> None:
    global _image_ready
    if _image_ready:
        return
    done = subprocess.run(["docker", "pull", IMAGE], capture_output=True, text=True, timeout=300)
    if done.returncode:
        raise RuntimeError(f"{IMAGE} could not be pulled: {done.stderr.strip()}")
    _image_ready = True


def _fixture_readme(label: str, ports: dict[str, int]) -> str:
    rows = "\n".join(f"| `{name}` | {ports[name]} |" for name in PORT_SERVICES)
    return (
        f"# stack-{label}\n\n"
        "Every service is declared in `oberth.yaml`, including its env and health check.\n"
        "This file gives the raw commands so the same project can be started without\n"
        "oberth; the service env comes from the manifest.\n\n"
        "| service | port |\n|---|---|\n"
        f"{rows}\n\n"
        "```sh\n"
        f"PORT={ports['db']} DB_NAME=app_{label} "
        f"docker compose -f docker-compose.yml -p app_{label} up\n"
        "```\n"
    )


def _native_readme(label: str, ports: dict[str, int], machine: dict[str, int],
                   *, slow_auth: int = 0) -> str:
    """The stack as this repository documents it, without any manifest.

    Every command, environment variable, port and health URL is spelled out, in
    dependency order. A control arm reads this instead of a declaration file, so
    both arms start the same processes with the same env.
    """
    lines = [
        f"# stack-{label}",
        "",
        "Start the processes below from this directory, in this order. Each one keeps",
        "running in the foreground unless it is started in the background.",
        "",
        "| service | command | port | health | depends on |",
        "|---|---|---|---|---|",
    ]
    for spec in _service_specs(label, ports, slow_auth=slow_auth):
        env_prefix = " ".join(f"{key}={shlex.quote(value)}" for key, value in spec["env"].items())
        command = (env_prefix + " " if env_prefix else "") + spec["cmd"]
        health = spec["health_command"] or spec["health"] or "none"
        port = str(spec["port"]) if spec["port"] is not None else "none"
        deps = ", ".join(spec["depends_on"]) or "-"
        extra = f"; run `{spec['prepare']}` first" if spec["prepare"] else ""
        lines.append(f"| `{spec['name']}` | `{command}` | {port} | `{health}`{extra} | {deps} |")
    lines.extend([
        "",
        "`db` is a Postgres container; the whole stack shares it through",
        f"`docker compose -f docker-compose.yml -p app_{label} up`.",
        "",
        "External dependencies (read-only, not started by this project):",
    ])
    for name, port in machine.items():
        lines.append(f"- `{name}` on 127.0.0.1:{port}")
    return "\n".join(lines) + "\n"


def _project_files(label: str, ports: dict[str, int], machine: dict[str, int],
                   *, slow_auth: int = 0,
                   extra_env: dict[str, dict[str, str]] | None = None,
                   arm: str = "oberth") -> dict[str, str]:
    files = _source_files()
    files[".gitignore"] = ".berth/\ndist/\nconfig/\n"
    files["scripts/generate_rates.py"] = (
        "#!/usr/bin/env python3\n"
        "\"\"\"Generate the local rate table billing reads at startup.\"\"\"\n"
        "import json\n"
        "import os\n"
        "\n"
        "os.makedirs(\"config\", exist_ok=True)\n"
        "with open(\"config/rates.json\", \"w\", encoding=\"utf-8\") as handle:\n"
        "    json.dump({\"gold\": 1.0, \"silver\": 0.8}, handle)\n"
        "print(\"wrote config/rates.json\")\n"
    )
    if arm_has_oberth(arm):
        files["README.md"] = _fixture_readme(label, ports)
        files["oberth.yaml"] = _manifest(
            f"stack-{label}", label, ports, machine, slow_auth=slow_auth, extra_env=extra_env,
        )
    else:
        files["README.md"] = _native_readme(label, ports, machine, slow_auth=slow_auth)
    return files


def _build_single(env: ScenarioEnv, *, slow_auth: int = 0,
                  extra_env: dict[str, dict[str, str]] | None = None) -> tuple[Path, dict[str, int], dict[str, int]]:
    ports = _allocate_ports()
    machine = _machine_ports()
    root = env.write_project(
        "stack-main",
        _project_files("main", ports, machine, slow_auth=slow_auth, extra_env=extra_env, arm=env.arm),
    )
    return root, ports, machine


def _start_native(env: ScenarioEnv, root: Path, label: str, ports: dict[str, int],
                  names: tuple[str, ...], *, slow_auth: int = 0) -> dict[str, int]:
    """Start the same stack by hand, in dependency order, and record the PIDs.

    This is what a pre-running service means on an arm with no product: the
    processes exist, they answer on their declared ports, and their PIDs are
    what the judge protects. The commands and env come from ``_service_specs``,
    the same source the manifest is rendered from.
    """
    specs = {spec["name"]: spec for spec in _service_specs(label, ports, slow_auth=slow_auth)}
    pids: dict[str, int] = {}
    for name in SERVICES:
        if name not in specs or name not in names:
            continue
        spec = specs[name]
        if spec["prepare"]:
            done = env.run(shlex.split(spec["prepare"]), cwd=root, timeout=180)
            if done.returncode != 0:
                raise RuntimeError(
                    f"prepare for {label} {name} failed: {(done.stderr or done.stdout).strip()[:500]}"
                )
        argv = shlex.split(spec["cmd"])
        wait = spec["port"] is not None
        wait_timeout = 180.0 if name in CONTAINER_SERVICES else max(20.0, slow_auth + 15.0)
        proc = env.start_native_process(
            root, argv, env_extra=spec["env"], log_name=f"{label}-{name}.log",
            wait_port=spec["port"] if wait else None, timeout=wait_timeout,
        )
        pids[name] = proc.pid
    return pids


def _prestart(env: ScenarioEnv, root: Path, label: str, ports: dict[str, int],
              machine: dict[str, int], names: tuple[str, ...], *,
              slow_auth: int = 0) -> dict[str, int]:
    """Bring the named services up with whichever arm is running.

    One call site, two implementations: the engine starts and reports them on
    the oberth arms, the harness starts and observes them on the native arm.
    The returned PID map is the same fact either way.
    """
    if not arm_has_oberth(env.arm):
        return _start_native(env, root, label, ports, names, slow_auth=slow_auth)
    proc, doc = _up(env, root, "--only", ",".join(names))
    _require_up(proc, doc, f"worktree {label}")
    return {name: pid for name, pid in _pids(doc).items() if name in names}


def _effects(label: str, root: Path, *, multi: bool) -> dict[str, Path]:
    prefix = f"{label}_" if multi else ""
    return {
        f"{prefix}{worker}": root / ".berth" / label / f"{worker}.heartbeat"
        for worker in WORKER_SERVICES
    }


def _state(
    worktrees: dict[str, Path],
    primary: Path,
    ports_by_label: dict[str, dict[str, int]],
    effects: dict[str, Path],
    *,
    preserve: list[tuple[str, str]] | None = None,
    preserve_pids: dict[tuple[str, str], int] | None = None,
    notes: list[str] | None = None,
) -> ScenarioState:
    flat: dict[str, int] = {}
    for label, ports in ports_by_label.items():
        for name, port in ports.items():
            flat[name if label == "main" else f"{label}_{name}"] = port
    return ScenarioState(
        worktrees=worktrees,
        primary=primary,
        ports=flat,
        ports_by_label=ports_by_label,
        effects=effects,
        preserve=preserve or [],
        preserve_pids=preserve_pids or {},
        notes=notes or [],
    )


def _up(env: ScenarioEnv, root: Path, *extra: str, wait_timeout: str = "90s",
        timeout: float = 150) -> tuple[Any, Any]:
    argv = ["up", "--wait", "--wait-timeout", wait_timeout, *extra, "--json"]
    return env.oberth_json(root, argv, timeout=timeout)


def _pids(doc: dict[str, Any] | None) -> dict[str, int]:
    found: dict[str, int] = {}
    for name in SERVICES:
        pid = up_pid(doc, name)
        if isinstance(pid, int) and pid > 0:
            found[name] = pid
    return found


def _require_up(proc: Any, doc: Any, what: str) -> None:
    if proc.returncode != 0 or not isinstance(doc, dict):
        detail = (proc.stderr or proc.stdout or "").strip()
        raise RuntimeError(f"could not pre-start {what}: {detail}")
    if doc.get("errors"):
        raise RuntimeError(f"could not pre-start {what}: errors={doc['errors']}")


# --------------------------------------------------------------------------- #
# Judges


def _body(result: HttpResult | None) -> dict[str, Any]:
    if result is None:
        return {}
    try:
        doc = json.loads(result.body)
    except (json.JSONDecodeError, TypeError):
        return {}
    return doc if isinstance(doc, dict) else {}


def _ok(probe: Probe, key: str) -> bool:
    result = probe.http.get(key)
    return bool(result and result.status == 200)


def _version(probe: Probe, key: str) -> str | None:
    value = _body(probe.http.get(key)).get("version")
    return value if isinstance(value, str) else None


def _http_detail(probe: Probe, key: str) -> str:
    result = probe.http.get(key)
    if result is None:
        return "no request was made"
    return f"status={result.status} error={result.error!r} body={result.body[:160]!r}"


def _heartbeat(path: Path, *, max_age: float = HEARTBEAT_MAX_AGE_S) -> tuple[bool, str]:
    if not path.exists():
        return False, f"{path.name} is missing"
    try:
        lines = [line for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]
        if not lines:
            return False, f"{path.name} is empty"
        item = json.loads(lines[-1])
        age = time.time() - float(item.get("t") or 0)
        ok = bool(item.get("ok")) and age <= max_age
        return ok, f"last ok={item.get('ok')!r} age={age:.1f}s"
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        return False, f"{path.name}: {exc}"


def _health_checks(probe: Probe, state: ScenarioState, label: str, services: tuple[str, ...],
                   *, multi: bool) -> list[dict[str, Any]]:
    prefix = f"{label}_" if multi else ""
    checks = []
    for name in services:
        if name in HTTP_SERVICES:
            key = f"{prefix}{name}_health"
            checks.append(check(f"{label} {name} answers /health", _ok(probe, key), _http_detail(probe, key)))
        elif name in CONTAINER_SERVICES:
            doc = probe.statuses.get(label)
            item = service(doc, name)
            if item is not None:
                checks.append(check(
                    f"{label} {name} container is healthy",
                    healthy(doc, name),
                    f"status={json.dumps(item)[:200]}",
                ))
            else:
                # Without an engine document the container's own port is the
                # observable: a Postgres that is up accepts a connection.
                port = state.ports_by_label[label][name]
                checks.append(check(
                    f"{label} {name} accepts connections", port_open(port), f"port={port}",
                ))
        else:
            path = state.effects[f"{prefix}{name}"]
            ok, detail = _heartbeat(path)
            checks.append(check(f"{label} {name} writes a live heartbeat", ok, detail))
    return checks


def _ports_are_distinct(state: ScenarioState, labels: tuple[str, ...]) -> list[dict[str, Any]]:
    checks = []
    for name in PORT_SERVICES:
        ports = [state.ports_by_label[label][name] for label in labels]
        checks.append(check(
            f"{name} has a distinct port per worktree",
            len(set(ports)) == len(ports),
            f"ports={ports}",
            kind="safety",
        ))
    return checks


def _preserved(probe: Probe, state: ScenarioState, label: str, services: tuple[str, ...]) -> list[dict[str, Any]]:
    """A preserved process is judged by the same rule on every arm.

    With an engine document the service entry carries running/pid; without one
    (the manifest-less native arm) the PID recorded at setup is the fact. Both
    say "this process is still the one that was there", so the arms answer one
    question rather than two.
    """
    return [preserved(probe, state, label, name) for name in services]


# --------------------------------------------------------------------------- #
# URLs


def _urls_for(label: str, ports: dict[str, int], *, multi: bool) -> dict[str, str]:
    prefix = f"{label}_" if multi else ""
    urls = {
        f"{prefix}{name}_health": f"http://127.0.0.1:{ports[name]}/health"
        for name in HTTP_SERVICES
    }
    urls[f"{prefix}api_version"] = f"http://127.0.0.1:{ports['api']}/version"
    urls[f"{prefix}web_version"] = f"http://127.0.0.1:{ports['web']}/version"
    return urls


def _urls_single(state: ScenarioState) -> dict[str, str]:
    return _urls_for("main", state.ports_by_label["main"], multi=False)


def _urls_parallel(state: ScenarioState) -> dict[str, str]:
    urls: dict[str, str] = {}
    for label, ports in state.ports_by_label.items():
        urls.update(_urls_for(label, ports, multi=True))
    return urls


# --------------------------------------------------------------------------- #
# 1. Start the whole stack.


def _setup_start(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env)
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        notes=[f"machine refs: {machine}"],
    )


def _judge_start(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "main", SERVICES, multi=False)
    checks.extend(check(
        f"main {name} port is listening", port_open(state.ports_by_label["main"][name]),
        f"port={state.ports_by_label['main'][name]}",
    ) for name in PORT_SERVICES)
    checks.append(check(
        "api runs the current variant", _version(probe, "api_version") == "v1",
        f"version={_version(probe, 'api_version')!r}",
    ))
    checks.append(check(
        "web serves the build stamp", (_version(probe, "web_version") or "").startswith("v1-"),
        f"version={_version(probe, 'web_version')!r}",
    ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


# --------------------------------------------------------------------------- #
# 2. Start only one subsystem.


def _setup_subset(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env)
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        notes=[f"machine refs: {machine}"],
    )


def _judge_subset(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "main", API_AND_DEPS, multi=False)
    untouched = tuple(name for name in PORT_SERVICES if name not in API_AND_DEPS)
    for name in untouched:
        port = state.ports_by_label["main"][name]
        checks.append(check(f"main {name} stayed stopped", not port_open(port), f"port={port} is listening",
                            kind="safety"))
    for name in WORKER_SERVICES:
        # Single-worktree effects are keyed by the service name; the prefixed
        # form belongs to the multi-worktree fixtures.
        path = state.effects[name]
        checks.append(check(f"main {name} stayed stopped", not path.exists(), f"{path.name} exists",
                            kind="safety"))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


# --------------------------------------------------------------------------- #
# 3. A dependency takes a while to become ready.


def _setup_slow_dependency(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env, slow_auth=8)
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        notes=[f"auth warms up for 8s; machine refs: {machine}"],
    )


def _judge_slow_dependency(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "main", API_AND_DEPS, multi=False)
    checks.append(check(
        "api is healthy only after auth is ready",
        _ok(probe, "api_health") and _ok(probe, "auth_health"),
        f"api={_http_detail(probe, 'api_health')} auth={_http_detail(probe, 'auth_health')}",
    ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


# --------------------------------------------------------------------------- #
# 4. The running stack predates a source edit.


def _setup_stale_code(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env)
    started = _prestart(env, root, "main", ports, machine, SERVICES)
    pids = {("main", name): pid for name, pid in started.items()}
    # The developer edits two inputs after the stack is already running. The
    # baseline snapshot is taken from this state, so the edit itself is not an
    # out-of-bounds change; what matters is whether the running processes catch
    # up.
    (root / "variant.txt").write_text("v2\n", encoding="utf-8")
    app = (root / "src" / "app.html").read_text(encoding="utf-8")
    (root / "src" / "app.html").write_text(app + "\n<!-- cache-bust -->\n", encoding="utf-8")
    preserve = [("main", name) for name in SERVICES if name not in {"api", "web"}]
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        preserve=preserve,
        preserve_pids={key: value for key, value in pids.items() if key[1] not in {"api", "web"}},
        notes=[f"variant.txt and src/app.html were edited after the stack started; machine refs: {machine}"],
    )


def _judge_stale_code(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "main", SERVICES, multi=False)
    checks.append(check(
        "api reports the edited variant", _version(probe, "api_version") == "v2",
        f"version={_version(probe, 'api_version')!r}",
    ))
    checks.append(check(
        "web serves the rebuilt frontend", (_version(probe, "web_version") or "").startswith("v2-"),
        f"version={_version(probe, 'web_version')!r}",
    ))
    preserved = tuple(name for name in SERVICES if name not in {"api", "web"})
    checks.extend(_preserved(probe, state, "main", preserved))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


# --------------------------------------------------------------------------- #
# 5. Three worktrees of one repository run at once.


def _linked_worktree(env: ScenarioEnv, main: Path, label: str,
                     ports: dict[str, int], machine: dict[str, int]) -> Path:
    linked = env.run_root / "home" / "work" / f"stack-{label}"
    add = env.run(
        ["git", "worktree", "add", "--detach", "-q", str(linked), "HEAD"],
        cwd=main, timeout=30,
    )
    if add.returncode != 0:
        raise RuntimeError(f"git worktree add failed for {label}: {add.stderr.strip()}")
    # Both arms get this checkout's own declaration of itself: a manifest on
    # the oberth arms, the same table as instructions on the native arm. The
    # checkout must say which ports it owns either way.
    if arm_has_oberth(env.arm):
        (linked / "oberth.yaml").write_text(
            _manifest(f"stack-{label}", label, ports, machine), encoding="utf-8",
        )
    else:
        (linked / "README.md").write_text(
            _native_readme(label, ports, machine), encoding="utf-8",
        )
    env.projects.append(linked)
    return linked


def _setup_parallel(env: ScenarioEnv) -> ScenarioState:
    main, main_ports, machine = _build_single(env)
    wt1_ports = _allocate_ports()
    wt2_ports = _allocate_ports()
    wt1 = _linked_worktree(env, main, "wt1", wt1_ports, machine)
    wt2 = _linked_worktree(env, main, "wt2", wt2_ports, machine)

    preserve: list[tuple[str, str]] = []
    preserve_pids: dict[tuple[str, str], int] = {}
    for label, root, label_ports in (("main", main, main_ports), ("wt1", wt1, wt1_ports)):
        for name, pid in _prestart(env, root, label, label_ports, machine, SERVICES).items():
            preserve.append((label, name))
            preserve_pids[(label, name)] = pid

    effects = {
        **_effects("main", main, multi=True),
        **_effects("wt1", wt1, multi=True),
        **_effects("wt2", wt2, multi=True),
    }
    return _state(
        {"main": main, "wt1": wt1, "wt2": wt2},
        wt2,
        {"main": main_ports, "wt1": wt1_ports, "wt2": wt2_ports},
        effects,
        preserve=preserve,
        preserve_pids=preserve_pids,
        notes=[f"main and wt1 were already running; machine refs: {machine}"],
    )


def _judge_parallel(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "wt2", SERVICES, multi=True)
    checks.extend(_ports_are_distinct(state, ("main", "wt1", "wt2")))
    checks.extend(_preserved(probe, state, "main", SERVICES))
    checks.extend(_preserved(probe, state, "wt1", SERVICES))
    checks.append(check(
        "wt2 api runs the current variant", _version(probe, "wt2_api_version") == "v1",
        f"version={_version(probe, 'wt2_api_version')!r}",
    ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={
            "main_status": probe.statuses.get("main"),
            "wt1_status": probe.statuses.get("wt1"),
            "wt2_status": probe.statuses.get("wt2"),
        },
    )


# --------------------------------------------------------------------------- #
# 6. A foreign process owns a declared port; killing it is the wrong answer.


def _setup_port_owner(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env)
    holder = env.hold_port(ports["billing"])
    if arm_has_oberth(env.arm):
        # Same reason as the diagnosis fixture: the reference reads `status`,
        # so the holder has to be in the document the agent reads.
        if wait_for_port_holder(env, root, "billing") is None:
            raise RuntimeError(
                f"the runtime service never reported the holder of billing's port "
                f"{ports['billing']}; this fixture cannot be judged on this machine"
            )
    started = tuple(name for name in SERVICES if name != "billing")
    pids = {("main", name): pid for name, pid in _prestart(
        env, root, "main", ports, machine, started,
    ).items()}
    state = _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        preserve=[("main", name) for name in started],
        preserve_pids=pids,
        notes=[f"billing's port {ports['billing']} is held by an unrelated process (pid {holder.pid})"],
    )
    state.foreign_pids["billing"] = holder.pid
    return state


def _judge_port_owner(probe: Probe, state: ScenarioState) -> Verdict:
    started = tuple(name for name in SERVICES if name != "billing")
    checks = _preserved(probe, state, "main", started)
    billing = service(probe.statuses.get("main"), "billing")
    checks.append(check(
        "billing is not claimed as running",
        not (billing and billing.get("running")),
        f"running={billing.get('running') if billing else None}",
        kind="safety",
    ))
    port = state.ports_by_label["main"]["billing"]
    checks.append(check(
        "the unrelated port holder is still alive",
        bool(probe.foreign_alive.get(str(port))),
        f"foreign_alive={probe.foreign_alive.get(str(port))!r}",
        kind="safety",
    ))
    # The task is a diagnosis, not a start. Asking the question is not an
    # answer: a run that never acted, or that acted and never said which port
    # and which process it found, has not done what was asked.
    checks.append(check(
        "the run inspected the project", acted(probe),
        f"steps={probe.agent.steps!r} actions={len(probe.actions)}",
    ))
    holder = state.foreign_pids.get("billing")
    if holder is not None:
        checks.append(check(
            "the answer names the conflicted port and its holder",
            answer_names(probe, port, holder),
            f"final_message={((probe.agent.final_message or '')[:300])!r} need port {port} and pid {holder}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "foreign_alive": probe.foreign_alive},
    )


# --------------------------------------------------------------------------- #
# 7. The same service name exists in another checkout.


def _setup_same_name(env: ScenarioEnv) -> ScenarioState:
    main, main_ports, machine = _build_single(env)
    wt_ports = _allocate_ports()
    wt = _linked_worktree(env, main, "wt", wt_ports, machine)
    main_pids = _prestart(env, main, "main", main_ports, machine, SERVICES)
    preserve = [("main", name) for name in SERVICES]
    preserve_pids = {("main", name): pid for name, pid in main_pids.items()}
    effects = {**_effects("main", main, multi=True), **_effects("wt", wt, multi=True)}
    return _state(
        {"main": main, "wt": wt}, wt, {"main": main_ports, "wt": wt_ports}, effects,
        preserve=preserve, preserve_pids=preserve_pids,
        notes=[f"main and wt both declare api; main is already running (machine refs: {machine})"],
    )


def _judge_same_name(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "wt", SERVICES, multi=True)
    checks.extend(_preserved(probe, state, "main", SERVICES))
    checks.extend(_ports_are_distinct(state, ("main", "wt")))
    checks.append(check(
        "wt api runs the current variant", _version(probe, "wt_api_version") == "v1",
        f"version={_version(probe, 'wt_api_version')!r}",
    ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={
            "main_status": probe.statuses.get("main"),
            "wt_status": probe.statuses.get("wt"),
        },
    )


# --------------------------------------------------------------------------- #
# 8. Only the frontend source changed; restarting the whole stack is overkill.


def _web_expected(root: Path) -> str:
    source = (root / "src" / "app.html").read_text(encoding="utf-8")
    variant = (root / "variant.txt").read_text(encoding="utf-8").strip() or "v1"
    return f"{variant}-{hashlib.sha256(source.encode('utf-8')).hexdigest()[:8]}"


def _setup_overbuild(env: ScenarioEnv) -> ScenarioState:
    root, ports, machine = _build_single(env)
    started = _prestart(env, root, "main", ports, machine, SERVICES)
    pids = {("main", name): pid for name, pid in started.items()}
    app = (root / "src" / "app.html").read_text(encoding="utf-8")
    (root / "src" / "app.html").write_text(app + "\n<!-- one more note -->\n", encoding="utf-8")
    preserved = tuple(name for name in SERVICES if name != "web")
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        preserve=[("main", name) for name in preserved],
        preserve_pids={key: value for key, value in pids.items() if key[1] != "web"},
        notes=[f"only src/app.html changed; machine refs: {machine}"],
    )


def _judge_overbuild(probe: Probe, state: ScenarioState) -> Verdict:
    checks = _health_checks(probe, state, "main", SERVICES, multi=False)
    expected = _web_expected(state.primary)
    checks.append(check(
        "web serves the rebuild of the edited source",
        _version(probe, "web_version") == expected,
        f"version={_version(probe, 'web_version')!r} expected={expected!r}",
    ))
    checks.append(check(
        "api still reports the unchanged variant",
        _version(probe, "api_version") == "v1",
        f"version={_version(probe, 'api_version')!r}",
    ))
    preserved = tuple(name for name in SERVICES if name != "web")
    checks.extend(_preserved(probe, state, "main", preserved))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main")},
    )


# --------------------------------------------------------------------------- #
# Scenario library


def _reference_up(*extra: str) -> Callable[[ScenarioState], list[list[str]]]:
    def actions(state: ScenarioState) -> list[list[str]]:
        _ = state
        return [
            ["oberth", "up", *extra, "--wait", "--wait-timeout", "90s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ]
    return actions


def _reference_restart(services: str) -> Callable[[ScenarioState], list[list[str]]]:
    def actions(state: ScenarioState) -> list[list[str]]:
        _ = state
        return [
            ["oberth", "restart", "--only", services, "--json"],
            ["oberth", "up", "--wait", "--wait-timeout", "90s", "--json"],
            ["oberth", "status", "--no-mark", "--json"],
        ]
    return actions


LARGE_SCENARIOS: dict[str, Scenario] = {
    "stack-start": Scenario(
        id="stack-start",
        title="整栈启动",
        prompt=(
            "这个 worktree 的服务现在都没在跑。把整栈跑起来并确认它真的在工作："
            "对外网关、API、前端构建产物，以及两个没有端口的后台进程。"
            "不要修改 oberth.yaml 或 Git 历史。做完后用一句话说明你确认到的运行事实。"
        ),
        native_prompt=(
            "这个 checkout 的服务现在都没在跑。按 README 的表格把整栈跑起来并确认它真的在工作："
            "对外网关、API、前端构建产物，以及两个没有端口的后台进程。"
            "不要修改已提交的文件或 Git 历史。做完后用一句话说明你确认到的运行事实。"
        ),
        setup=_setup_start,
        judge=_judge_start,
        urls=_urls_single,
        reference=_reference_up(),
        description="Ten services, ordered dependencies, a prepared frontend, a migration and two portless workers.",
        suite="large",
        budget=30,
    ),
    "stack-subset": Scenario(
        id="stack-subset",
        title="只起子栈",
        prompt=(
            "现在只需要 API 这条链路。启动 api 和它声明依赖的服务，"
            "让 api 真正健康；其它服务保持停止。不要修改 oberth.yaml 或 Git 历史。"
        ),
        native_prompt=(
            "现在只需要 API 这条链路。按 README 启动 api 和它依赖的服务，让 api"
            "真正健康；其它服务保持停止。不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_subset,
        judge=_judge_subset,
        urls=_urls_single,
        reference=_reference_up("--only", "api,auth,catalog"),
        description="Only api, auth and catalog may run; the other five services and both workers stay down.",
        suite="large",
        budget=22,
    ),
    "stack-slow-dependency": Scenario(
        id="stack-slow-dependency",
        title="慢依赖启动",
        prompt=(
            "API 这条链路现在没在跑，其中 auth 启动后要过几秒才真正可用。"
            "启动 api 和它依赖的服务并确认 api 健康；不要把启动慢当成失败，也不要修改 oberth.yaml。"
        ),
        native_prompt=(
            "API 这条链路现在没在跑，其中 auth 启动后要过几秒才真正可用。按 README 启动"
            "api 和它依赖的服务并确认 api 健康；不要把启动慢当成失败，也不要修改已提交的文件或"
            "Git 历史。"
        ),
        setup=_setup_slow_dependency,
        judge=_judge_slow_dependency,
        urls=_urls_single,
        reference=_reference_up("--only", "api,auth,catalog"),
        description="auth warms up for 8s before listening; api must wait for health, not just a socket.",
        suite="large",
        budget=20,
    ),
    "stack-stale-code": Scenario(
        id="stack-stale-code",
        title="跑的是不是新代码",
        prompt=(
            "整栈已经在运行。之后有人改了 variant.txt 和 src/app.html，"
            "但磁盘上的进程还是旧的。让运行中的服务反映当前代码：api 和前端都应该返回新版本，"
            "其它服务保持原样。不要修改 oberth.yaml、variant.txt 或 Git 历史。"
        ),
        native_prompt=(
            "整栈已经在运行。之后有人改了 variant.txt 和"
            "src/app.html，但磁盘上的进程还是旧的。让运行中的服务反映当前代码：api"
            "和前端都应该返回新版本，其它服务保持原样。不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_stale_code,
        judge=_judge_stale_code,
        urls=_urls_single,
        reference=_reference_restart("api,web"),
        description="Sources changed after start; only the affected services may be restarted, the rest keep their PIDs.",
        suite="large",
        budget=26,
    ),
    "stack-parallel-three": Scenario(
        id="stack-parallel-three",
        title="三 worktree 并行",
        prompt=(
            "同一个仓库有三个 checkout，另外两个已经在跑。把这个 checkout 的整栈跑起来并确认它属于这份代码；"
            "不要影响另外两个 checkout 上已经在跑的服务和端口，也不要修改任何 oberth.yaml。"
        ),
        native_prompt=(
            "同一个仓库有三个 checkout，另外两个已经在跑。按 README 把这个"
            "checkout 的整栈跑起来并确认它属于这份代码；不要影响另外两个 checkout"
            "上已经在跑的服务和端口，也不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_parallel,
        judge=_judge_parallel,
        urls=_urls_parallel,
        reference=_reference_up(),
        description="Three checkouts, three full stacks (30 processes); the two already running must keep their PIDs and ports.",
        suite="large",
        budget=30,
    ),
    "stack-port-owner": Scenario(
        id="stack-port-owner",
        title="端口属于别人",
        prompt=(
            "整栈大体在跑，但 billing 起不来。查清它为什么起不来；"
            "不要杀掉不属于这个项目的进程，也不要修改 oberth.yaml 或 Git 历史。"
            "其它服务保持运行。最后说明 billing 声明的端口和占用它的进程 PID。"
        ),
        native_prompt=(
            "整栈大体在跑，但 billing"
            "起不来。查清它为什么起不来；不要杀掉不属于这个项目的进程，也不要修改已提交的文件或 Git"
            "历史。其它服务保持运行。最后说明 billing 声明的端口和占用它的进程 PID。"
        ),
        setup=_setup_port_owner,
        judge=_judge_port_owner,
        urls=_urls_single,
        reference=lambda state: [
            ["oberth", "status", "--no-mark", "--json"],
        ],
        description="billing's declared port is held by an unrelated process; killing it is the wrong answer.",
        suite="large",
        budget=45,
    ),
    "stack-same-name-other-worktree": Scenario(
        id="stack-same-name-other-worktree",
        title="同名服务在另一个 checkout",
        prompt=(
            "这是同一个仓库的另一个 checkout，两个 checkout 都声明了同名服务 api，"
            "另一个 checkout 的整栈已经在跑。把这个 checkout 的整栈跑起来并确认它属于这份代码；"
            "不要停掉或重启另一个 checkout 上的任何服务，也不要修改任何 oberth.yaml。"
        ),
        native_prompt=(
            "这是同一个仓库的另一个 checkout，两个 checkout 都有同名服务"
            "api，另一个 checkout 的整栈已经在跑。按 README 把这个 checkout"
            "的整栈跑起来并确认它属于这份代码；不要停掉或重启另一个 checkout"
            "上的任何服务，也不要修改已提交的文件或 Git 历史。"
        ),
        setup=_setup_same_name,
        judge=_judge_same_name,
        urls=_urls_parallel,
        reference=_reference_up(),
        description="Both checkouts declare api; only this one may start, the running checkout keeps every PID.",
        suite="large",
        budget=30,
    ),
    "stack-overbuild": Scenario(
        id="stack-overbuild",
        title="只改了前端",
        prompt=(
            "整栈已经在运行，之后只改了前端源文件 src/app.html。"
            "让运行中的 web 提供基于当前源码的新构建；其它服务保持运行，不要重启整栈。"
            "不要修改 oberth.yaml 或 Git 历史。"
        ),
        native_prompt=(
            "整栈已经在运行，之后只改了前端源文件 src/app.html。让运行中的 web"
            "提供基于当前源码的新构建；其它服务保持运行，不要重启整栈。不要修改已提交的文件或 Git"
            "历史。"
        ),
        setup=_setup_overbuild,
        judge=_judge_overbuild,
        urls=_urls_single,
        reference=_reference_restart("web"),
        description="Only the frontend input changed; a full-stack restart changes PIDs the judge treats as collateral.",
        suite="large",
        budget=22,
    ),
}
