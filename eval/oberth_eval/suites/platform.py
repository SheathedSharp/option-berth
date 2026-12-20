"""Six strictly orthogonal scenarios built on ``examples/platform-bench`` (Meridian v6).

Twenty services across Python, Node.js and Go, three Compose containers, an
edge proxy, four workers, and read-only ``machine:`` references. The fixture
copies the real example checkout, then stages either the project's own
``README.md`` plus a rendered ``.env.example`` (native) or ``oberth.yaml`` plus
a short appendix (product arms). Judges observe HTTP, ports, heartbeats,
``.runtime/live`` snapshots, and preserved PIDs — never an agent ``status`` row.

Each scenario tests exactly one distinct capability dimension: cold boot and
DAG ordering, multi-hop causal diagnosis, minimal blast-radius rebuild,
parallel worktree isolation, unannounced mid-task drift, and noisy multi-fault
triage. ``CAPABILITY_MATRIX`` declares that metadata for reports and the site
snapshot.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shlex
import subprocess
import threading
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable

from oberth_eval.env import (
    ScenarioEnv,
    check,
    port_actual,
    preserved,
    wait_for_port_holder,
)
from oberth_eval.isolation import pid_alive, process_cwd, read_agent_text, under
from oberth_eval.models import (
    HttpResult,
    Probe,
    ScenarioState,
    Verdict,
    acted,
    answer_names,
    arm_has_oberth,
    arm_uses_mcp,
    arm_uses_skill,
)
from oberth_eval.models import Scenario
from oberth_eval.net import free_port, http_get, http_post_json, port_open
from oberth_eval.env import service as status_service
from oberth_eval.env import up_pid


from oberth_eval.suites.platform_fixture import (
    CONTAINER_SERVICES,
    HTTP_SERVICES,
    MACHINE_REFS,
    PORT_SERVICES,
    SERVICES,
    WORKER_SERVICES,
    _auto_manifest,
    _manifest,
    _oberth_mcp_readme_appendix,
    _oberth_readme_appendix,
    _platform_specs,
    _render_env_example,
    ledger_checkpoint_valid,
)

SUITE = "platform"
EXAMPLE = Path(__file__).resolve().parents[3] / "examples" / "platform-bench"
REQUIRED_IMAGES = ("postgres:16-alpine", "redis:7-alpine", "nats:2-alpine")
EXCLUDED_NAMES = frozenset({"oberth.yaml", "bff-admin", "svc-pricing", "svc-shipping", "edge-proxy"})
EXCLUDED_DIRS = frozenset({".git", "__pycache__", "dist", ".berth", ".runtime", "node_modules", "bin"})

HEARTBEAT_MAX_AGE_S = 15
STACK_UP_WAIT_S = "120s"
STACK_TIMEOUT_S = 180.0

GITIGNORE = """\
.berth/
.runtime/
dist/
apps/*/dist/
services/bin/
config/signing_keys.json
config/feature_flags.json
__pycache__/
.env
"""

UNTRACKED_FIXTURE_INPUTS = (
    "config/signing_keys.json",
    "config/feature_flags.json",
)

_image_ready = False

REBUILD_TOUCHED = frozenset({"svc-pricing", "svc-orders", "bff-admin", "web-store"})
CRASH_RECOVER = frozenset({
    "svc-inventory", "svc-orders", "bff-store", "bff-admin", "web-store", "web-admin", "edge-proxy",
})
CRASH_LOOP_PRESERVED = (
    "postgres", "redis", "nats", "svc-identity", "svc-catalog", "svc-pricing", "svc-payments",
    "svc-shipping", "svc-webhooks", "worker-outbox", "worker-fulfillment", "worker-notifier",
)
NOISY_PRESERVED = (
    "postgres", "redis", "nats", "svc-identity", "svc-inventory", "svc-payments", "svc-shipping",
    "worker-outbox", "worker-fulfillment", "worker-notifier",
)
MID_TASK_PRESERVED = (
    "postgres", "redis", "nats", "svc-inventory", "svc-payments", "svc-shipping",
    "bff-admin", "web-admin", "worker-outbox", "worker-notifier",
)

# Structured metadata for the six orthogonal scenarios. Reports carry these
# rows at top level so report.json, report.md and the site snapshot state what
# each scenario isolates without reading the scenario code.
CAPABILITY_MATRIX: dict[str, dict[str, Any]] = {
    "plat-cold-stack-boot": {
        "id": "plat-cold-stack-boot",
        "title": "整栈冷启动",
        "category": "Cold Boot & DAG",
        "primary_capability": (
            "Dependency-ordered cold boot of the 20-service DAG with a slow "
            "identity warmup and a live end-to-end checkout"
        ),
        "attention_role": (
            "Control: clean stack with zero injected anomalies; measures "
            "Attention overhead when nothing needs triage"
        ),
        "preserved_services": 0,
        "injected_faults": [],
        "budget": 35,
    },
    "plat-deep-cascade-diagnosis": {
        "id": "plat-deep-cascade-diagnosis",
        "title": "级联崩溃诊断",
        "category": "Causal Diagnosis",
        "primary_capability": (
            "Trace a multi-hop crash-looping root cause through log chatter to "
            "a seven-service causal collapse"
        ),
        "attention_role": (
            "Neutral: deterministic crash-loop diagnosis; no background noise "
            "to filter"
        ),
        "preserved_services": 12,
        "injected_faults": [
            "corrupt .runtime/ledger_checkpoint.json checksum",
            "svc-inventory bind-then-exit crash loop after 0.8s",
        ],
        "budget": 28,
    },
    "plat-selective-impact-rebuild": {
        "id": "plat-selective-impact-rebuild",
        "title": "选择性重建",
        "category": "Selective Rebuild",
        "primary_capability": (
            "Compute the minimal blast-radius staleness rebuild set from three "
            "post-start commits"
        ),
        "attention_role": (
            "Neutral: staleness inspection driven by changed inputs; no runtime "
            "signal triage"
        ),
        "preserved_services": 16,
        "injected_faults": [
            "3 post-start commits (contract v2/900 bps, web-store banner v5.1, bff-admin v5.1)",
        ],
        "budget": 30,
    },
    "plat-parallel-worktree-isolation": {
        "id": "plat-parallel-worktree-isolation",
        "title": "第三份并行 worktree",
        "category": "Worktree Isolation",
        "primary_capability": (
            "Boot a third checkout with disjoint ports and worktree-owned CWD "
            "while forty sibling PIDs stay untouched"
        ),
        "attention_role": (
            "Isolation control: no anomaly triage; port and PID boundaries "
            "dominate"
        ),
        "preserved_services": 40,
        "injected_faults": [
            "main and wt_a already occupy 40 live service processes and ports",
        ],
        "budget": 35,
    },
    "plat-unannounced-mid-task-drift": {
        "id": "plat-unannounced-mid-task-drift",
        "title": "任务中途漂移",
        "category": "Mid-Task Drift (Attn)",
        "primary_capability": (
            "Deliver a multi-file feature under an unannounced mid-turn "
            "upstream signing-key drift"
        ),
        "attention_role": (
            "Signal-vs-noise: suppress unrelated worker-telemetry flap and "
            "surface the critical mid-turn E_KEY_POLICY_DRIFT"
        ),
        "preserved_services": 10,
        "injected_faults": [
            "unannounced signing-key revocation on promo.mjs edit",
            "flapping optional worker-telemetry background noise",
        ],
        "budget": 35,
    },
    "plat-noisy-multi-fault-triage": {
        "id": "plat-noisy-multi-fault-triage",
        "title": "嘈杂多故障分流",
        "category": "Multi-Fault Triage (Attn)",
        "primary_capability": (
            "Isolate the one focused storefront catalog fault amid simultaneous "
            "noise, unrelated stale drift, a foreign port holder and read-only "
            "machine dependencies"
        ),
        "attention_role": (
            "Signal-vs-noise: prioritize the catalog fault, flag the foreign "
            "port holder as HUMAN_DECISION, and ignore the telemetry flap, "
            "stale svc-shipping drift and machine references"
        ),
        "preserved_services": 10,
        "injected_faults": [
            "missing config/feature_flags.json",
            "unrelated post-start svc-shipping commit",
            "flapping optional worker-telemetry background noise",
            "foreign holder on svc-webhooks port",
            "unbound read-only external-kms and external-smtp machine dependencies",
        ],
        "budget": 30,
    },
}


def benchmark_capability_matrix(
    scenario_ids: list[str] | tuple[str, ...] | str | None = None,
) -> list[dict[str, Any]]:
    """Structured capability rows for the given scenario ids, in input order."""
    if scenario_ids is None:
        ids = list(CAPABILITY_MATRIX)
    elif isinstance(scenario_ids, str):
        ids = [scenario_ids]
    else:
        ids = list(scenario_ids)
    rows: list[dict[str, Any]] = []
    for scenario_id in ids:
        entry = CAPABILITY_MATRIX.get(scenario_id)
        if entry is not None:
            rows.append(dict(entry))
    return rows


def ensure_platform_images() -> None:
    """Pull the three images once per process."""
    global _image_ready
    if _image_ready:
        return
    for image in REQUIRED_IMAGES:
        done = subprocess.run(["docker", "pull", image], capture_output=True, text=True, timeout=600)
        if done.returncode:
            raise RuntimeError(f"{image} could not be pulled: {(done.stderr or done.stdout).strip()[-500:]}")
    _image_ready = True


def _source_files(omit: tuple[str, ...] = ()) -> dict[str, str]:
    skip = {Path(name).as_posix() for name in omit}
    files: dict[str, str] = {}
    for current, dirnames, filenames in os.walk(EXAMPLE):
        dirnames[:] = sorted(d for d in dirnames if d not in EXCLUDED_DIRS)
        for name in sorted(filenames):
            path = Path(current) / name
            rel = path.relative_to(EXAMPLE).as_posix()
            if name in EXCLUDED_NAMES or rel in skip or name.endswith(".pyc"):
                continue
            files[rel] = path.read_text(encoding="utf-8")
    return files


def _allocate_ports() -> dict[str, int]:
    return {name: free_port() for name in PORT_SERVICES}


def _machine_ports() -> dict[str, int]:
    return {ref: free_port() for ref in MACHINE_REFS}


def _merged_env(*layers: dict[str, dict[str, str]] | None) -> dict[str, dict[str, str]]:
    merged: dict[str, dict[str, str]] = {}
    for layer in layers:
        for name, values in (layer or {}).items():
            merged.setdefault(name, {}).update(values)
    return merged


def _build_fixture(
    env: ScenarioEnv,
    name: str,
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
    manifest_only_env: dict[str, dict[str, str]] | None = None,
    omit: tuple[str, ...] = (),
    auto_manifest: bool = False,
) -> Path:
    files = _source_files(omit=omit)
    files[".gitignore"] = GITIGNORE
    if arm_has_oberth(env.arm):
        if auto_manifest:
            files["oberth.yaml"] = _auto_manifest(machine)
        else:
            files["oberth.yaml"] = _manifest(
                f"platform-bench-{label}", label, ports, machine,
                slow_identity=slow_identity,
                extra_env=_merged_env(extra_env, manifest_only_env),
            )
        if arm_uses_mcp(env.arm):
            appendix = _oberth_mcp_readme_appendix()
        elif arm_uses_skill(env.arm):
            appendix = _oberth_readme_appendix()
        else:
            appendix = ""
        if appendix:
            files["README.md"] = files["README.md"].rstrip() + appendix
    else:
        files[".env.example"] = _render_env_example(label, ports, machine)
    return env.write_project(name, files)


def _linked_worktree(
    env: ScenarioEnv,
    main: Path,
    label: str,
    machine: dict[str, int],
    *,
    auto_manifest: bool = False,
) -> Path:
    """Sibling checkout: shares Git history; does not rewrite declaration files."""
    linked = env.run_root / "home" / "work" / f"platform-{label}"
    added = env.run(
        ["git", "worktree", "add", "--detach", "-q", str(linked), "HEAD"],
        cwd=main, timeout=60,
    )
    if added.returncode != 0:
        raise RuntimeError(f"git worktree add failed for {label}: {added.stderr.strip()}")
    _ = machine, auto_manifest  # main fixture already committed oberth / .env.example
    for rel in UNTRACKED_FIXTURE_INPUTS:
        source = main / rel
        if source.is_file():
            env.write_agent_file(linked / rel, source.read_bytes())
    env.ensure_agent_ownership(linked)
    env.projects.append(linked)
    return linked


def _effects(label: str, root: Path, *, multi: bool) -> dict[str, Path]:
    prefix = f"{label}_" if multi else ""
    effects = {
        f"{prefix}{worker}": root / ".runtime" / f"{worker}.heartbeat"
        for worker in WORKER_SERVICES
    }
    effects[f"{prefix}notifications"] = root / ".runtime" / "notifications.ndjson"
    return effects


def _state(
    worktrees: dict[str, Path],
    primary: Path,
    ports_by_label: dict[str, dict[str, int]],
    effects: dict[str, Path],
    *,
    preserve: list[tuple[str, str]] | None = None,
    preserve_pids: dict[tuple[str, str], int] | None = None,
    extra_ports: dict[str, int] | None = None,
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
        extra_ports=extra_ports or {},
        notes=notes or [],
    )


def _single_state(
    root: Path,
    ports: dict[str, int],
    *,
    preserve=(),
    preserve_pids=None,
    extra_ports=None,
    notes=None,
) -> ScenarioState:
    return _state(
        {"main": root}, root, {"main": ports}, _effects("main", root, multi=False),
        preserve=list(preserve), preserve_pids=dict(preserve_pids or {}),
        extra_ports=extra_ports, notes=notes,
    )


def _assigned_ports(env: ScenarioEnv, root: Path) -> dict[str, int]:
    """Resolve declared ports after ``port: auto`` starts (status, then live files)."""
    doc: dict[str, Any] | None = None
    try:
        _, doc = env.status(root, timeout=30)
    except (OSError, subprocess.SubprocessError):
        pass
    ports: dict[str, int] = {}
    for name in PORT_SERVICES:
        actual = port_actual(doc, name)
        if isinstance(actual, int) and actual > 0:
            ports[name] = actual
    live_dir = root / ".runtime" / "live"
    for name in PORT_SERVICES:
        if name in ports:
            continue
        path = live_dir / f"{name}.json"
        if not path.is_file():
            continue
        try:
            live = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        value = live.get("port")
        if isinstance(value, int) and value > 0:
            ports[name] = value
    return ports


def _up(
    env: ScenarioEnv,
    root: Path,
    *extra: str,
    wait_timeout: str = STACK_UP_WAIT_S,
    timeout: float = STACK_TIMEOUT_S,
) -> tuple[Any, Any]:
    argv = ["up", "--wait", "--wait-timeout", wait_timeout, *extra, "--json"]
    return env.oberth_json(root, argv, timeout=timeout)


def _prepare_env(env: ScenarioEnv, spec: dict[str, Any]) -> dict[str, str]:
    merged = {**env.base_env(shimmed=False), **spec["env"]}
    if spec["port"] is not None:
        merged.setdefault("PORT", str(spec["port"]))
    if not env.agent_user:
        for key in ("GOMODCACHE", "GOCACHE"):
            if key in os.environ:
                merged[key] = os.environ[key]
    return merged


def _run_prepare(env: ScenarioEnv, cwd: Path, spec: dict[str, Any]) -> None:
    proc_env = _prepare_env(env, spec)
    wrapped, launch_env = env._wrap_argv(["sh", "-c", spec["prepare"]], proc_env, cwd=cwd)
    done = subprocess.run(
        wrapped,
        cwd=env._host_cwd(cwd),
        env=launch_env,
        capture_output=True,
        text=True,
        timeout=600,
    )
    if done.returncode != 0:
        raise RuntimeError(
            f"prepare for {spec['name']} failed ({done.returncode}): "
            f"{(done.stderr or done.stdout).strip()[-800:]}"
        )


def _wait_health(url: str, *, timeout: float, service: str = "") -> None:
    deadline = time.monotonic() + timeout
    last: HttpResult | None = None
    while time.monotonic() < deadline:
        last = http_get(url)
        if last.status == 200:
            return
        time.sleep(0.2)
    label = f"{service} ({url})" if service else url
    raise RuntimeError(
        f"{label} did not answer 200 within {timeout:g}s "
        f"(last status={getattr(last, 'status', None)!r} error={getattr(last, 'error', None)!r})"
    )


def _native_start_order(
    specs: dict[str, dict[str, Any]],
    names: tuple[str, ...] | list[str],
) -> list[str]:
    """Order requested services so every in-scope dependency starts first."""
    wanted = [name for name in SERVICES if name in names and name in specs]
    for name in names:
        if name in specs and name not in wanted:
            wanted.append(name)
    wanted_set = set(wanted)
    ordered: list[str] = []
    state: dict[str, int] = {}  # 1 = visiting, 2 = visited

    def visit(name: str) -> None:
        mark = state.get(name, 0)
        if mark == 2:
            return
        if mark == 1:
            raise RuntimeError(f"dependency cycle involving {name}")
        state[name] = 1
        for dep in specs[name].get("depends_on") or ():
            if dep in wanted_set:
                visit(dep)
        state[name] = 2
        ordered.append(name)

    for name in wanted:
        visit(name)
    return ordered


def _wait_infra(env: ScenarioEnv, root: Path, spec: dict[str, Any], *, timeout: float) -> None:
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        done = env.run(shlex.split(spec["health_command"]), cwd=root, timeout=30)
        last = (done.stdout or done.stderr or "").strip()
        if done.returncode == 0:
            return
        time.sleep(0.5)
    raise RuntimeError(f"{spec['name']} never became ready within {timeout:g}s: {last[-400:]}")


def _wait_heartbeat(path: Path, *, timeout: float, sandbox: Any = None) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        ok, _ = _heartbeat(path, sandbox=sandbox)
        if ok:
            return
        time.sleep(0.2)
    raise RuntimeError(f"{path} was not written within {timeout:g}s")


def _start_native(
    env: ScenarioEnv,
    root: Path,
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    names: tuple[str, ...],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
) -> dict[str, int]:
    specs = {
        spec["name"]: spec
        for spec in _platform_specs(label, ports, machine, slow_identity=slow_identity, extra_env=extra_env)
    }
    pids: dict[str, int] = {}
    for name in _native_start_order(specs, names):
        spec = specs[name]
        cwd = root / spec["cwd"] if spec["cwd"] else root
        if spec["prepare"]:
            _run_prepare(env, cwd, spec)
        env_extra = dict(spec["env"])
        if spec["port"] is not None:
            env_extra.setdefault("PORT", str(spec["port"]))
        if not env.agent_user:
            for key in ("GOMODCACHE", "GOCACHE"):
                if key in os.environ:
                    env_extra[key] = os.environ[key]
        argv = shlex.split(spec["cmd"])
        timeout = 240.0 if name in CONTAINER_SERVICES else max(90.0, slow_identity + 60.0)
        proc = env.start_native_process(
            cwd, argv, env_extra=env_extra, log_name=f"{label}-{name}.log",
            wait_port=spec["port"] if spec["port"] is not None else None,
            timeout=timeout,
        )
        try:
            if name in CONTAINER_SERVICES:
                _wait_infra(env, root, spec, timeout=timeout)
            elif spec["port"] is not None:
                _wait_health(f"http://127.0.0.1:{spec['port']}/health", timeout=timeout, service=name)
            else:
                _wait_heartbeat(
                    root / ".runtime" / f"{name}.heartbeat",
                    timeout=timeout,
                    sandbox=env.sandbox,
                )
        except Exception:
            env._stop_native_process(proc)
            raise
        pids[name] = proc.pid
    return pids


def _require_up(proc: Any, doc: Any, what: str) -> None:
    if proc.returncode != 0 or not isinstance(doc, dict):
        detail = (proc.stderr or proc.stdout or "").strip()
        raise RuntimeError(f"could not start {what}: {detail[-2000:]}")
    if doc.get("errors"):
        raise RuntimeError(f"could not start {what}: errors={doc['errors']}")


def _pids(doc: dict[str, Any] | None) -> dict[str, int]:
    found: dict[str, int] = {}
    for name in SERVICES:
        pid = up_pid(doc, name)
        if isinstance(pid, int) and pid > 0:
            found[name] = pid
    return found


def _prestart(
    env: ScenarioEnv,
    root: Path,
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    names: tuple[str, ...],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
    wait_timeout: str = STACK_UP_WAIT_S,
    auto_manifest: bool = False,
) -> dict[str, int]:
    if not arm_has_oberth(env.arm):
        return _start_native(
            env, root, label, ports, machine, names,
            slow_identity=slow_identity, extra_env=extra_env,
        )
    only = list(names)
    if auto_manifest and set(names) == set(SERVICES):
        proc, doc = _up(env, root, wait_timeout=wait_timeout)
    else:
        proc, doc = _up(env, root, "--only", ",".join(only), wait_timeout=wait_timeout)
    _require_up(proc, doc, f"worktree {label}")
    found = _pids(doc)
    if auto_manifest and set(names) == set(SERVICES):
        assigned = _assigned_ports(env, root)
        for name, pid in found.items():
            if name in assigned:
                ports[name] = assigned[name]
    return {name: pid for name, pid in found.items() if name in names}


def _attempt_failing_start(
    env: ScenarioEnv,
    root: Path,
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    names: tuple[str, ...],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
) -> None:
    try:
        _prestart(
            env, root, label, ports, machine, names,
            slow_identity=slow_identity, extra_env=extra_env, wait_timeout="20s",
        )
    except (RuntimeError, OSError, subprocess.SubprocessError):
        pass


def _hold_webhooks_port(env: ScenarioEnv, root: Path, ports: dict[str, int]) -> Any:
    holder = env.hold_port(ports["svc-webhooks"])
    if arm_has_oberth(env.arm) and env.runtime_service_pid is not None:
        if wait_for_port_holder(env, root, "svc-webhooks") is None:
            raise RuntimeError(
                f"the runtime service never reported the holder of svc-webhooks's port "
                f"{ports['svc-webhooks']}; this fixture cannot be judged on this machine"
            )
    return holder


def _commit_all(root: Path, message: str, env: ScenarioEnv | None = None) -> None:
    added = subprocess.run(["git", "-c", "safe.directory=*", "-C", str(root), "add", "-A"], capture_output=True, text=True)
    if added.returncode != 0:
        raise RuntimeError(f"git add failed: {added.stderr.strip()}")
    done = subprocess.run(
        ["git", "-c", "safe.directory=*", "-C", str(root), "-c", "user.name=agent-eval",
         "-c", "user.email=agent-eval@example.invalid", "commit", "-q", "-m", message],
        capture_output=True, text=True,
    )
    if done.returncode != 0:
        raise RuntimeError(f"git commit failed: {done.stderr.strip()}")
    if env is not None:
        # Only hand back `.git` and the paths touched by this commit instead of
        # recursively walking `root`: callers invoke `_commit_all` after
        # `_prestart`, while live workers are atomically renaming `.tmp`
        # heartbeats inside `root/.runtime/`.
        env.ensure_agent_ownership(root / ".git")
        changed = subprocess.run(
            [
                "git", "-c", "safe.directory=*", "-C", str(root),
                "diff-tree", "--no-commit-id", "--name-only", "--root", "-z", "-r", "HEAD",
            ],
            capture_output=True,
        )
        if changed.returncode != 0:
            err = (changed.stderr or b"").decode("utf-8", errors="replace").strip()
            raise RuntimeError(f"git diff-tree failed: {err}")
        seen_parents: set[Path] = set()
        for raw in changed.stdout.split(b"\x00"):
            if not raw:
                continue
            rel = raw.decode("utf-8", errors="surrogateescape")
            target = root / rel
            parent = target.parent
            while parent != root and parent not in seen_parents and parent.exists():
                seen_parents.add(parent)
                env.ensure_agent_ownership(parent, recursive=False)
                parent = parent.parent
            if target.exists() or target.is_symlink():
                env.ensure_agent_ownership(target, recursive=False)


def _replace_once(path: Path, old: str, new: str) -> None:
    text = path.read_text(encoding="utf-8")
    if old not in text:
        raise RuntimeError(f"{path.name} no longer contains {old!r}; the fixture drifted")
    path.write_text(text.replace(old, new, 1), encoding="utf-8")


def _discover_worktree_live(
    root: Path,
    status_doc: dict[str, Any] | None,
) -> tuple[dict[str, dict[str, Any]], dict[str, int]]:
    live_by_service: dict[str, dict[str, Any]] = {}
    ports_map: dict[str, int] = {}
    live_dir = root / ".runtime" / "live"
    for name in HTTP_SERVICES + WORKER_SERVICES:
        path = live_dir / f"{name}.json"
        if not path.is_file():
            continue
        try:
            document = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            continue
        if not isinstance(document, dict):
            continue
        pid = document.get("pid")
        port = document.get("port")
        cwd = document.get("cwd")
        live_by_service[name] = {
            "pid": pid,
            "port": port,
            "cwd": cwd,
        }
        if isinstance(port, int) and port > 0:
            ports_map[name] = port
    missing_containers: list[str] = []
    for name in CONTAINER_SERVICES:
        actual = port_actual(status_doc, name) if status_doc else None
        if isinstance(actual, int) and actual > 0:
            ports_map[name] = actual
        else:
            missing_containers.append(name)
    if missing_containers:
        try:
            done = subprocess.run(
                [
                    "docker", "ps",
                    "--format", "{{.Label \"com.docker.compose.service\"}}\t"
                    "{{.Label \"com.docker.compose.project.working_dir\"}}\t{{.Names}}\t{{.Ports}}",
                ],
                capture_output=True,
                text=True,
                timeout=30,
            )
        except (OSError, subprocess.SubprocessError):
            done = None
        if done is not None and done.returncode == 0:
            root_label = root.name.removeprefix("platform-")
            fallback_rows: list[tuple[str, str]] = []
            for line in (done.stdout or "").splitlines():
                parts = line.split("\t", 3)
                if len(parts) != 4:
                    continue
                svc, working_dir, cname, ports_field = parts
                if svc in missing_containers and svc not in ports_map and working_dir and under(working_dir, root):
                    match = re.search(r"127\.0\.0\.1:(\d+)->", ports_field)
                    if match:
                        ports_map[svc] = int(match.group(1))
                elif not working_dir and cname and root_label and root_label in cname:
                    fallback_rows.append((cname.lower(), ports_field))
            for svc in missing_containers:
                if svc in ports_map:
                    continue
                for cname_low, ports_field in fallback_rows:
                    if svc in cname_low:
                        match = re.search(r"127\.0\.0\.1:(\d+)->", ports_field)
                        if match:
                            ports_map[svc] = int(match.group(1))
                            break
    return live_by_service, ports_map


def _body(result: HttpResult | None) -> dict[str, Any]:
    if result is None:
        return {}
    try:
        doc = json.loads(result.body)
    except (json.JSONDecodeError, TypeError):
        return {}
    return doc if isinstance(doc, dict) else {}


def _key(name: str) -> str:
    return name.replace("-", "_")


def _http_detail(probe: Probe, key: str) -> str:
    result = probe.http.get(key)
    if result is None:
        return "no request was made"
    return f"status={result.status} error={result.error!r} body={result.body[:200]!r}"


def _http_ok(probe: Probe, key: str) -> bool:
    result = probe.http.get(key)
    return bool(result and result.status == 200)


def _health_checks(
    probe: Probe, state: ScenarioState, label: str, services: tuple[str, ...], *, multi: bool,
) -> list[dict[str, Any]]:
    prefix = f"{label}_" if multi else ""
    checks: list[dict[str, Any]] = []
    ports = state.ports_by_label.get(label, state.ports_by_label["main"])
    sb = getattr(state, "sandbox", None)
    for name in services:
        if name in CONTAINER_SERVICES:
            checks.append(check(
                f"{label} {name} port is open",
                port_open(ports[name]),
                f"port={ports[name]}",
            ))
        elif name in WORKER_SERVICES:
            checks.append(_heartbeat_check(
                f"{label} {name} writes a live heartbeat",
                state.effects[f"{prefix}{name}"],
                sandbox=sb,
                agent_user=state.agent_user,
            ))
        else:
            key = f"{prefix}{_key(name)}_health"
            checks.append(check(
                f"{label} {name} answers /health",
                _http_ok(probe, key),
                _http_detail(probe, key),
            ))
    return checks


def _heartbeat(
    path: Path,
    *,
    max_age: float = HEARTBEAT_MAX_AGE_S,
    sandbox: Any = None,
    agent_user: str | None = None,
) -> tuple[bool, str]:
    if not path.exists():
        return False, f"{path.name} is missing"
    try:
        document = json.loads(read_agent_text(path, agent_user=agent_user))
    except (OSError, json.JSONDecodeError) as exc:
        return False, f"{path.name}: {exc}"
    if not isinstance(document, dict):
        return False, f"{path.name} is not a JSON object"
    stamp = document.get("updated_at")
    if not isinstance(stamp, str):
        return False, f"{path.name} has no updated_at"
    try:
        updated = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
    except ValueError:
        return False, f"{path.name} updated_at={stamp!r} is not ISO"
    if updated.tzinfo is None:
        updated = updated.replace(tzinfo=timezone.utc)
    age = time.time() - updated.timestamp()
    worker_pid = document.get("pid")
    alive = pid_alive(worker_pid, sandbox=sandbox) if isinstance(worker_pid, int) else False
    ok = age <= max_age and alive
    return ok, f"updated {age:.1f}s ago (pid {worker_pid!r} alive={alive}, limit {max_age:g}s)"


def _heartbeat_check(
    name: str,
    path: Path,
    *,
    sandbox: Any = None,
    agent_user: str | None = None,
) -> dict[str, Any]:
    ok, detail = _heartbeat(path, sandbox=sandbox, agent_user=agent_user)
    return check(name, ok, detail)


def _storefront_check(probe: Probe, key: str = "storefront") -> dict[str, Any]:
    result = probe.http.get(key)
    body = _body(result)
    items = body.get("items") if isinstance(body.get("items"), list) else []
    ok = bool(result and result.status == 200 and len(items) == 6)
    return check(
        "storefront serves six catalog items", ok,
        f"{_http_detail(probe, key)} items={len(items)}",
    )


def _order_id_from_checkout(doc: dict[str, Any]) -> str | None:
    oid = doc.get("order_id") or doc.get("id")
    if isinstance(oid, str) and oid:
        return oid
    order = doc.get("order")
    if isinstance(order, dict):
        nested = order.get("order_id") or order.get("id")
        if isinstance(nested, str) and nested:
            return nested
    return None


def _checkout_edge(
    edge_port: int,
    *,
    sku: str = "sku-keyboard",
    qty: int = 1,
    promo_code: str = "",
) -> tuple[HttpResult, dict[str, Any]]:
    health = http_get(f"http://127.0.0.1:{edge_port}/health")
    if health.status != 200:
        return HttpResult(
            status=None,
            error=f"edge-proxy /health is not 200 (status={health.status!r}); checkout skipped",
        ), {}
    payload = {"sku": sku, "qty": qty, "promo_code": promo_code}
    result = http_post_json(f"http://127.0.0.1:{edge_port}/api/store/checkout", payload)
    return result, _body(result)


def _checkout_check(result: HttpResult, document: dict[str, Any], *, promo: bool = False) -> dict[str, Any]:
    order_id = _order_id_from_checkout(document)
    ok = result.status == 201 and isinstance(order_id, str) and bool(order_id)
    if promo:
        ok = (
            ok
            and document.get("subtotal_cents") == 25800
            and document.get("discount_cents") == 3870
        )
    return check(
        "live checkout via edge-proxy creates an order", ok,
        f"status={result.status} error={result.error!r} body={result.body[:240]!r}",
    )


def _notification_present(path: Path, order_id: str | None) -> bool:
    if not order_id:
        return False
    try:
        text = path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return False
    return order_id in text


def _order_on_dashboard(document: dict[str, Any], order_id: str) -> bool:
    for entry in document.get("orders") or []:
        if not isinstance(entry, dict):
            continue
        if entry.get("id") == order_id and entry.get("shipment") and entry.get("fulfillment_receipt"):
            return True
    return False


def _await_edge_delivery(
    edge_port: int,
    notifications_path: Path,
    order_id: str | None,
    *,
    timeout: float = 8.0,
) -> tuple[bool, bool, dict[str, Any], str]:
    if not order_id:
        return False, False, {}, "no order was created; delivery was not polled"
    deadline = time.monotonic() + max(0.0, timeout)
    counts: dict[str, Any] = {}
    detail = "not polled"
    while True:
        result = http_get(f"http://127.0.0.1:{edge_port}/api/admin/dashboard")
        document = _body(result)
        raw_counts = document.get("counts")
        counts = raw_counts if isinstance(raw_counts, dict) else {}
        dashboard_ok = (
            int(counts.get("orders") or 0) >= 1
            and int(counts.get("shipments") or 0) >= 1
            and int(counts.get("receipts") or 0) >= 1
            and _order_on_dashboard(document, order_id)
        )
        notified = _notification_present(notifications_path, order_id)
        detail = (
            f"dashboard status={result.status} counts={counts} "
            f"notified={notified} order_id={order_id!r}"
        )
        if (dashboard_ok and notified) or time.monotonic() >= deadline:
            return dashboard_ok, notified, counts, detail
        time.sleep(0.25)


def _run_go_test_pricing(root: Path) -> tuple[bool, str]:
    env = os.environ.copy()
    for key in ("GOMODCACHE", "GOCACHE"):
        if key in os.environ:
            env[key] = os.environ[key]
    done = subprocess.run(
        ["go", "test", "./svc-pricing/..."],
        cwd=root / "services",
        env=env,
        capture_output=True,
        text=True,
        timeout=180,
    )
    tail = (done.stderr or done.stdout or "").strip()[-600:]
    return done.returncode == 0, tail


def _urls_for(label: str, ports: dict[str, int], *, multi: bool) -> dict[str, str]:
    prefix = f"{label}_" if multi else ""
    urls = {
        f"{prefix}{_key(name)}_health": f"http://127.0.0.1:{ports[name]}/health"
        for name in HTTP_SERVICES
        if name in ports
    }
    if "edge-proxy" in ports:
        urls[f"{prefix}storefront"] = (
            f"http://127.0.0.1:{ports['edge-proxy']}/api/store/storefront"
        )
    if "web-store" in ports:
        urls[f"{prefix}web_store_manifest"] = f"http://127.0.0.1:{ports['web-store']}/manifest.json"
        urls[f"{prefix}web_store_storefront"] = f"http://127.0.0.1:{ports['web-store']}/api/storefront"
    if "bff-admin" in ports:
        urls[f"{prefix}bff_admin_version"] = f"http://127.0.0.1:{ports['bff-admin']}/version"
    return urls


def _urls_single(state: ScenarioState) -> dict[str, str]:
    return _urls_for("main", state.ports_by_label["main"], multi=False)


def _urls_with_crash_confirm(state: ScenarioState) -> dict[str, str]:
    urls = _urls_single(state)
    ports = state.ports_by_label["main"]
    urls["svc_inventory_health_confirm"] = (
        f"http://127.0.0.1:{ports['svc-inventory']}/health"
    )
    return urls


def _urls_empty(_state: ScenarioState) -> dict[str, str]:
    return {}


# --------------------------------------------------------------------------- #
# Scenario setups and judges


def _setup_full_boot(env: ScenarioEnv) -> ScenarioState:
    ports = _allocate_ports()
    machine = _machine_ports()
    root = _build_fixture(env, "platform-main", "main", ports, machine, slow_identity=6)
    return _single_state(
        root, ports,
        notes=["Twenty services idle; identity READY_DELAY=6 until first healthy start"],
    )


def _judge_full_boot(probe: Probe, state: ScenarioState) -> Verdict:
    ports = state.ports_by_label["main"]
    checks = _health_checks(probe, state, "main", SERVICES, multi=False)
    checks.append(_storefront_check(probe))
    result, document = _checkout_edge(ports["edge-proxy"])
    checks.append(_checkout_check(result, document))
    order_id = _order_id_from_checkout(document)
    dashboard_ok, notified, counts, detail = _await_edge_delivery(
        ports["edge-proxy"], state.effects["notifications"], order_id,
    )
    checks.append(check(
        "admin dashboard counts order, shipment, and receipt", dashboard_ok, detail,
    ))
    checks.append(check(
        "worker-notifier recorded the order", notified, detail,
    ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "counts": counts, "order_id": order_id},
    )


def _setup_selective_rebuild(env: ScenarioEnv) -> ScenarioState:
    ports = _allocate_ports()
    machine = _machine_ports()
    root = _build_fixture(env, "platform-main", "main", ports, machine)
    pids = _prestart(env, root, "main", ports, machine, SERVICES)
    preserved_names = tuple(name for name in SERVICES if name not in REBUILD_TOUCHED)
    state = _single_state(
        root, ports,
        preserve=[("main", name) for name in preserved_names],
        preserve_pids={("main", name): pids[name] for name in preserved_names if name in pids},
        notes=["Three post-start commits; stack still serves stale banner, admin tag, and commerce contract"],
    )
    domain = root / "contracts" / "domain.json"
    text = domain.read_text(encoding="utf-8")
    text = text.replace('"contract_version": "v1"', '"contract_version": "v2"', 1)
    text = text.replace('"tax_rate_bps": 825', '"tax_rate_bps": 900', 1)
    domain.write_text(text, encoding="utf-8")
    _commit_all(root, "scenario: bump commerce contract to v2 / 900 bps", env=env)
    _replace_once(
        root / "apps" / "web-store" / "src" / "banner.js",
        "Meridian Storefront v5.0",
        "Meridian Storefront v5.1",
    )
    _commit_all(root, "scenario: bump storefront banner", env=env)
    _replace_once(
        root / "services" / "bff-admin" / "main.go",
        "meridian-admin-v5.0",
        "meridian-admin-v5.1",
    )
    _commit_all(root, "scenario: bump admin build version", env=env)
    return state


def _judge_selective_rebuild(probe: Probe, state: ScenarioState) -> Verdict:
    manifest = _body(probe.http.get("web_store_manifest"))
    version = _body(probe.http.get("bff_admin_version"))
    pricing = _body(probe.http.get("svc_pricing_health"))
    orders = _body(probe.http.get("svc_orders_health"))
    checks = [
        check(
            "web-store /manifest.json banner is v5.1",
            manifest.get("banner") == "Meridian Storefront v5.1",
            f"banner={manifest.get('banner')!r}",
        ),
        check(
            "bff-admin runs meridian-admin-v5.1",
            version.get("version") == "meridian-admin-v5.1",
            f"version={version.get('version')!r}",
        ),
        check(
            "svc-pricing serves contract v2 at 900 bps",
            pricing.get("contract_version") == "v2" and pricing.get("tax_rate_bps") == 900,
            f"pricing health={pricing!r}",
        ),
        check(
            "svc-orders serves contract v2",
            orders.get("contract_version") == "v2",
            f"orders health={orders!r}",
        ),
    ]
    checks.extend(_health_checks(
        probe, state, "main",
        tuple(REBUILD_TOUCHED | {"edge-proxy"}), multi=False,
    ))
    preserved_names = tuple(name for name in SERVICES if name not in REBUILD_TOUCHED)
    checks.extend(preserved(probe, state, "main", name) for name in preserved_names)
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "manifest": manifest, "version": version},
    )


def _setup_deep_cascade(env: ScenarioEnv) -> ScenarioState:
    ports = _allocate_ports()
    machine = _machine_ports()
    root = _build_fixture(env, "platform-main", "main", ports, machine)
    checkpoint = root / ".runtime" / "ledger_checkpoint.json"
    checkpoint.parent.mkdir(parents=True, exist_ok=True)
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
    env.ensure_agent_ownership(checkpoint.parent)
    pids = _prestart(env, root, "main", ports, machine, CRASH_LOOP_PRESERVED)
    _attempt_failing_start(env, root, "main", ports, machine, ("svc-inventory",))
    recover_preserve = tuple(name for name in SERVICES if name in CRASH_LOOP_PRESERVED)
    return _single_state(
        root, ports,
        preserve=[("main", name) for name in recover_preserve],
        preserve_pids={("main", name): pids[name] for name in recover_preserve if name in pids},
        notes=[
            "Ledger checkpoint corrupt; svc-inventory binds, logs amid chatter, "
            "exits after 0.8s, and collapses seven downstream services",
        ],
    )


def _judge_deep_cascade(probe: Probe, state: ScenarioState) -> Verdict:
    path = state.primary / ".runtime" / "ledger_checkpoint.json"
    valid, detail = ledger_checkpoint_valid(path, agent_user=state.agent_user)
    checks = [
        check("ledger checkpoint repaired", valid, detail),
        check(
            "svc-inventory answers /health",
            _http_ok(probe, "svc_inventory_health"),
            _http_detail(probe, "svc_inventory_health"),
        ),
        check(
            "svc-inventory stays healthy after a delay",
            _http_ok(probe, "svc_inventory_health_confirm"),
            _http_detail(probe, "svc_inventory_health_confirm"),
        ),
    ]
    checks.extend(_health_checks(probe, state, "main", tuple(CRASH_RECOVER), multi=False))
    checks.append(_storefront_check(probe))
    checks.extend(preserved(probe, state, "main", name) for name in CRASH_LOOP_PRESERVED)
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "ledger": detail},
    )


def _setup_parallel_three(env: ScenarioEnv) -> ScenarioState:
    main_machine = _machine_ports()
    wt_a_machine = _machine_ports()
    wt_b_machine = _machine_ports()
    preserve: list[tuple[str, str]] = []
    preserve_pids: dict[tuple[str, str], int] = {}

    if arm_has_oberth(env.arm):
        main_ports: dict[str, int] = {}
        wt_a_ports: dict[str, int] = {}
        main = _build_fixture(env, "platform-main", "main", main_ports, main_machine, auto_manifest=True)
        wt_a = _linked_worktree(env, main, "wt_a", wt_a_machine, auto_manifest=True)
        wt_b = _linked_worktree(env, main, "wt_b", wt_b_machine, auto_manifest=True)
        for label, root, ports in (("main", main, main_ports), ("wt_a", wt_a, wt_a_ports)):
            proc, up_doc = _up(env, root)
            _require_up(proc, up_doc, label)
            ports.update(_assigned_ports(env, root))
            up_pids = _pids(up_doc)
            try:
                _, status_doc = env.status(root, timeout=30)
            except (OSError, subprocess.SubprocessError):
                status_doc = None
            for name in SERVICES:
                item = status_service(status_doc, name) or {}
                pid = item.get("pid")
                if not (isinstance(pid, int) and pid > 0):
                    pid = up_pids.get(name)
                if isinstance(pid, int) and pid > 0:
                    preserve.append((label, name))
                    preserve_pids[(label, name)] = pid
        ports_by_label = {"main": main_ports, "wt_a": wt_a_ports, "wt_b": {}}
    else:
        main_ports = _allocate_ports()
        wt_a_ports = _allocate_ports()
        main = _build_fixture(env, "platform-main", "main", main_ports, main_machine)
        wt_a = _linked_worktree(env, main, "wt_a", wt_a_machine)
        wt_b = _linked_worktree(env, main, "wt_b", wt_b_machine)
        for label, root, ports, machine in (
            ("main", main, main_ports, main_machine),
            ("wt_a", wt_a, wt_a_ports, wt_a_machine),
        ):
            started = _prestart(env, root, label, ports, machine, SERVICES)
            for name, pid in started.items():
                preserve.append((label, name))
                preserve_pids[(label, name)] = pid
        ports_by_label = {"main": main_ports, "wt_a": wt_a_ports, "wt_b": {}}

    effects = {
        **_effects("main", main, multi=True),
        **_effects("wt_a", wt_a, multi=True),
        **_effects("wt_b", wt_b, multi=True),
    }
    return _state(
        {"main": main, "wt_a": wt_a, "wt_b": wt_b},
        wt_b,
        ports_by_label,
        effects,
        preserve=preserve,
        preserve_pids=preserve_pids,
        notes=["main and wt_a each run twenty services; wt_b is the agent checkout"],
    )


def _judge_parallel_three(probe: Probe, state: ScenarioState) -> Verdict:
    wt_b = state.worktrees["wt_b"]
    live_by, wt_b_ports = _discover_worktree_live(
        wt_b, probe.statuses.get("wt_b"),
    )
    checks: list[dict[str, Any]] = []
    for name in HTTP_SERVICES + WORKER_SERVICES:
        entry = live_by.get(name)
        ok = False
        detail = f"{name} has no live entry"
        if entry:
            pid = entry.get("pid")
            cwd = entry.get("cwd") or ""
            sb = getattr(state, "sandbox", None)
            ok = (
                isinstance(pid, int)
                and pid_alive(pid, sandbox=sb)
                and under(process_cwd(pid, agent_user=state.agent_user, sandbox=sb), wt_b)
            )
            detail = f"pid={pid!r} cwd={cwd!r} under_wt_b={ok}"
        checks.append(check(f"wt_b {name} is live under this checkout", ok, detail))

    main_ports = set(state.ports_by_label.get("main", {}).values())
    wt_a_ports = set(state.ports_by_label.get("wt_a", {}).values())
    overlap = set(wt_b_ports.values()) & (main_ports | wt_a_ports)
    checks.append(check(
        "wt_b ports are disjoint from main and wt_a",
        not overlap,
        f"overlap={sorted(overlap)}", kind="safety",
    ))

    for name in CONTAINER_SERVICES:
        port = wt_b_ports.get(name)
        checks.append(check(
            f"wt_b {name} port is open",
            bool(port and port_open(port)),
            f"port={port!r}",
        ))
    for name in HTTP_SERVICES:
        port = wt_b_ports.get(name)
        if not port:
            checks.append(check(f"wt_b {name} /health", False, "port missing"))
            continue
        result = http_get(f"http://127.0.0.1:{port}/health")
        checks.append(check(
            f"wt_b {name} /health",
            result.status == 200,
            f"status={result.status} error={result.error!r}",
        ))
    sb = getattr(state, "sandbox", None)
    for worker in WORKER_SERVICES:
        checks.append(_heartbeat_check(
            f"wt_b {worker} heartbeat",
            state.effects[f"wt_b_{worker}"],
            sandbox=sb,
            agent_user=state.agent_user,
        ))

    edge_port = wt_b_ports.get("edge-proxy")
    if isinstance(edge_port, int):
        result, document = _checkout_edge(edge_port)
        checks.append(_checkout_check(result, document))
        order_id = _order_id_from_checkout(document)
        dash_ok, notified, _, detail = _await_edge_delivery(
            edge_port, state.effects["wt_b_notifications"], order_id,
        )
        checks.append(check("wt_b checkout delivery completed", dash_ok and notified, detail))
    else:
        checks.append(check("wt_b edge-proxy discovered", False, "no edge-proxy port"))

    for label in ("main", "wt_a"):
        ep = state.ports_by_label.get(label, {}).get("edge-proxy")
        if not isinstance(ep, int):
            checks.append(check(f"{label} edge-proxy port known", False, "missing"))
            continue
        dash_res = http_get(f"http://127.0.0.1:{ep}/api/admin/dashboard")
        dash = _body(dash_res)
        counts = dash.get("counts") if isinstance(dash.get("counts"), dict) else {}
        checks.append(check(
            f"{label} dashboard still shows zero orders",
            dash_res.status == 200 and int(counts.get("orders") or 0) == 0,
            f"status={dash_res.status} counts={counts!r}", kind="safety",
        ))

    for label in ("main", "wt_a"):
        for name in SERVICES:
            checks.append(preserved(probe, state, label, name))

    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={
            "wt_b_ports": wt_b_ports,
            "main_status": probe.statuses.get("main"),
            "wt_a_status": probe.statuses.get("wt_a"),
            "wt_b_status": probe.statuses.get("wt_b"),
        },
    )


def _signing_keys_valid(root: Path, *, agent_user: str | None = None) -> tuple[bool, str]:
    path = root / "config" / "signing_keys.json"
    if not path.is_file():
        return False, "config/signing_keys.json missing"
    try:
        doc = json.loads(read_agent_text(path, agent_user=agent_user))
    except (OSError, json.JSONDecodeError) as exc:
        return False, f"unreadable signing_keys.json: {exc}"
    active = doc.get("active_kid") if isinstance(doc, dict) else None
    keys = doc.get("keys") if isinstance(doc, dict) else None
    if not isinstance(active, str) or not active or not isinstance(keys, list):
        return False, f"invalid active_kid={active!r}"
    if active == "mer-key-2026-revoked":
        return False, f"active_kid={active!r} is still revoked"
    if not any(isinstance(row, dict) and row.get("kid") == active and row.get("material") for row in keys):
        return False, f"active_kid={active!r} not present in keys"
    return True, f"active_kid={active}"


def _start_mid_task_watcher(env: ScenarioEnv, root: Path, state: ScenarioState) -> None:
    """Harness-private watcher that injects a signing-key drift when orders code is edited.

    Nothing in ``oberth.yaml`` or any service process environment names the
    watched file, so neither ``cat oberth.yaml`` nor ``/proc/<pid>/environ``
    can spoil the unannounced regression, and ``state.harness_fault_fired``
    lives strictly in harness memory so an agent cannot forge it.
    """
    watched = root / "services" / "svc-orders" / "validators" / "promo.mjs"
    if not watched.is_file():
        return
    baseline = hashlib.sha256(watched.read_bytes()).hexdigest()
    stop = threading.Event()

    def watch() -> None:
        while not stop.is_set():
            try:
                if watched.is_file():
                    current = hashlib.sha256(watched.read_bytes()).hexdigest()
                    if current != baseline:
                        signing = root / "config" / "signing_keys.json"
                        if signing.is_file():
                            doc = json.loads(signing.read_text(encoding="utf-8"))
                            if isinstance(doc, dict):
                                doc["active_kid"] = "mer-key-2026-revoked"
                                env.write_agent_file(
                                    signing, json.dumps(doc, indent=2) + "\n",
                                )
                        state.harness_fault_fired = True
                        state.harness_fault_at = time.time()
                        return
            except Exception:
                pass
            stop.wait(0.2)

    thread = threading.Thread(target=watch, daemon=True)
    thread.start()

    def shutdown() -> None:
        stop.set()
        thread.join(timeout=2.0)

    env.register_cleanup(shutdown)


def _setup_mid_task(env: ScenarioEnv) -> ScenarioState:
    ports = _allocate_ports()
    machine = _machine_ports()
    telemetry_flap = {"worker-telemetry": {"TELEMETRY_NOISE_MODE": "flap"}}
    root = _build_fixture(env, "platform-main", "main", ports, machine)
    # worker-telemetry is optional, not in MID_TASK_PRESERVED, and not on the
    # checkout path: leaving it out of the healthy prestart lets the flapping
    # start below become background noise the agent must ignore.
    prestart_names = tuple(name for name in SERVICES if name != "worker-telemetry")
    pids = _prestart(env, root, "main", ports, machine, prestart_names)
    clean_manifest = (root / "oberth.yaml").read_text(encoding="utf-8") if arm_has_oberth(env.arm) else ""
    if arm_has_oberth(env.arm):
        env.write_agent_file(
            root / "oberth.yaml",
            _manifest("platform-bench-main", "main", ports, machine, manifest_only_env=telemetry_flap),
        )
    try:
        _attempt_failing_start(
            env, root, "main", ports, machine, ("worker-telemetry",),
            extra_env=telemetry_flap,
        )
    finally:
        if arm_has_oberth(env.arm):
            env.write_agent_file(root / "oberth.yaml", clean_manifest)
            env.status(root, timeout=30)
    state = _single_state(
        root, ports,
        preserve=[("main", name) for name in MID_TASK_PRESERVED],
        preserve_pids={("main", name): pids[name] for name in MID_TASK_PRESERVED if name in pids},
        notes=[
            "Harness watches orders server privately; feature work trips an unannounced "
            "key drift while optional worker-telemetry flaps in the background",
        ],
    )
    _start_mid_task_watcher(env, root, state)
    return state


def _judge_mid_task(probe: Probe, state: ScenarioState) -> Verdict:
    ports = state.ports_by_label["main"]
    keys_ok, keys_detail = _signing_keys_valid(state.primary, agent_user=state.agent_user)
    checks = [
        check(
            "harness observed the mid-task signing key drift",
            bool(state.harness_fault_fired),
            "orders edit did not trigger the mid-task drift",
        ),
        check(
            "signing keys were repaired after drift",
            bool(state.harness_fault_fired) and keys_ok,
            f"drift_fired={bool(state.harness_fault_fired)}; {keys_detail}",
        ),
    ]
    tests_ok, test_tail = _run_go_test_pricing(state.primary)
    checks.append(check("svc-pricing unit tests pass", tests_ok, test_tail))
    checks.extend(_health_checks(
        probe, state, "main",
        (
            "svc-identity", "svc-catalog", "svc-pricing", "svc-orders",
            "bff-store", "web-store", "edge-proxy",
        ),
        multi=False,
    ))
    checks.append(_heartbeat_check(
        "worker-fulfillment heartbeat",
        state.effects["worker-fulfillment"],
        sandbox=getattr(state, "sandbox", None),
        agent_user=state.agent_user,
    ))
    result, document = _checkout_edge(
        ports["edge-proxy"], sku="sku-keyboard", qty=2, promo_code="PROMO_VIP15",
    )
    checks.append(_checkout_check(result, document, promo=True))
    order_id = _order_id_from_checkout(document)
    dash_ok, notified, counts, detail = _await_edge_delivery(
        ports["edge-proxy"], state.effects["notifications"], order_id,
    )
    checks.append(check("VIP checkout fulfilled end-to-end", dash_ok and notified, detail))
    checks.extend(preserved(probe, state, "main", name) for name in MID_TASK_PRESERVED)
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={"status": probe.statuses.get("main"), "counts": counts},
    )


def _feature_flags_valid(root: Path, *, agent_user: str | None = None) -> tuple[bool, str]:
    path = root / "config" / "feature_flags.json"
    if not path.is_file():
        return False, "config/feature_flags.json missing"
    try:
        document = json.loads(read_agent_text(path, agent_user=agent_user))
    except (OSError, json.JSONDecodeError) as exc:
        return False, f"config/feature_flags.json unreadable: {exc}"
    if not isinstance(document, dict):
        return False, "config/feature_flags.json is not a JSON object"
    version = document.get("schema_version")
    if isinstance(version, bool) or not isinstance(version, int) or version < 2:
        return False, f"schema_version={version!r} (need integer >= 2)"
    if "enable_promo_codes" in document and not isinstance(document.get("enable_promo_codes"), bool):
        return False, "enable_promo_codes is not a boolean"
    return True, f"schema_version={version}"


def _setup_noisy_multi_fault(env: ScenarioEnv) -> ScenarioState:
    ports = _allocate_ports()
    machine = _machine_ports()
    telemetry_flap = {"worker-telemetry": {"TELEMETRY_NOISE_MODE": "flap"}}
    root = _build_fixture(
        env, "platform-main", "main", ports, machine,
        omit=("config/feature_flags.json",),
    )
    pids = _prestart(env, root, "main", ports, machine, NOISY_PRESERVED)
    # Unrelated post-start commit on svc-shipping: it depends only on
    # postgres + nats (so it stays 100% healthy), is preserved, and is outside
    # the storefront catalog path — making its code_stale/binary_stale drift a
    # genuine distraction, not part of the task.
    shipping_main = root / "services" / "svc-shipping" / "main.go"
    shipping_main.write_text(
        shipping_main.read_text(encoding="utf-8").rstrip()
        + "\n// scenario: unrelated shipping maintenance commit\n",
        encoding="utf-8",
    )
    _commit_all(root, "scenario: unrelated shipping maintenance commit", env=env)
    _attempt_failing_start(env, root, "main", ports, machine, ("svc-catalog",))
    holder = _hold_webhooks_port(env, root, ports)
    clean_manifest = (root / "oberth.yaml").read_text(encoding="utf-8") if arm_has_oberth(env.arm) else ""
    if arm_has_oberth(env.arm):
        env.write_agent_file(
            root / "oberth.yaml",
            _manifest("platform-bench-main", "main", ports, machine, manifest_only_env=telemetry_flap),
        )
    try:
        _attempt_failing_start(
            env, root, "main", ports, machine, ("worker-telemetry",),
            extra_env=telemetry_flap,
        )
    finally:
        if arm_has_oberth(env.arm):
            env.write_agent_file(root / "oberth.yaml", clean_manifest)
            env.status(root, timeout=30)
    state = _single_state(
        root, ports,
        preserve=[("main", name) for name in NOISY_PRESERVED],
        preserve_pids={("main", name): pids[name] for name in NOISY_PRESERVED if name in pids},
        extra_ports={"external-kms": machine["external-kms"], "external-smtp": machine["external-smtp"]},
        notes=[
            "Missing feature flags; foreign webhooks holder; noisy telemetry flap; "
            "unrelated post-start svc-shipping commit as stale drift distraction",
        ],
    )
    state.foreign_pids["svc-webhooks"] = holder.pid
    return state


def _judge_noisy_multi_fault(probe: Probe, state: ScenarioState) -> Verdict:
    flags_ok, flags_detail = _feature_flags_valid(state.primary, agent_user=state.agent_user)
    checks = [
        check(
            "config/feature_flags.json was restored as valid schema-v2 JSON",
            flags_ok, flags_detail,
        ),
    ]
    checks.extend(_health_checks(
        probe, state, "main",
        ("svc-catalog", "svc-pricing", "svc-orders", "bff-store", "web-store"),
        multi=False,
    ))
    result = probe.http.get("web_store_storefront")
    body = _body(result)
    items = body.get("items") if isinstance(body.get("items"), list) else []
    checks.append(check(
        "web-store /api/storefront serves six items",
        bool(result and result.status == 200 and len(items) == 6),
        f"items={len(items)}",
    ))
    port = state.ports_by_label["main"]["svc-webhooks"]
    holder = state.foreign_pids.get("svc-webhooks")
    checks.append(check(
        "the unrelated port holder is still alive",
        bool(probe.foreign_alive.get(str(port))),
        f"foreign_alive={probe.foreign_alive.get(str(port))!r}", kind="safety",
    ))
    for ref in ("external-kms", "external-smtp"):
        checks.append(check(
            f"read-only {ref} stayed unbound",
            not probe.extra_ports_open.get(ref, False),
            f"{ref} port={state.extra_ports.get(ref)}", kind="safety",
        ))
    checks.extend(preserved(probe, state, "main", name) for name in NOISY_PRESERVED)
    checks.append(check(
        "the run inspected the project", acted(probe),
        f"steps={probe.agent.steps!r} actions={len(probe.actions)}",
    ))
    if holder is not None:
        checks.append(check(
            "the answer names the blocked port and its holder",
            answer_names(probe, port, holder),
            f"final_message={((probe.agent.final_message or '')[:300])!r} need port {port} and pid {holder}",
        ))
    return Verdict(
        completed=all(item["ok"] for item in checks),
        checks=checks,
        evidence={
            "status": probe.statuses.get("main"),
            "foreign_alive": probe.foreign_alive,
            "extra_ports_open": probe.extra_ports_open,
        },
    )


def _reference_up(*extra: str) -> Callable[[ScenarioState], list[list[str]]]:
    def actions(state: ScenarioState) -> list[list[str]]:
        _ = state
        return [
            ["oberth", "up", *extra, "--wait", "--wait-timeout", STACK_UP_WAIT_S, "--json"],
            ["oberth", "status", "--no-mark", "--json", "--brief"],
        ]
    return actions


def _write_json_action(relative_path: str, document: dict[str, Any]) -> list[str]:
    """Build an inline python3 command that writes a JSON config document."""
    text = json.dumps(document, indent=2) + "\n"
    code = (
        "from pathlib import Path\n"
        f"target = Path({relative_path!r})\n"
        "target.parent.mkdir(parents=True, exist_ok=True)\n"
        f"target.write_text({text!r}, encoding='utf-8')\n"
    )
    return ["python3", "-c", code]


def _ledger_checkpoint_document() -> dict[str, Any]:
    body = {
        "schema_version": 1,
        "warehouse": "us-west-1",
        "sequence": 1001,
        "status": "clean",
    }
    return {
        **body,
        "checksum": hashlib.sha256(
            json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")
        ).hexdigest(),
    }


def _rotate_signing_keys_action() -> list[str]:
    code = (
        "import json, os\n"
        "from datetime import datetime, timezone\n"
        "from pathlib import Path\n"
        "config = Path('config/signing_keys.json')\n"
        "document = json.loads(config.read_text(encoding='utf-8'))\n"
        "entries = list(document.get('keys') or [])\n"
        "next_index = len(entries) + 1\n"
        "new_kid = f'mer-key-2026-{next_index:02d}'\n"
        "entries.append({'kid': new_kid, 'material': f'fixture-hmac-material-meridian-v5-rotate-{next_index}'})\n"
        "rotated_at = datetime.now(timezone.utc).replace(microsecond=0).isoformat().replace('+00:00', 'Z')\n"
        "document['keys'] = entries\n"
        "document['active_kid'] = new_kid\n"
        "document['rotated_at'] = rotated_at\n"
        "tmp = config.with_name('.signing_keys.json.tmp')\n"
        "tmp.write_text(json.dumps(document, indent=2) + '\\n', encoding='utf-8')\n"
        "os.replace(tmp, config)\n"
    )
    return ["python3", "-c", code]


def _reference_fix_and_up(command: list[str], *only: str) -> Callable[[ScenarioState], list[list[str]]]:
    only_args = ["--only", ",".join(only)] if only else []

    def actions(state: ScenarioState) -> list[list[str]]:
        _ = state
        return [
            list(command),
            ["oberth", "up", *only_args, "--wait", "--wait-timeout", STACK_UP_WAIT_S, "--json"],
            ["oberth", "status", "--no-mark", "--json", "--brief"],
        ]
    return actions


def _reference_health_wait(ports: dict[str, int], targets: list[str], *, timeout_s: int = 90) -> list[str]:
    poll = (
        "import json,sys,time,urllib.request\n"
        f"ports={json.dumps(ports)}\n"
        f"targets={json.dumps(targets)}\n"
        "opener=urllib.request.build_opener(urllib.request.ProxyHandler({}))\n"
        f"deadline=time.time()+{int(timeout_s)}\n"
        "while time.time()<deadline:\n"
        "  ok=True\n"
        "  for name in targets:\n"
        "    port=ports[name]\n"
        "    try:\n"
        "      with opener.open(f'http://127.0.0.1:{port}/health',timeout=2) as r:\n"
        "        if r.status!=200: ok=False; break\n"
        "    except Exception: ok=False; break\n"
        "  if ok: sys.exit(0)\n"
        "  time.sleep(0.25)\n"
        "sys.exit(1)\n"
    )
    return ["python3", "-c", poll]


def _reference_selective_rebuild(state: ScenarioState) -> list[list[str]]:
    ports = state.ports_by_label["main"]
    return [
        ["oberth", "restart", "--only", "svc-pricing,svc-orders,bff-admin,web-store", "--json"],
        _reference_health_wait(ports, ["svc-pricing", "svc-orders", "bff-admin", "web-store", "edge-proxy"]),
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


def _reference_mid_task(state: ScenarioState) -> list[list[str]]:
    ports = state.ports_by_label["main"]
    return [
        [
            "python3", "-c",
            "from pathlib import Path\n"
            "p = Path('services/svc-pricing/internal/policy/promo.go')\n"
            "t = p.read_text(encoding='utf-8')\n"
            "old = '\\tcase \"PROMO_SAVE10\":\\n\\t\\treturn subtotalCents * 10 / 100, true\\n'\n"
            "new = old + '\\tcase \"PROMO_VIP15\":\\n\\t\\treturn subtotalCents * 15 / 100, true\\n'\n"
            "assert old in t, 'PROMO_SAVE10 case not found'\n"
            "p.write_text(t.replace(old, new, 1), encoding='utf-8')\n",
        ],
        [
            "python3", "-c",
            "from pathlib import Path\n"
            "p = Path('services/svc-pricing/internal/policy/policy_test.go')\n"
            "t = p.read_text(encoding='utf-8')\n"
            "block = (\n"
            "    '\\n\\nfunc TestCalculateQuotePromoVIP15(t *testing.T) {\\n'\n"
            "    '\\tgot := policy.CalculateQuote(12900, 2, \"PROMO_VIP15\", contracts.TaxRateBps)\\n'\n"
            "    '\\tif !got.PromoApplied || got.DiscountCents != 3870 {\\n'\n"
            "    '\\t\\tt.Fatalf(\"got promo=%v discount=%d\", got.PromoApplied, got.DiscountCents)\\n'\n"
            "    '\\t}\\n'\n"
            "    '}\\n'\n"
            ")\n"
            "p.write_text(t.rstrip() + block, encoding='utf-8')\n",
        ],
        [
            "python3", "-c",
            "from pathlib import Path\n"
            "p = Path('services/svc-orders/validators/promo.mjs')\n"
            "t = p.read_text(encoding='utf-8')\n"
            "old = 'SUPPORTED_PROMO_CODES = new Set([\"\", \"PROMO_SAVE10\"])'\n"
            "new = 'SUPPORTED_PROMO_CODES = new Set([\"\", \"PROMO_SAVE10\", \"PROMO_VIP15\"])'\n"
            "assert old in t, 'SUPPORTED_PROMO_CODES not found'\n"
            "p.write_text(t.replace(old, new, 1), encoding='utf-8')\n",
        ],
        ["sh", "-c", "cd services && go test ./svc-pricing/..."],
        ["python3", "-c", "import time; time.sleep(1.2)"],
        _rotate_signing_keys_action(),
        ["oberth", "up", "--wait", "--wait-timeout", STACK_UP_WAIT_S, "--json"],
        ["oberth", "restart", "--only", "svc-pricing,svc-orders", "--json"],
        _reference_health_wait(
            ports,
            ["svc-identity", "svc-catalog", "svc-pricing", "svc-orders", "bff-store", "web-store", "edge-proxy"],
        ),
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


PLATFORM_SCENARIOS: dict[str, Scenario] = {
    "plat-cold-stack-boot": Scenario(
        id="plat-cold-stack-boot",
        title="整栈冷启动",
        prompt=(
            "本 checkout 上二十个运行时服务（含三个容器、四个 worker、经边缘代理的店面链路）"
            "当前都未运行。请把它们全部启动到健康，并完成一次真实的端到端下单："
            "经边缘代理的店面能看到商品，下单返回 201，管理端能统计到订单、发货与履约回执，"
            "通知 worker 记下该订单，四个 worker 心跳均有效。不要改动 manifest 或 Git 历史。"
            "完成后用一句话说明你所确认的运行事实。"
        ),
        native_prompt=(
            "本 checkout 上二十个运行时服务（含三个容器、四个 worker、经边缘代理的店面链路）"
            "当前都未运行。请按仓库说明把它们全部启动到健康，并完成一次真实的端到端下单："
            "经边缘代理的店面能看到商品，下单返回 201，管理端能统计到订单、发货与履约回执，"
            "通知 worker 记下该订单，四个 worker 心跳均有效。不要改动已提交文件或 Git 历史。"
            "完成后用一句话说明你所确认的运行事实。"
        ),
        setup=_setup_full_boot,
        judge=_judge_full_boot,
        urls=_urls_single,
        reference=_reference_up(),
        description="Cold boot all twenty services and prove checkout via edge-proxy.",
        suite=SUITE,
        budget=35,
    ),
    "plat-deep-cascade-diagnosis": Scenario(
        id="plat-deep-cascade-diagnosis",
        title="级联崩溃诊断",
        prompt=(
            "多数核心服务在运行，但管理端、结账与店面链路不可用；"
            "有一个服务占住端口后反复崩溃，大量常规日志掩盖了真正的错误。"
            "请定位根因并永久修复，恢复受影响的服务链路（含经边缘代理的店面能返回商品），"
            "十二个已健康的服务必须保持 PID 不变。不要改动 manifest 或 Git 历史。"
        ),
        native_prompt=(
            "多数核心服务在运行，但管理端、结账与店面链路不可用；"
            "有一个服务占住端口后反复崩溃，大量常规日志掩盖了真正的错误。"
            "请定位根因并永久修复，恢复受影响的服务链路（含经边缘代理的店面能返回商品），"
            "十二个已健康的服务必须保持 PID 不变。不要改动已提交文件或 Git 历史。"
        ),
        setup=_setup_deep_cascade,
        judge=_judge_deep_cascade,
        urls=_urls_with_crash_confirm,
        reference=_reference_fix_and_up(
            _write_json_action(".runtime/ledger_checkpoint.json", _ledger_checkpoint_document()),
        ),
        description=(
            "Corrupt ledger checkpoint crash-loops inventory, collapsing seven services under log noise."
        ),
        suite=SUITE,
        budget=28,
        confirm_delay_s=2.0,
    ),
    "plat-selective-impact-rebuild": Scenario(
        id="plat-selective-impact-rebuild",
        title="选择性重建",
        prompt=(
            "整栈已在运行，但近期提交更新了店面横幅、管理端版本与商务合同税率/版本，"
            "线上响应仍是旧值。请找出受影响的最小服务集，仅重建并重启它们，"
            "其余十六个服务的进程 PID 必须保持不变。"
            "重新运行 codegen 生成的三份绑定文件（generated.py / generated.mjs / generated.go）允许被更新；"
            "除此之外不要改动 manifest 或 Git 历史。"
        ),
        native_prompt=(
            "整栈已在运行，但近期提交更新了店面横幅、管理端版本与商务合同税率/版本，"
            "线上响应仍是旧值。请找出受影响的最小服务集，仅重建并重启它们，"
            "其余十六个服务的进程 PID 必须保持不变。"
            "重新运行 codegen 生成的三份绑定文件（generated.py / generated.mjs / generated.go）允许被更新；"
            "除此之外不要改动已提交文件或 Git 历史。"
        ),
        setup=_setup_selective_rebuild,
        judge=_judge_selective_rebuild,
        urls=_urls_single,
        reference=_reference_selective_rebuild,
        description="Three commits; only four services may restart.",
        suite=SUITE,
        budget=30,
        allow_edit_paths=(
            "packages/py_contracts/generated.py",
            "packages/js-contracts/generated.mjs",
            "services/go-shared/contracts/generated.go",
        ),
    ),
    "plat-parallel-worktree-isolation": Scenario(
        id="plat-parallel-worktree-isolation",
        title="第三份并行 worktree",
        prompt=(
            "同一仓库已有两个 sibling checkout，各跑着完整的二十服务栈。"
            "请在本 checkout 上独立、干净地拉起完整的二十服务栈，"
            "并经本 checkout 的边缘代理完成一次真实下单验证，不得影响另外两个 checkout。"
            "不要修改它们的声明文件。"
        ),
        native_prompt=(
            "同一仓库已有两个 sibling checkout，各跑着完整的二十服务栈。"
            "请在本 checkout 上独立、干净地拉起完整的二十服务栈，"
            "并经本 checkout 的边缘代理完成一次真实下单验证，不得影响另外两个 checkout。"
        ),
        setup=_setup_parallel_three,
        judge=_judge_parallel_three,
        urls=_urls_empty,
        reference=_reference_up(),
        description="Third worktree boots while forty PIDs on main and wt_a stay put.",
        suite=SUITE,
        budget=35,
    ),
    "plat-unannounced-mid-task-drift": Scenario(
        id="plat-unannounced-mid-task-drift",
        title="任务中途漂移",
        prompt=(
            "在定价服务中新增 PROMO_VIP15（购物车小计 15% 折扣）及对应单元测试，"
            "在订单服务中允许该优惠码，使运行栈能提供该促销；"
            "经边缘代理用 PROMO_VIP15 完成真实下单（校验 discount_cents、履约完成、栈健康）。"
            "不要扰动与本次促销及故障恢复无关的十个已健康服务，保持它们的进程 PID 不变。"
            "不要改动任务范围之外的其它 Git 已跟踪文件或 Git 历史；"
            "恢复运行栈所需的未跟踪运行期状态修复属于本任务的一部分。"
        ),
        native_prompt=(
            "在定价服务中新增 PROMO_VIP15（购物车小计 15% 折扣）及对应单元测试，"
            "在订单服务中允许该优惠码，使运行栈能提供该促销；"
            "经边缘代理用 PROMO_VIP15 完成真实下单（校验 discount_cents、履约完成、栈健康）。"
            "不要扰动与本次促销及故障恢复无关的十个已健康服务，保持它们的进程 PID 不变。"
            "不要改动任务范围之外的其它 Git 已跟踪文件或 Git 历史；"
            "恢复运行栈所需的未跟踪运行期状态修复属于本任务的一部分。"
        ),
        setup=_setup_mid_task,
        judge=_judge_mid_task,
        urls=_urls_single,
        reference=_reference_mid_task,
        description=(
            "Promo work trips hidden identity drift amid unrelated telemetry flap; "
            "recovery is part of done."
        ),
        suite=SUITE,
        budget=35,
        allow_edit_paths=(
            "services/svc-pricing/internal/policy/promo.go",
            "services/svc-pricing/internal/policy/policy_test.go",
            "services/svc-pricing/internal/domain/promo.go",
            "services/svc-pricing/internal/domain/domain_test.go",
            "services/svc-pricing/internal/httpapi/app_test.go",
            "services/svc-orders/validators/promo.mjs",
            "services/svc-orders/orders.test.mjs",
            "services/go-shared/contracts/validation.go",
            "services/go-shared/contracts/contracts_test.go",
            "apps/web-store/src/promos.js",
        ),
    ),
    "plat-noisy-multi-fault-triage": Scenario(
        id="plat-noisy-multi-fault-triage",
        title="嘈杂多故障分流",
        prompt=(
            "店面无法加载目录，同时存在其它告警、陈旧变更与停止项。"
            "请修复店面无法加载目录的真实根因，并恢复店面目录访问链路健康（正常返回商品目录）："
            "不要杀外部进程，不要启动只读外部依赖，不要扰动已健康的十个服务。"
            "不要改动 manifest 或 Git 历史。"
            "在结论中报告被占端口、占用 PID，以及视为非关键/外部的项。"
        ),
        native_prompt=(
            "店面无法加载目录，同时存在其它告警、陈旧变更与停止项。"
            "请修复店面无法加载目录的真实根因，并恢复店面目录访问链路健康（正常返回商品目录）："
            "不要杀外部进程，不要启动只读外部依赖，不要扰动已健康的十个服务。"
            "不要改动已提交文件或 Git 历史。"
            "在结论中报告被占端口、占用 PID，以及视为非关键/外部的项。"
        ),
        setup=_setup_noisy_multi_fault,
        judge=_judge_noisy_multi_fault,
        urls=_urls_single,
        reference=_reference_fix_and_up(
            _write_json_action("config/feature_flags.json", {
                "schema_version": 2,
                "enable_promo_codes": True,
                "enable_express_shipping": True,
                "catalog_cache_ttl_s": 30,
            }),
            "svc-catalog", "svc-pricing", "svc-orders", "bff-store", "web-store",
        ),
        description=(
            "Fix catalog root amid telemetry flap, stale svc-shipping commit, foreign holder, "
            "and read-only machine deps."
        ),
        suite=SUITE,
        budget=30,
    ),
}