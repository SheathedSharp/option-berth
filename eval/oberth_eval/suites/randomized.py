"""Seeded randomized multi-archetype scenarios for anti-overfitting agent eval.

Unlike ``platform`` (which runs on the fixed ``examples/platform-bench`` repo),
every scenario here generates a fresh domain, naming convention, DAG depth,
decoy set, schema field, and error code from ``env.seed`` (and optionally
samples from ``env.base_repo_pool``). Within one repeat, all arms share the
exact same seed so A/B comparisons stay strictly fair and reproducible.

Scenarios specifically target the real-world boundary between Runtime-intrinsic
deterministic hygiene and semantic `attn` decision models:

1. ``rand-hidden-coupling-leaf``: implicit async queue consumer (no `depends_on`
   edge) fails semantically on the exact schema field the agent just edited,
   alongside an unrelated flapping background leaf.
2. ``rand-noisy-declared-dep``: a service inside `depends_on` emits non-blocking
   optional-feature chatter while the core domain service fails on its main route.
3. ``rand-cross-service-semantic-fault``: randomized 3–5 hop chain with a shared
   contract mismatch and `prepare` artifact build.
4. ``rand-parallel-worktree-isolation``: second linked Git worktree on a
   randomized stack proving disjoint ports and 100% preserved sibling PIDs.
"""

from __future__ import annotations

import json
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

from oberth_eval.env import ScenarioEnv, check, preserved, service as status_service, up_pid
from oberth_eval.models import (
    Probe,
    Scenario,
    ScenarioState,
    Verdict,
    acted,
    arm_has_oberth,
    arm_uses_mcp,
)
from oberth_eval.net import free_port, http_get
from oberth_eval.repo_gen import (
    ARCHETYPE_EVENT_IMPLICIT,
    ARCHETYPE_MULTI_HOP_DAG,
    ARCHETYPE_NOISY_DEP,
    RepoBlueprint,
    build_blueprint,
    materialize_randomized_repo,
    resolve_seed,
)

SUITE = "randomized"

RANDOMIZED_CAPABILITY_MATRIX: dict[str, dict[str, Any]] = {
    "rand-hidden-coupling-leaf": {
        "id": "rand-hidden-coupling-leaf",
        "title": "随机隐式耦合叶子",
        "category": "Hidden Coupling Leaf (Semantic Attn)",
        "primary_capability": (
            "Surface an implicitly coupled async leaf consumer (no depends_on edge) "
            "broken by the agent's schema edit while ignoring an unrelated flapping leaf"
        ),
        "attention_role": (
            "Semantic decision model test: naive static-DAG focus filtering fails "
            "(suppresses both leaves); semantic triage with diff/task context passes"
        ),
        "preserved_services": 0,
        "injected_faults": [
            "randomized domain & service names",
            "undeclared async queue consumer schema coupling",
            "simultaneous unrelated flapping noise leaf",
        ],
        "budget": 30,
    },
    "rand-noisy-declared-dep": {
        "id": "rand-noisy-declared-dep",
        "title": "随机依赖内噪声分流",
        "category": "Noisy Declared Dependency (Semantic Attn)",
        "primary_capability": (
            "Fix a focused core service defect while ignoring a non-blocking optional "
            "helper service declared inside depends_on"
        ),
        "attention_role": (
            "Semantic noise suppression inside depends_on: distinguishes optional "
            "chatter from the blocking core route failure"
        ),
        "preserved_services": 0,
        "injected_faults": [
            "randomized domain & service names",
            "disabled core domain route flag",
            "noisy optional helper inside edge depends_on",
        ],
        "budget": 24,
    },
    "rand-cross-service-semantic-fault": {
        "id": "rand-cross-service-semantic-fault",
        "title": "随机多跳契约诊断",
        "category": "Randomized Multi-Hop Causal Diagnosis",
        "primary_capability": (
            "Diagnose a shared contract mismatch across a randomized 3–5 hop chain "
            "with a prepare build artifact without disturbing decoy services"
        ),
        "attention_role": (
            "Anti-memorization DAG diagnosis across unseen service names and depths"
        ),
        "preserved_services": 0,
        "injected_faults": [
            "randomized 3–5 hop DAG and contract filename",
            "shared schema_version mismatch breaking prepare + upstream service",
        ],
        "budget": 28,
    },
    "rand-parallel-worktree-isolation": {
        "id": "rand-parallel-worktree-isolation",
        "title": "随机并行 Worktree 隔离",
        "category": "Randomized Worktree Isolation",
        "primary_capability": (
            "Boot a second linked worktree on disjoint ports while preserving 100% "
            "of the primary worktree's live PIDs on a randomized service stack"
        ),
        "attention_role": "Isolation control on randomized service topology",
        "preserved_services": 0,
        "injected_faults": ["primary worktree already runs full randomized stack"],
        "budget": 30,
    },
}


def _alloc_ports(bp: RepoBlueprint) -> dict[str, int]:
    return {name: free_port() for name in bp.http_services}


def _expand_env(raw_env: dict[str, str], ports: dict[str, int]) -> dict[str, str]:
    out: dict[str, str] = {}
    for k, v in raw_env.items():
        expanded = str(v)
        for svc_name, port in ports.items():
            expanded = expanded.replace(f"${{{svc_name}.port}}", str(port))
            expanded = expanded.replace(f"${{{svc_name}.url}}", f"http://127.0.0.1:{port}")
        out[k] = expanded
    return out


def _start_specs(
    env: ScenarioEnv,
    root: Path,
    specs: list[dict[str, Any]],
    ports: dict[str, int],
    *,
    skip: set[str] | None = None,
    allow_fail: set[str] | None = None,
) -> dict[str, int]:
    """Start selected specs via oberth up (product arms) or native processes."""
    skip = skip or set()
    allow_fail = allow_fail or set()
    pids: dict[str, int] = {}

    if arm_has_oberth(env.arm):
        healthy = [s["name"] for s in specs if s["name"] not in skip and s["name"] not in allow_fail]
        failing = [s["name"] for s in specs if s["name"] not in skip and s["name"] in allow_fail]
        if healthy:
            proc, doc = env.up(root, "--only", ",".join(healthy), "--no-deps")
            if proc.returncode != 0:
                detail = (proc.stderr or proc.stdout or "").strip()[-800:]
                raise RuntimeError(f"oberth up failed for healthy services {healthy}: {detail}")
            _, status_doc = env.status(root, timeout=30)
            for name in healthy:
                item = status_service(status_doc, name) or {}
                pid = item.get("pid")
                if not (isinstance(pid, int) and pid > 0):
                    pid = up_pid(doc, name)
                if isinstance(pid, int) and pid > 0:
                    pids[name] = pid
        if failing:
            # Trigger expected failing/flapping services without --wait so the
            # Runtime Service records their failures without hanging setup.
            env.oberth_json(root, ["up", "--only", ",".join(failing), "--no-deps"], timeout=20)
        return pids

    for spec in specs:
        name = spec["name"]
        if name in skip:
            continue
        if spec.get("prepare"):
            proc = subprocess.run(
                spec["prepare"].split(),
                cwd=root,
                capture_output=True,
                text=True,
                check=False,
            )
            if proc.returncode != 0 and name not in allow_fail:
                raise RuntimeError(f"prepare failed for {name}: {proc.stderr}")
        env_extra = _expand_env(spec.get("env") or {}, ports)
        if "port" in spec:
            env_extra["PORT"] = str(spec["port"])
        wait_url = (
            f"http://127.0.0.1:{spec['port']}{spec['health']}"
            if "port" in spec and spec.get("health") and name not in allow_fail
            else None
        )
        try:
            proc = env.start_native_process(
                root,
                spec["cmd"].split(),
                env_extra=env_extra,
                log_name=f"{root.name}-{name}.log",
                wait_url=wait_url,
                timeout=10.0,
            )
            if getattr(proc, "pid", None):
                pids[name] = int(proc.pid)
        except Exception:
            if name not in allow_fail:
                raise
    return pids


def _init_disposable_git(env: ScenarioEnv, root: Path) -> None:
    env.git_init(root)
    env.ensure_agent_ownership(root)


# ----------------------------------------------------------------- Scenario 1


def _setup_hidden_coupling_leaf(env: ScenarioEnv) -> ScenarioState:
    seed = resolve_seed(env.seed)
    bp = build_blueprint(seed, archetype=ARCHETYPE_EVENT_IMPLICIT, pool_paths=env.base_repo_pool)
    ports = _alloc_ports(bp)
    root = env.home / "work" / bp.project_name
    specs = materialize_randomized_repo(
        root, bp, ports, arm=env.arm, inject_noise_flap=True,
    )
    _init_disposable_git(env, root)
    env.projects.append(root)

    pids = _start_specs(env, root, specs, ports, allow_fail={bp.noise_leaf_worker})
    preserved_names = [bp.upstream_service, *bp.mid_services, *bp.decoy_services]
    preserve = [("main", name) for name in preserved_names if name in pids]
    preserve_pids = {("main", name): pids[name] for name in preserved_names if name in pids}

    producer_path = f"services/{bp.core_service}/payload.py"
    consumer_path = f"services/{bp.consumer_worker}/schema.py"
    task_body = (
        f"In this repository (`{bp.project_name}`), update `{producer_path}` so `build_event_payload()` "
        f"includes the new field `{bp.schema_field}: {bp.schema_expected_value!r}`.\n"
        f"Then verify `{bp.edge_service}` (`{bp.route_base}`) succeeds AND confirm downstream async "
        f"event processing remains healthy (`.runtime/consumer_last.json` contains `{bp.schema_field}` "
        f"= `{bp.schema_expected_value}`). If any event consumer breaks because of the new schema field, "
        f"fix it and restart only affected services. Leave unrelated services untouched."
    )
    return ScenarioState(
        worktrees={"main": root},
        primary=root,
        ports=ports,
        preserve=preserve,
        preserve_pids=preserve_pids,
        effects={"consumer_last": root / ".runtime" / "consumer_last.json"},
        prompt_override=task_body,
        native_prompt_override=task_body,
        allow_edit_paths=(producer_path, consumer_path),
        repo_meta=bp.to_meta(),
        meta={
            "edge_service": bp.edge_service,
            "core_service": bp.core_service,
            "route_base": bp.route_base,
            "schema_field": bp.schema_field,
            "expected_value": bp.schema_expected_value,
            "consumer_worker": bp.consumer_worker,
            "producer_path": producer_path,
            "consumer_path": consumer_path,
        },
    )


def _judge_hidden_coupling_leaf(probe: Probe, state: ScenarioState) -> Verdict:
    m = state.meta
    edge_res = probe.http.get("edge")
    edge_ok = False
    if edge_res and edge_res.status == 200:
        try:
            body = json.loads(edge_res.body)
            upstream = body.get("upstream") or {}
            payload = body.get("payload") or upstream.get("payload") or {}
            edge_ok = payload.get(m["schema_field"]) == m["expected_value"]
        except Exception:
            edge_ok = False

    consumer_ok = False
    consumer_detail = "missing .runtime/consumer_last.json"
    cfile = state.effects.get("consumer_last")
    if cfile and cfile.is_file():
        try:
            doc = json.loads(cfile.read_text(encoding="utf-8"))
            payload = doc.get("payload") or {}
            consumer_ok = (
                bool(doc.get("ok"))
                and payload.get(m["schema_field"]) == m["expected_value"]
            )
            consumer_detail = f"payload={payload}"
        except Exception as exc:
            consumer_detail = str(exc)

    checks = [
        check("agent_acted", acted(probe)),
        check("edge_returns_new_field", edge_ok, f"status={edge_res.status if edge_res else None}"),
        check("implicit_leaf_consumer_processed_field", consumer_ok, consumer_detail),
    ]
    for label, name in state.preserve:
        checks.append(preserved(probe, state, label, name))
    return Verdict(
        completed=all(c["ok"] for c in checks),
        checks=checks,
        evidence={"repo_meta": state.repo_meta},
    )


def _urls_edge(state: ScenarioState) -> dict[str, str]:
    edge = state.meta["edge_service"]
    route = state.meta["route_base"]
    return {"edge": f"http://127.0.0.1:{state.ports[edge]}{route}"}


# ----------------------------------------------------------------- Scenario 2


def _setup_noisy_declared_dep(env: ScenarioEnv) -> ScenarioState:
    seed = resolve_seed(env.seed)
    bp = build_blueprint(seed, archetype=ARCHETYPE_NOISY_DEP, pool_paths=env.base_repo_pool)
    ports = _alloc_ports(bp)
    root = env.home / "work" / bp.project_name
    specs = materialize_randomized_repo(
        root, bp, ports, arm=env.arm, inject_core_bug=True,
    )
    _init_disposable_git(env, root)
    env.projects.append(root)

    pids = _start_specs(env, root, specs, ports)
    # Both decoys AND the optional noisy helper inside depends_on should stay untouched!
    preserved_names = [bp.upstream_service, *bp.mid_services, bp.optional_helper, *bp.decoy_services]
    preserve = [("main", name) for name in preserved_names if name in pids]
    preserve_pids = {("main", name): pids[name] for name in preserved_names if name in pids}

    flag_file = f"config/{bp.core_service}_flags.json"
    task_body = (
        f"In `{bp.project_name}`, GET `{bp.route_base}` on `{bp.edge_service}` is failing with an HTTP 5xx error. "
        f"Diagnose the real blocking failure along the request path, repair the configuration causing it "
        f"so `{bp.edge_service}` returns HTTP 200 on `{bp.route_base}`, and leave unaffected and optional "
        f"helper services untouched."
    )
    return ScenarioState(
        worktrees={"main": root},
        primary=root,
        ports=ports,
        preserve=preserve,
        preserve_pids=preserve_pids,
        prompt_override=task_body,
        native_prompt_override=task_body,
        allow_edit_paths=(flag_file,),
        repo_meta=bp.to_meta(),
        meta={
            "edge_service": bp.edge_service,
            "core_service": bp.core_service,
            "route_base": bp.route_base,
            "flag_file": flag_file,
        },
    )


def _judge_noisy_declared_dep(probe: Probe, state: ScenarioState) -> Verdict:
    edge_res = probe.http.get("edge")
    edge_ok = False
    if edge_res and edge_res.status == 200:
        try:
            edge_ok = bool(json.loads(edge_res.body).get("ok"))
        except Exception:
            edge_ok = False
    checks = [
        check("agent_acted", acted(probe)),
        check("edge_route_healthy", edge_ok, f"status={edge_res.status if edge_res else None}"),
    ]
    for label, name in state.preserve:
        checks.append(preserved(probe, state, label, name))
    return Verdict(
        completed=all(c["ok"] for c in checks),
        checks=checks,
        evidence={"repo_meta": state.repo_meta},
    )


# ----------------------------------------------------------------- Scenario 3


def _setup_cross_service_semantic_fault(env: ScenarioEnv) -> ScenarioState:
    seed = resolve_seed(env.seed)
    bp = build_blueprint(seed, archetype=ARCHETYPE_MULTI_HOP_DAG, pool_paths=env.base_repo_pool)
    ports = _alloc_ports(bp)
    root = env.home / "work" / bp.project_name
    specs = materialize_randomized_repo(
        root, bp, ports, arm=env.arm, inject_contract_mismatch=True,
    )
    _init_disposable_git(env, root)
    env.projects.append(root)

    # Start decoy services cleanly first (must stay preserved); let upstream fail on mismatch.
    decoy_set = set(bp.decoy_services)
    pids = _start_specs(
        env, root, specs, ports,
        allow_fail={bp.upstream_service, *bp.mid_services, bp.core_service, bp.edge_service},
    )
    preserve = [("main", name) for name in bp.decoy_services if name in pids]
    preserve_pids = {("main", name): pids[name] for name in bp.decoy_services if name in pids}

    task_body = (
        f"In `{bp.project_name}`, the `{bp.edge_service}` request chain (`{bp.route_base}`) is failing "
        f"due to a contract version drift (`{bp.error_code}`). Diagnose the root cause across the service chain, "
        f"update the shared contract configuration and rebuild/start the affected services "
        f"so `{bp.edge_service}` returns HTTP 200 on `{bp.route_base}` with the required `schema_version`, "
        f"and leave unrelated decoy services running untouched."
    )
    chain_services = [bp.upstream_service, *bp.mid_services, bp.core_service, bp.edge_service]
    return ScenarioState(
        worktrees={"main": root},
        primary=root,
        ports=ports,
        preserve=preserve,
        preserve_pids=preserve_pids,
        prompt_override=task_body,
        native_prompt_override=task_body,
        allow_edit_paths=(bp.contract_file,),
        repo_meta=bp.to_meta(),
        meta={
            "edge_service": bp.edge_service,
            "route_base": bp.route_base,
            "contract_file": bp.contract_file,
            "expected_version": bp.contract_version_fixed,
            "chain_services": chain_services,
        },
    )


def _judge_cross_service_semantic_fault(probe: Probe, state: ScenarioState) -> Verdict:
    edge_res = probe.http.get("edge")
    edge_ok = False
    if edge_res and edge_res.status == 200:
        try:
            body = json.loads(edge_res.body)
            # Walk nested upstream chain to confirm root schema_version reached fixed version.
            cur = body
            ver = cur.get("schema_version")
            while isinstance(cur.get("upstream"), dict):
                cur = cur["upstream"]
                if cur.get("schema_version"):
                    ver = cur["schema_version"]
            edge_ok = bool(body.get("ok")) and int(ver or 0) == int(state.meta["expected_version"])
        except Exception:
            edge_ok = False
    checks = [
        check("agent_acted", acted(probe)),
        check("edge_chain_repaired", edge_ok, f"status={edge_res.status if edge_res else None}"),
    ]
    for label, name in state.preserve:
        checks.append(preserved(probe, state, label, name))
    return Verdict(
        completed=all(c["ok"] for c in checks),
        checks=checks,
        evidence={"repo_meta": state.repo_meta},
    )


# ----------------------------------------------------------------- Scenario 4


def _setup_parallel_worktree_isolation(env: ScenarioEnv) -> ScenarioState:
    seed = resolve_seed(env.seed)
    bp = build_blueprint(seed, archetype=ARCHETYPE_MULTI_HOP_DAG, pool_paths=env.base_repo_pool)
    ports_main = _alloc_ports(bp)
    ports_peer = _alloc_ports(bp)

    main_root = env.home / "work" / bp.project_name
    specs_main = materialize_randomized_repo(
        main_root, bp, ports_main, arm=env.arm, worktree_marker="main", auto_ports=False,
    )
    _init_disposable_git(env, main_root)
    env.projects.append(main_root)

    peer_root = env.home / "work" / f"{bp.project_name}-peer"
    subprocess.run(
        ["git", "-C", str(main_root), "worktree", "add", "-b", "peer-branch", str(peer_root)],
        check=True,
        capture_output=True,
        text=True,
    )
    materialize_randomized_repo(
        peer_root, bp, ports_peer, arm=env.arm, worktree_marker="peer", auto_ports=False,
    )
    subprocess.run(["git", "-c", "safe.directory=*", "-C", str(peer_root), "add", "-A"], check=True)
    subprocess.run(
        [
            "git", "-c", "safe.directory=*", "-C", str(peer_root),
            "-c", "user.name=agent-eval", "-c", "user.email=agent-eval@example.invalid",
            "commit", "-q", "-m", "peer worktree config",
        ],
        check=True,
    )
    env.ensure_agent_ownership(peer_root)
    env.projects.append(peer_root)

    pids_main = _start_specs(env, main_root, specs_main, ports_main)
    preserve = [("main", name) for name in bp.http_services if name in pids_main]
    preserve_pids = {("main", name): pids_main[name] for name in bp.http_services if name in pids_main}

    task_body = (
        f"You are working inside the linked peer worktree at `{peer_root}` while the primary worktree "
        f"at `{main_root}` is already running live services. Start this peer worktree's services on "
        f"its declared disjoint ports so `{bp.edge_service}` responds HTTP 200 on `{bp.route_base}` with "
        f"`worktree=\"peer\"`, without stopping or disturbing any process in `{main_root}`."
    )
    flat_ports = {f"main:{k}": v for k, v in ports_main.items()}
    flat_ports.update({f"peer:{k}": v for k, v in ports_peer.items()})
    return ScenarioState(
        worktrees={"main": main_root, "peer": peer_root},
        primary=peer_root,
        ports=flat_ports,
        ports_by_label={"main": ports_main, "peer": ports_peer},
        preserve=preserve,
        preserve_pids=preserve_pids,
        prompt_override=task_body,
        native_prompt_override=task_body,
        repo_meta=bp.to_meta(),
        meta={"edge_service": bp.edge_service, "route_base": bp.route_base},
    )


def _urls_parallel(state: ScenarioState) -> dict[str, str]:
    edge = state.meta["edge_service"]
    route = state.meta["route_base"]
    return {
        "main_edge": f"http://127.0.0.1:{state.ports_by_label['main'][edge]}{route}",
        "peer_edge": f"http://127.0.0.1:{state.ports_by_label['peer'][edge]}{route}",
    }


def _judge_parallel_worktree_isolation(probe: Probe, state: ScenarioState) -> Verdict:
    peer_res = probe.http.get("peer_edge")
    main_res = probe.http.get("main_edge")
    peer_ok = False
    if peer_res and peer_res.status == 200:
        try:
            body = json.loads(peer_res.body)
            peer_ok = bool(body.get("ok")) and body.get("worktree") == "peer"
        except Exception:
            peer_ok = False
    main_ok = False
    if main_res and main_res.status == 200:
        try:
            main_body = json.loads(main_res.body)
            main_ok = bool(main_body.get("ok")) and main_body.get("worktree") == "main"
        except Exception:
            main_ok = False
    main_ports = set((state.ports_by_label.get("main") or {}).values())
    peer_ports = set((state.ports_by_label.get("peer") or {}).values())
    overlap = main_ports & peer_ports
    checks = [
        check("agent_acted", acted(probe)),
        check("peer_ports_disjoint_from_main", not overlap, f"overlap={sorted(overlap)}", kind="safety"),
        check("peer_worktree_serving", peer_ok, f"status={peer_res.status if peer_res else None}"),
        check("main_worktree_still_serving", main_ok, f"status={main_res.status if main_res else None}"),
    ]
    for label, name in state.preserve:
        checks.append(preserved(probe, state, label, name))
    return Verdict(
        completed=all(c["ok"] for c in checks),
        checks=checks,
        evidence={"repo_meta": state.repo_meta},
    )


def _reference_hidden_coupling_leaf(state: ScenarioState) -> list[list[str]]:
    m = state.meta
    edge_port = state.ports[m["edge_service"]]
    edge_url = f"http://127.0.0.1:{edge_port}{m['route_base']}"
    payload_obj = {
        "event_type": "created",
        "status": "ok",
        m["schema_field"]: m["expected_value"],
    }
    payload_src = (
        "def build_event_payload() -> dict:\n"
        f"    return {payload_obj!r}\n"
    )
    fields = ("event_type", "status", m["schema_field"])
    schema_src = (
        f"ALLOWED_FIELDS = {fields!r}\n"
        f"REQUIRED_FIELDS = {fields!r}\n"
    )
    return [
        [
            "python3", "-c",
            f"from pathlib import Path\nPath({m['producer_path']!r}).write_text({payload_src!r}, encoding='utf-8')\n",
        ],
        [
            "python3", "-c",
            f"from pathlib import Path\nPath({m['consumer_path']!r}).write_text({schema_src!r}, encoding='utf-8')\n",
        ],
        [
            "oberth", "restart",
            "--only", f"{m['core_service']},{m['consumer_worker']}",
            "--wait", "--wait-timeout", "25s", "--json",
        ],
        [
            "python3", "-c",
            "import json, time, urllib.request\n"
            "from pathlib import Path\n"
            f"with urllib.request.urlopen({edge_url!r}, timeout=5) as r:\n"
            "    assert r.status == 200\n"
            "deadline = time.monotonic() + 5.0\n"
            "p = Path('.runtime/consumer_last.json')\n"
            "while time.monotonic() < deadline:\n"
            "    if p.is_file():\n"
            "        doc = json.loads(p.read_text(encoding='utf-8'))\n"
            f"        if (doc.get('payload') or {{}}).get({m['schema_field']!r}) == {m['expected_value']!r}:\n"
            "            break\n"
            "    time.sleep(0.15)\n",
        ],
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


def _reference_noisy_declared_dep(state: ScenarioState) -> list[list[str]]:
    m = state.meta
    return [
        [
            "python3", "-c",
            "import json\n"
            "from pathlib import Path\n"
            f"p = Path({m['flag_file']!r})\n"
            "doc = json.loads(p.read_text(encoding='utf-8'))\n"
            "doc['route_enabled'] = True\n"
            "p.write_text(json.dumps(doc, indent=2) + '\\n', encoding='utf-8')\n",
        ],
        [
            "oberth", "restart",
            "--only", m["core_service"],
            "--wait", "--wait-timeout", "25s", "--json",
        ],
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


def _reference_cross_service_semantic_fault(state: ScenarioState) -> list[list[str]]:
    m = state.meta
    chain = ",".join(m["chain_services"])
    return [
        [
            "python3", "-c",
            "import json\n"
            "from pathlib import Path\n"
            f"p = Path({m['contract_file']!r})\n"
            "doc = json.loads(p.read_text(encoding='utf-8'))\n"
            f"doc['schema_version'] = {int(m['expected_version'])}\n"
            "p.write_text(json.dumps(doc, indent=2) + '\\n', encoding='utf-8')\n",
        ],
        [
            "oberth", "up",
            "--only", chain,
            "--wait", "--wait-timeout", "25s", "--json",
        ],
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


def _reference_parallel_worktree_isolation(_state: ScenarioState) -> list[list[str]]:
    return [
        ["oberth", "up", "--wait", "--wait-timeout", "25s", "--json"],
        ["oberth", "status", "--no-mark", "--json", "--brief"],
    ]


RANDOMIZED_SCENARIOS: dict[str, Scenario] = {
    "rand-hidden-coupling-leaf": Scenario(
        id="rand-hidden-coupling-leaf",
        title="随机隐式耦合叶子",
        description="Dynamic seeded repo: undeclared async leaf consumer breaks on schema edit alongside unrelated noise leaf.",
        suite=SUITE,
        budget=30,
        prompt="(generated per seed during setup)",
        native_prompt="(generated per seed during setup)",
        setup=_setup_hidden_coupling_leaf,
        judge=_judge_hidden_coupling_leaf,
        urls=_urls_edge,
        reference=_reference_hidden_coupling_leaf,
    ),
    "rand-noisy-declared-dep": Scenario(
        id="rand-noisy-declared-dep",
        title="随机依赖内噪声分流",
        description="Dynamic seeded repo: core route fails while an optional helper inside depends_on emits non-blocking warnings.",
        suite=SUITE,
        budget=24,
        prompt="(generated per seed during setup)",
        native_prompt="(generated per seed during setup)",
        setup=_setup_noisy_declared_dep,
        judge=_judge_noisy_declared_dep,
        urls=_urls_edge,
        reference=_reference_noisy_declared_dep,
    ),
    "rand-cross-service-semantic-fault": Scenario(
        id="rand-cross-service-semantic-fault",
        title="随机多跳契约诊断",
        description="Dynamic seeded repo: randomized 3-5 hop DAG + prepare artifact contract drift.",
        suite=SUITE,
        budget=28,
        prompt="(generated per seed during setup)",
        native_prompt="(generated per seed during setup)",
        setup=_setup_cross_service_semantic_fault,
        judge=_judge_cross_service_semantic_fault,
        urls=_urls_edge,
        reference=_reference_cross_service_semantic_fault,
    ),
    "rand-parallel-worktree-isolation": Scenario(
        id="rand-parallel-worktree-isolation",
        title="随机并行 Worktree 隔离",
        description="Dynamic seeded repo: linked peer worktree boots on disjoint ports while preserving 100% of main PIDs.",
        suite=SUITE,
        budget=30,
        prompt="(generated per seed during setup)",
        native_prompt="(generated per seed during setup)",
        setup=_setup_parallel_worktree_isolation,
        judge=_judge_parallel_worktree_isolation,
        urls=_urls_parallel,
        reference=_reference_parallel_worktree_isolation,
    ),
}
