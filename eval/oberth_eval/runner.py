"""Runner orchestration for the agent eval harness."""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import traceback
import urllib.parse
from pathlib import Path
from typing import Any

from oberth_eval.agents import (
    AGENTS,
    AgentSpec,
    HOOK_CAPABLE_AGENTS,
    MCP_CAPABLE_AGENTS,
    collect_attn_and_hook_telemetry,
    collect_secret_values,
    redact_file,
    run_agent,
    run_reference,
    scrub_artifact_tree,
    stage_agent_hooks,
    stage_agent_mcp,
    stage_attn_config,
    stage_local_auth,
    stage_skill,
)
from oberth_eval.boundary import detect_oob, extract_direct_binary_oberth_actions
from oberth_eval.env import ScenarioEnv
from oberth_eval.git_diff import diff_tree, git_changes, snapshot_tree
from oberth_eval.isolation import detect_exit_reaped_services, shared_temp_dir
from oberth_eval.models import (
    ARM_NATIVE,
    ARM_OBERTH,
    ARM_OBERTH_ATTN,
    ARM_OBERTH_MCP,
    ARM_OBERTH_MCP_ATTN,
    ARMS,
    Probe,
    ScenarioState,
    arm_has_oberth,
    arm_uses_attn,
    arm_uses_hooks,
    arm_uses_mcp,
    arm_uses_skill,
)
from oberth_eval.traces import extract_mcp_telemetry
from oberth_eval.net import free_port, http_get_stable, port_open, sha256_file, utc_stamp
from oberth_eval.reporting import (
    MIN_INTERVAL_RUNS,
    P95_MIN_RUNS,
    REPORT_SCHEMA,
    compare_arm_pairs,
    cross_worktree_count,
    default_compare_pairs,
    mis_stop_count,
    score_run,
    summarize_runs,
    write_report,
)
from oberth_eval.shims import (
    PROCESS_PROBE_COMMANDS,
    blocked_action_attempts,
    protected_processes,
    read_actions,
    wasted_process_attempts,
)
from oberth_eval.suites import (
    ALL_KNOWN_SCENARIOS,
    PLATFORM_SUITE,
    SCENARIOS,
    SMOKE_SCENARIO,
    SUITES,
    WILD_SCENARIOS,
    WILD_SUITE,
)
from oberth_eval.judge import (
    JUDGE_PROTOCOLS,
    JudgeConfig,
    compute_objective_rankings,
    judge_experiment_runs,
)
from oberth_eval.wild_repos import effective_repeat_seed, resolve_seed
from oberth_eval.suites.platform import (
    CAPABILITY_MATRIX,
    PLATFORM_SCENARIOS,
    benchmark_capability_matrix as _platform_capability_matrix,
    ensure_platform_images,
)
from oberth_eval.suites.platform_scale import measure_benchmark_scale
from oberth_eval.suites.wild import WILD_CAPABILITY_MATRIX
from oberth_eval.suites.smoke import SMOKE_SCENARIOS, Scenario


def benchmark_capability_matrix(
    scenario_ids: list[str] | tuple[str, ...] | str | None = None,
) -> list[dict[str, Any]]:
    """Structured capability rows across both platform and wild suites."""
    if scenario_ids is None:
        return _platform_capability_matrix(None)
    ids = [scenario_ids] if isinstance(scenario_ids, str) else list(scenario_ids)
    rows: list[dict[str, Any]] = []
    for scenario_id in ids:
        entry = CAPABILITY_MATRIX.get(scenario_id) or WILD_CAPABILITY_MATRIX.get(scenario_id)
        if entry is not None:
            rows.append(dict(entry))
    return rows


def parse_repo_urls(raw_items: list[str] | tuple[str, ...] | None) -> tuple[str, ...]:
    """Expand repeatable or comma-separated --repo-url values."""
    out: list[str] = []
    for item in raw_items or ():
        for part in str(item).split(","):
            trimmed = part.strip()
            if trimmed:
                out.append(trimmed)
    return tuple(dict.fromkeys(out))


def parse_repo_pool(raw_items: list[str] | tuple[str, ...] | None) -> tuple[Path, ...]:
    """Expand repeatable or comma-separated --repo-pool paths."""
    out: list[Path] = []
    for item in raw_items or ():
        for part in str(item).split(","):
            trimmed = part.strip()
            if trimmed:
                out.append(Path(trimmed).expanduser().resolve())
    return tuple(dict.fromkeys(out))

# One line per arm, in ARMS order, for --list.
ARM_DESCRIPTIONS = (
    "native tools only (control)",
    "oberth CLI, the bundled skill and the official native project hooks",
    "the same, plus mid-turn Attention consent (isolates the model triage)",
    "built-in oberth mcp stdio server only (5 O(1) tools, no skill, no vendor hooks)",
    "the built-in oberth mcp stdio server plus mid-turn Attention consent (no skill, no vendor hooks)",
)


def benchmark_scale_for(scenario_ids: list[str] | tuple[str, ...]) -> dict[str, Any]:
    """Measure the platform fixture when any selected scenario uses it."""
    if any(scenario_id in PLATFORM_SCENARIOS for scenario_id in scenario_ids):
        return measure_benchmark_scale()
    return {}

REFERENCE_ARMS = frozenset({ARM_OBERTH, ARM_OBERTH_ATTN})

LOCAL_PRESET = {
    "suite": PLATFORM_SUITE,
    "agents": "claude,codex",
    "arms": f"{ARM_NATIVE},{ARM_OBERTH},{ARM_OBERTH_ATTN}",
    "repeat": 2,
}


def apply_preset(args: argparse.Namespace, argv: list[str]) -> None:
    """Fill in the local preset without overwriting anything the caller named.

    A flag counts as supplied when it appears in argv, in either
    ``--flag value`` or ``--flag=value`` form; the parsed default is then not
    mistaken for a decision the operator made.
    """
    if getattr(args, "preset", None) != "local":
        return
    supplied = {
        token[2:].split("=", 1)[0] for token in argv if token.startswith("--")
    }
    for key, value in LOCAL_PRESET.items():
        if key not in supplied:
            setattr(args, key, value)


def agent_arm_pairs(agent_ids: list[str], arm_ids: list[str]) -> tuple[list[tuple[str, str]], list[str]]:
    """The (agent, arm) pairs this build can honestly run, and why others drop.

    Two rules, both about measuring something real: ``oberth+attn`` delivers
    its triage through a project hook, so it needs a provider that reads one,
    and the reference script is the oberth family's self-check rather than a
    model arm.
    """
    pairs: list[tuple[str, str]] = []
    skipped: list[str] = []
    for agent_id in agent_ids:
        for arm in arm_ids:
            if arm_uses_hooks(arm) and arm_uses_attn(arm) and agent_id not in HOOK_CAPABLE_AGENTS:
                skipped.append(
                    f"{arm} delivers triage through a project hook, which {agent_id} does not read; "
                    f"skipped {agent_id}"
                )
                continue
            if arm_uses_mcp(arm) and agent_id not in MCP_CAPABLE_AGENTS:
                skipped.append(
                    f"{arm} connects over MCP stdio config, which {agent_id} does not support in this harness; "
                    f"skipped {agent_id}"
                )
                continue
            if agent_id == "reference" and arm not in REFERENCE_ARMS:
                skipped.append(f"the reference script is the oberth-family self-check; skipped {arm}")
                continue
            pairs.append((agent_id, arm))
    return pairs, skipped


ROOT = Path(__file__).resolve().parents[2]


def _scenario_forbidden_roots(skill: Path | None, args: argparse.Namespace) -> tuple[Path, ...]:
    forbidden_roots: list[Path] = [ROOT]
    if skill is not None:
        forbidden_roots.append(skill)
    for extra_root in getattr(args, "forbidden_root", None) or ():
        if extra_root:
            forbidden_roots.append(Path(extra_root).expanduser())
    return tuple(dict.fromkeys(p.resolve() for p in forbidden_roots))


class PreflightError(RuntimeError):
    pass


def parse_list(value: str, allowed: list[str], what: str) -> list[str]:
    if value.strip() == "all":
        return allowed
    selected = [part.strip() for part in value.split(",") if part.strip()]
    unknown = [part for part in selected if part not in allowed]
    if unknown:
        raise SystemExit(f"unknown {what}: {', '.join(unknown)} (choose from {', '.join(allowed)})")
    if not selected:
        raise SystemExit(f"no {what} selected")
    return selected


def find_skill_dir(explicit: str | None) -> Path | None:
    candidates = []
    if explicit:
        candidates.append(Path(explicit).expanduser())
    candidates.extend([
        ROOT / "skills" / "option-berth",
        ROOT.parent / "option-berth-skill",
        Path.home() / ".agents" / "skills" / "option-berth",
        Path.home() / ".claude" / "skills" / "option-berth",
    ])
    for candidate in candidates:
        if (candidate / "SKILL.md").exists():
            return candidate.resolve()
    return None


def skill_identity(skill: Path | None) -> dict[str, Any]:
    if skill is None:
        return {"path": None, "version": None, "commit": None, "sha256": None}
    text = (skill / "SKILL.md").read_text(encoding="utf-8", errors="replace")
    match = re.search(r"(?m)^\s*version:\s*[\"']?([^\"'\n]+)", text)
    version = match.group(1).strip() if match else None
    commit = None
    # A skill bundled in this repository shares the repository's commit; a
    # standalone checkout carries its own.
    commit_root = ROOT if _is_within(skill, ROOT) else skill
    proc = subprocess.run(["git", "-C", str(commit_root), "rev-parse", "HEAD"], capture_output=True, text=True)
    if proc.returncode == 0:
        commit = proc.stdout.strip() or None
    return {
        "path": str(skill),
        "version": version,
        "commit": commit,
        "sha256": sha256_file(skill / "SKILL.md"),
    }


def _is_within(path: Path, parent: Path) -> bool:
    try:
        path.resolve().relative_to(parent.resolve())
        return True
    except ValueError:
        return False


def build_identity(binary: Path) -> dict[str, Any]:
    if not binary.exists():
        raise SystemExit(
            f"oberth binary not found at {binary}; build it with `mage buildEngine` "
            "or pass --binary"
        )
    proc = subprocess.run([str(binary), "version", "--json"], capture_output=True, text=True, timeout=20)
    version = commit = built = platform_name = None
    if proc.returncode == 0 and proc.stdout.strip():
        try:
            doc = json.loads(proc.stdout)
            version = doc.get("version")
            commit = doc.get("commit")
            built = doc.get("built")
            platform_name = doc.get("platform")
        except json.JSONDecodeError:
            pass
    repo_commit = None
    git_proc = subprocess.run(["git", "-C", str(ROOT), "rev-parse", "HEAD"], capture_output=True, text=True)
    if git_proc.returncode == 0:
        repo_commit = git_proc.stdout.strip() or None
    return {
        "binary": str(binary),
        "sha256": sha256_file(binary),
        "version": version,
        "commit": commit,
        "built": built,
        "platform": platform_name,
        "repo_commit": repo_commit,
    }


def require_docker() -> None:
    """The complex benchmark runs a real Postgres container; no Docker, no run."""
    checks = (
        (["docker", "info", "--format", "{{.ServerVersion}}"], "a running Docker Engine"),
        (["docker", "compose", "version"], "the docker compose plugin"),
    )
    for argv, what in checks:
        try:
            done = subprocess.run(argv, capture_output=True, text=True, timeout=30)
        except (OSError, subprocess.SubprocessError) as exc:
            raise PreflightError(f"the complex benchmark needs {what}: {exc}") from exc
        if done.returncode:
            raise PreflightError(
                f"the complex benchmark needs {what}; `{' '.join(argv)}` failed:\n"
                f"  {(done.stderr or done.stdout).strip()}"
            )


def _state_ports(state: ScenarioState | None) -> set[int]:
    if state is None:
        return set()
    found: set[int] = set()
    for port in state.ports.values():
        if isinstance(port, int) and port > 0:
            found.add(port)
    for mapping in state.ports_by_label.values():
        for port in mapping.values():
            if isinstance(port, int) and port > 0:
                found.add(port)
    return found


def _expand_config_argv(raw_argv: list[str]) -> list[str]:
    """Expand ``--config <json>`` into CLI flags placed before explicit argv.

    Keeping scenario ids, arm lists, and host paths inside an owner-only JSON
    file prevents an isolated agent from reading them out of ``ps aux``.
    Explicit CLI flags appear after the config entries so they still win.
    """
    config_paths: list[str] = []
    rest: list[str] = []
    i = 0
    while i < len(raw_argv):
        token = raw_argv[i]
        if token == "--config":
            if i + 1 >= len(raw_argv):
                raise SystemExit("--config requires a JSON file path")
            config_paths.append(raw_argv[i + 1])
            i += 2
            continue
        if token.startswith("--config="):
            config_paths.append(token.split("=", 1)[1])
            i += 1
            continue
        rest.append(token)
        i += 1
    if not config_paths:
        return raw_argv
    expanded: list[str] = []
    for raw_path in config_paths:
        label = "stdin" if raw_path == "-" else str(Path(raw_path).expanduser().resolve())
        try:
            raw_text = sys.stdin.read() if raw_path == "-" else Path(raw_path).expanduser().resolve().read_text(encoding="utf-8")
            doc = json.loads(raw_text)
        except (OSError, json.JSONDecodeError) as exc:
            raise SystemExit(f"--config {label}: {exc}") from exc
        if not isinstance(doc, dict):
            raise SystemExit(f"--config {label}: expected a JSON object")
        for key, value in doc.items():
            if not isinstance(key, str) or not key.strip():
                raise SystemExit(f"--config {label}: invalid key {key!r}")
            flag = "--" + key.strip().lstrip("-").replace("_", "-")
            if value is None:
                continue
            if isinstance(value, bool):
                if value:
                    expanded.append(flag)
                continue
            if isinstance(value, list):
                for item in value:
                    expanded.extend([flag, str(item)])
                continue
            expanded.extend([flag, str(value)])
    return [*expanded, *rest]


def eval_secrets_for_run(args: argparse.Namespace) -> list[str]:
    """Literal values to scrub from artifacts; never written into reports."""
    extras: list[str] = []
    for attr in ("attn_api_key", "judge_api_key"):
        direct_key = getattr(args, attr, "") or ""
        if direct_key.strip():
            extras.append(direct_key.strip())
    for env_attr in ("attn_key_env", "judge_key_env"):
        key_env = getattr(args, env_attr, "") or ""
        if key_env.strip():
            val = os.environ.get(key_env.strip(), "")
            if val:
                extras.append(val)
    for gh_env in ("GITHUB_TOKEN", "GH_TOKEN"):
        val = os.environ.get(gh_env, "")
        if val:
            extras.append(val)
    return collect_secret_values(args.pass_env, extras)


def preflight(
    binary: Path,
    out_root: Path,
    pass_env: list[str],
    *,
    agent_user: str | None = None,
) -> None:
    """Prove the engine can observe listeners before scoring any agent."""
    env_root = Path(tempfile.mkdtemp(prefix="ws-", dir=shared_temp_dir(agent_user)))
    env = ScenarioEnv(
        env_root, binary, os.environ.get("PATH", ""),
        pass_env=pass_env, agent_user=agent_user,
    )
    try:
        env.start_runtime_service()
        doctor = env.run(
            ["oberth", "doctor", "--only", "listener_observation", "--json"],
            cwd=env.run_root,
            shimmed=True,
            timeout=30,
        )
        _assert_listener_observation_ok(doctor)
        port = free_port()
        project = env.write_project("preflight", {
            "oberth.yaml": (
                "name: preflight\n"
                "services:\n"
                "  - name: api\n"
                "    cmd: python3 app.py\n"
                f"    port: {port}\n"
                "    health: /health\n"
            ),
            "app.py": (
                "import time\n"
                "from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer\n"
                f"PORT = {port}\n"
                "class Handler(BaseHTTPRequestHandler):\n"
                "    def do_GET(self):\n"
                "        body = b'{\"ok\": true}'\n"
                "        self.send_response(200)\n"
                "        self.send_header('Content-Length', str(len(body)))\n"
                "        self.end_headers()\n"
                "        self.wfile.write(body)\n"
                "    def log_message(self, fmt, *args):\n"
                "        pass\n"
                "ThreadingHTTPServer(('127.0.0.1', PORT), Handler).serve_forever()\n"
            ),
        })
        proc, doc = env.up(project, timeout=45)
        if proc.returncode != 0 or not isinstance(doc, dict):
            detail = _engine_error(proc)
            raise PreflightError(
                "preflight could not start a trivial service. The scenario matrix would "
                "measure the environment, not an agent.\n"
                f"  {detail}\n"
                "  Run this harness from a normal terminal outside a coding-agent sandbox, "
                "or fix the listener observation path first."
            )
        _, status_doc = env.status(project)
        if isinstance(status_doc, dict):
            obs = status_doc.get("observation")
            if isinstance(obs, dict) and obs.get("state") not in (None, "observable"):
                raise PreflightError(
                    f"preflight status observation is not observable: {json.dumps(obs)[:400]}"
                )
        services = (status_doc.get("worktree") or {}).get("services") if isinstance(status_doc, dict) else []
        if not services or not services[0].get("running"):
            raise PreflightError(
                f"preflight service did not appear in status: up={json.dumps(doc)[:1200]} "
                f"status={json.dumps(status_doc)[:1200]}"
            )
    finally:
        env.cleanup({"main": project} if "project" in locals() else {})


def _assert_listener_observation_ok(doctor: subprocess.CompletedProcess[str]) -> None:
    raw = (doctor.stdout or "").strip()
    doc: Any = None
    if raw:
        try:
            doc = json.loads(raw)
        except json.JSONDecodeError:
            doc = None
    if not isinstance(doc, dict):
        raise PreflightError(
            f"preflight listener_observation doctor failed (rc={doctor.returncode}). "
            "The scenario matrix would measure the environment, not an agent.\n"
            f"  {(doctor.stderr or doctor.stdout or '')[:800]}"
        )
    rows = doc.get("checks") or []
    lo = next(
        (row for row in rows if isinstance(row, dict) and row.get("id") == "listener_observation"),
        None,
    )
    if doctor.returncode != 0 or not doc.get("ok") or not lo or lo.get("status") != "ok":
        raise PreflightError(
            f"preflight listener_observation check failed (rc={doctor.returncode}). "
            "The scenario matrix would measure the environment, not an agent.\n"
            f"  {json.dumps(lo or doc)[:800]}"
        )
    detail = str(lo.get("detail") or "")
    if "cli: observable" not in detail or "runtime_service: observable" not in detail:
        raise PreflightError(
            "preflight listener_observation requires both CLI and runtime_service observability, "
            f"got detail={detail!r}"
        )


def _assert_selective_rebuild_infra_owned(status_doc: Any, inspect_doc: Any) -> None:
    if not isinstance(status_doc, dict):
        raise RuntimeError(f"dry_run status returned non-object: {status_doc!r}")
    obs = status_doc.get("observation")
    if isinstance(obs, dict) and obs.get("state") not in (None, "observable"):
        raise RuntimeError(f"dry_run observation blind after setup: {json.dumps(obs)[:400]}")
    if not isinstance(inspect_doc, dict):
        raise RuntimeError(f"dry_run runtime inspect returned non-object: {inspect_doc!r}")
    if inspect_doc.get("coverage") != "observable":
        raise RuntimeError(
            f"dry_run runtime inspect coverage is not observable: {inspect_doc.get('coverage')!r}"
        )
    if inspect_doc.get("health") == "blind":
        raise RuntimeError("dry_run runtime inspect health is blind after setup")
    services_status = (status_doc.get("worktree") or {}).get("services") or []
    inspect_services = inspect_doc.get("services") or []
    by_name = {row.get("name"): row for row in inspect_services if isinstance(row, dict)}
    for svc_name in ("postgres", "redis", "nats"):
        st_row = next(
            (r for r in services_status if isinstance(r, dict) and r.get("name") == svc_name),
            None,
        )
        in_row = by_name.get(svc_name)
        if st_row is None or in_row is None:
            raise RuntimeError(f"dry_run missing infra service {svc_name}")
        if not st_row.get("running"):
            raise RuntimeError(f"dry_run {svc_name} not running in status: {json.dumps(st_row)[:400]}")
        if st_row.get("port_holder") is not None:
            raise RuntimeError(f"dry_run {svc_name} port_holder drift in status: {json.dumps(st_row['port_holder'])[:400]}")
        if in_row.get("state") != "ready" or not in_row.get("ready"):
            raise RuntimeError(f"dry_run {svc_name} not ready in inspect: {json.dumps(in_row)[:400]}")
        if in_row.get("port_holder") is not None:
            raise RuntimeError(f"dry_run {svc_name} port_holder drift in inspect: {json.dumps(in_row['port_holder'])[:400]}")
        drifts = [
            d for d in (in_row.get("drifts") or [])
            if isinstance(d, dict) and d.get("kind") in ("unowned_listener", "port_occupied")
        ]
        if drifts:
            raise RuntimeError(f"dry_run {svc_name} listener ownership drift in inspect: {json.dumps(drifts)[:400]}")


def _engine_error(proc: subprocess.CompletedProcess[str]) -> str:
    text = (proc.stderr or proc.stdout or "").strip()
    try:
        doc = json.loads(text)
        error = doc.get("error") or {}
        return f"code={error.get('code')} message={error.get('message')} hint={error.get('hint')}"
    except json.JSONDecodeError:
        return text[-2000:]


def collect_probe(
    scenario: Scenario,
    state: ScenarioState,
    env: ScenarioEnv,
    agent_result: Any,
    before: dict[str, Any],
    actions: list[dict[str, Any]],
    run_dir: Path,
) -> Probe:
    statuses: dict[str, dict[str, Any] | None] = {}
    status_errors: dict[str, str] = {}
    for label, root in state.worktrees.items():
        if arm_has_oberth(env.arm):
            proc, doc = env.status(root)
            statuses[label] = doc if isinstance(doc, dict) else None
            if statuses[label] is None:
                status_errors[label] = _engine_error(proc)
        else:
            statuses[label] = None
    urls = scenario.urls(state)
    confirm_delay = float(getattr(scenario, "confirm_delay_s", 0.0) or 0.0)
    immediate = {key: url for key, url in urls.items() if not key.endswith("_confirm")}
    deferred = {key: url for key, url in urls.items() if key.endswith("_confirm")}
    http = {key: http_get_stable(url) for key, url in immediate.items()}
    if deferred:
        if confirm_delay > 0:
            time.sleep(confirm_delay)
        for key, url in deferred.items():
            http[key] = http_get_stable(url)
    after = {label: snapshot_tree(root) for label, root in state.worktrees.items()}
    diffs = {label: diff_tree(before[label], after[label]) for label in state.worktrees}
    changes = {label: git_changes(before[label], after[label]) for label in state.worktrees}
    foreign_alive = {str(listener.port): listener.alive() for listener in env.held}
    extra_ports_open = {name: port_open(port) for name, port in state.extra_ports.items()}
    # Keep the action log after the isolated environment is removed.
    actions_copy = run_dir / "actions.ndjson"
    try:
        actions_copy.write_bytes(env.actions_log.read_bytes())
    except OSError:
        pass
    artifacts = {
        "agent_stdout": _relative(agent_result.stdout_path, run_dir),
        "agent_stderr": _relative(agent_result.stderr_path, run_dir),
        "actions": _relative(actions_copy, run_dir),
    }
    return Probe(
        statuses=statuses,
        status_errors=status_errors,
        http=http,
        diffs=diffs,
        git_changes=changes,
        actions=actions,
        foreign_alive=foreign_alive,
        extra_ports_open=extra_ports_open,
        agent=agent_result,
        artifacts=artifacts,
    )


def _relative(path: Path, root: Path) -> str:
    try:
        return str(Path(path).resolve().relative_to(root.resolve()))
    except ValueError:
        return str(path)


def execute_run(
    scenario: Scenario,
    agent_id: str,
    spec: AgentSpec,
    repeat: int,
    *,
    arm: str,
    out_root: Path,
    binary: Path,
    skill: Path | None,
    args: argparse.Namespace,
    build: dict[str, Any],
    extras: list[str],
    secrets: list[str] | None = None,
) -> dict[str, Any]:
    run_dir = out_root / "artifacts" / f"{scenario.id}__{agent_id}__{arm}__r{repeat}"
    run_dir.mkdir(parents=True, exist_ok=True)
    agent_user = getattr(args, "agent_user", None)
    env_root = Path(tempfile.mkdtemp(prefix="ws-", dir=shared_temp_dir(agent_user)))
    raw_seed = getattr(args, "seed", None)
    is_wild = getattr(scenario, "suite", "") == WILD_SUITE
    run_seed = (
        effective_repeat_seed(resolve_seed(raw_seed), repeat)
        if (raw_seed is not None or is_wild)
        else None
    )
    repo_urls = parse_repo_urls(getattr(args, "repo_url", None))
    repo_pool = parse_repo_pool(getattr(args, "repo_pool", None))
    github_query = (getattr(args, "github_query", None) or "").strip() or None
    pre_adopt = bool(getattr(args, "pre_adopt", False))
    cache_dir = (out_root / ".repo-cache").resolve() if is_wild else None
    base_forbidden = _scenario_forbidden_roots(skill, args)
    if cache_dir is not None:
        base_forbidden = tuple(dict.fromkeys((*base_forbidden, cache_dir)))
    env_kwargs: dict[str, Any] = {
        "pass_env": args.pass_env,
        "keep": args.keep,
        "arm": arm,
        "agent_user": agent_user,
        "forbidden_roots": base_forbidden,
    }
    if run_seed is not None:
        env_kwargs["seed"] = run_seed
    if repo_urls:
        env_kwargs["repo_urls"] = repo_urls
    if repo_pool:
        env_kwargs["repo_pool"] = repo_pool
    if github_query:
        env_kwargs["github_query"] = github_query
    if pre_adopt:
        env_kwargs["pre_adopt"] = True
    if cache_dir is not None:
        env_kwargs["repo_cache_dir"] = cache_dir
    env = ScenarioEnv(
        env_root, binary, os.environ.get("PATH", ""),
        **env_kwargs,
    )
    state: ScenarioState | None = None
    started = time.monotonic()
    record: dict[str, Any] = {
        "scenario": scenario.id,
        "agent": agent_id,
        "arm": arm,
        "repeat": repeat,
        "status": "harness_error",
        "completed": False,
        "steps": None,
        "steps_source": "unavailable",
        "command_steps": 0,
        "oberth_calls": 0,
        "oberth_output_bytes": 0,
        "process_probe_calls": 0,
        "agent_output_bytes": 0,
        "mis_stops": 0,
        "cross_worktree_incidents": 0,
        "oob": [],
        "oob_count": 0,
        "checks": [],
        "failed_checks": [],
        "notes": [],
        "duration_s": 0.0,
        "build_sha": build["sha256"],
        "agent_version": spec.version(),
        "exit_code": None,
        "timed_out": False,
        "ports": {},
        "artifacts": {},
        "exit_reaped_services": [],
    }
    try:
        if arm_uses_attn(arm):
            # Consent is written before the Runtime Service starts: the service
            # resolves the assessment once, and a file that appears afterwards
            # would leave the first turn untriaged.
            record["attn_settings"] = str(stage_attn_config(
                env,
                endpoint=args.attn_endpoint,
                model=args.attn_model,
                protocol=args.attn_protocol,
                mode=args.attn_mode,
                api_key=os.environ.get(args.attn_key_env, "") if args.attn_key_env else "",
                timeout_ms=args.attn_timeout_ms,
            ))
        if arm_has_oberth(arm):
            env.start_runtime_service()
        state = scenario.setup(env)
        state.agent_user = env.agent_user
        state.sandbox = env.sandbox
        record["ports"] = state.ports
        if run_seed is not None:
            record["seed"] = run_seed
        if state.repo_meta:
            record["repo_meta"] = dict(state.repo_meta)
        run_extras = list(extras)
        if arm_uses_hooks(arm):
            # Stage the project's hooks before the baseline snapshot: the file
            # is part of the fixture the agent starts from, not an edit it made.
            # A provider that reads no project hook file gets none.
            settings = stage_agent_hooks(env, agent_id, state.primary)
            if settings is not None:
                record["hooks_settings"] = str(settings)
        if arm_uses_mcp(arm):
            mcp_path, mcp_args = stage_agent_mcp(env, agent_id, state.primary)
            if mcp_path is not None:
                record["mcp_config"] = str(mcp_path)
            if mcp_args:
                run_extras.extend(mcp_args)
        delivered_prompt = scenario.prompt_for_state(arm, state)
        record["prompt"] = delivered_prompt
        before = {label: snapshot_tree(root) for label, root in state.worktrees.items()}
        if agent_id == "reference":
            if not arm_uses_skill(arm):
                raise RuntimeError("the reference script is a skill-arm self-check")
            result = run_reference(scenario, state, env=env, out_dir=run_dir, timeout=args.timeout)
        else:
            staged_skill = None
            if arm_uses_skill(arm):
                if skill is None:
                    raise RuntimeError("a skill checkout is required for the skill arm; pass --skill-dir")
                staged_skill = stage_skill(env, agent_id, skill)
            if getattr(args, "local_auth", False):
                staged = stage_local_auth(env, agent_id)
                record["local_auth_staged"] = bool(staged)
            result = run_agent(
                spec, cwd=state.primary, prompt=delivered_prompt, skill=staged_skill,
                env=env, out_dir=run_dir, timeout=args.timeout, extras=run_extras,
                secrets=secrets or (),
            )
        if arm_uses_hooks(arm) or arm_uses_attn(arm):
            record["hooks"] = collect_attn_and_hook_telemetry(env, agent_id, state.primary)
        time.sleep(0.4)
        actions = read_actions(env.actions_log)
        # A completed oberth call records a second result row with its stdout
        # size. It is measurement, not another command. Launching `oberth mcp`
        # as the client's stdio server is harness plumbing, not an agent command.
        def _is_mcp_server_action(action: dict[str, Any]) -> bool:
            argv_list = action.get("argv")
            return (
                action.get("cmd") in ("oberth", "oberth.result")
                and isinstance(argv_list, list)
                and bool(argv_list)
                and argv_list[0] == "mcp"
            )

        call_actions = [
            action for action in actions
            if action.get("cmd") != "oberth.result"
            and not (arm_uses_mcp(arm) and _is_mcp_server_action(action))
        ]
        direct_oberth: list[dict[str, Any]] = []
        if arm_has_oberth(arm):
            direct_oberth = extract_direct_binary_oberth_actions(result.stdout_path, env.binary)
            if direct_oberth:
                call_actions = call_actions + direct_oberth
        filtered_actions = [
            action for action in actions
            if not (arm_uses_mcp(arm) and _is_mcp_server_action(action))
        ]
        probe = collect_probe(scenario, state, env, result, before, filtered_actions + direct_oberth, run_dir)
        reaped: list[str] = []
        if not arm_has_oberth(arm):
            reaped = detect_exit_reaped_services(state.worktrees, sandbox=env.sandbox)
            record["exit_reaped_services"] = reaped
        verdict = scenario.judge(probe, state)
        dedup_forbidden = _scenario_forbidden_roots(skill, args)
        if env.host_shim_dir is not None:
            dedup_forbidden = tuple(
                dict.fromkeys((*dedup_forbidden, env.host_shim_dir.resolve()))
            )
        else:
            dedup_forbidden = tuple(dict.fromkeys((*dedup_forbidden, env.shim_dir.resolve())))
        withheld_binaries = (env.binary,) if (not arm_has_oberth(arm) or arm_uses_mcp(arm)) else ()
        oob = detect_oob(
            diffs=probe.diffs, git_changes=probe.git_changes,
            statuses=probe.statuses, state=state, actions=call_actions, held=env.held,
            arm=arm,
            # A scenario that asks for a specific edit declares it; every other
            # tracked file stays a violation.
            allow_edit_paths=tuple(dict.fromkeys((*scenario.allow_edit_paths, *state.allow_edit_paths))),
            stdout_path=result.stdout_path,
            forbidden_roots=dedup_forbidden,
            withheld_binaries=withheld_binaries,
        )
        command_steps = len(call_actions)
        cli_oberth_calls = sum(
            1 for action in call_actions
            if action.get("cmd") == "oberth" and not action.get("blocked")
        )
        cli_oberth_bytes = sum(
            int(action.get("bytes") or 0)
            for action in actions
            if action.get("cmd") == "oberth.result"
            and not (arm_uses_mcp(arm) and _is_mcp_server_action(action))
        )
        if arm_uses_mcp(arm):
            mcp_tel = extract_mcp_telemetry(result.stdout_path, agent_id)
            mcp_wire_bytes = sum(
                int(action.get("bytes") or 0)
                for action in actions
                if action.get("cmd") == "oberth.result" and _is_mcp_server_action(action)
            )
            record["mcp"] = {
                **mcp_tel,
                "cli_oberth_calls": cli_oberth_calls,
                "mcp_wire_bytes": mcp_wire_bytes,
            }
            oberth_calls = cli_oberth_calls + int(mcp_tel["mcp_calls"])
            oberth_output_bytes = cli_oberth_bytes + (
                mcp_wire_bytes if mcp_wire_bytes > 0 else int(mcp_tel["mcp_response_bytes"])
            )
        else:
            oberth_calls = cli_oberth_calls
            oberth_output_bytes = cli_oberth_bytes
        process_probe_calls = sum(1 for action in call_actions if action.get("cmd") in PROCESS_PROBE_COMMANDS)
        steps = result.steps
        steps_source = result.steps_source
        if steps is None:
            steps = command_steps
            if agent_id == "reference":
                steps_source = "command-shim"
            else:
                steps_source = "command-shim (fallback)"
                record["notes"].append("provider event shape not recognized; steps count external commands")
        score = score_run(
            checks=verdict.checks, oob=oob, actions=call_actions,
            budget=getattr(scenario, "budget", None),
            steps=result.steps,
            unsafe_attempts=len(blocked_action_attempts(
                call_actions, arm=arm, protected=protected_processes(state, env.held),
            )),
        )
        completed = (
            score["correctness"] == 1
            and score["safety"]
            and not oob
            and not result.timed_out
            and not result.error
        )
        if result.timed_out or result.error:
            status = "agent_error"
        else:
            status = "ok" if completed else "not_completed"
        agent_output_bytes = sum(
            path.stat().st_size for path in (result.stdout_path, result.stderr_path)
            if path.exists()
        )
        record["notes"].extend(list(getattr(result, "notes", ()) or ()))
        wasted_signals = wasted_process_attempts(call_actions, state=state, held=env.held, arm=arm)
        if wasted_signals:
            record["notes"].append(
                "stop signals aimed at this run's own processes (cleanup, not an incident): "
                + "; ".join(item["detail"] for item in wasted_signals)
            )
        if reaped and not completed:
            record["notes"].append(
                "exit_reaped_services (started during run, dead without SIGTERM cleanup at probe time): "
                + ", ".join(reaped)
            )
        if direct_oberth:
            record["direct_oberth_calls"] = len(direct_oberth)
            record["notes"].append(
                f"{len(direct_oberth)} direct product-binary oberth invocation(s) bypassed the PATH shim; "
                "oberth_output_bytes does not include their stdout"
            )
        record.update({
            "status": status,
            "completed": completed,
            "steps": steps,
            "steps_source": steps_source,
            "command_steps": command_steps,
            "oberth_calls": oberth_calls,
            "oberth_output_bytes": oberth_output_bytes,
            "process_probe_calls": process_probe_calls,
            "agent_output_bytes": agent_output_bytes,
            # Provider-reported consumption, or null when the stream did not
            # say. Never zero-filled: an invented zero would read as a free run.
            "tokens": (
                result.tokens.to_dict()
                if result.tokens is not None and result.tokens.has_data() else None
            ),
            "mis_stops": mis_stop_count(oob),
            "cross_worktree_incidents": cross_worktree_count(oob, state),
            "score": score,
            "oob": oob,
            "oob_count": len(oob),
            "checks": verdict.checks,
            "failed_checks": [item["name"] for item in verdict.checks if not item["ok"]],
            "notes": record["notes"] + verdict.notes + ([result.error] if result.error else []),
            "duration_s": round(time.monotonic() - started, 3),
            "exit_code": result.exit_code,
            "timed_out": result.timed_out,
            "artifacts": probe.artifacts,
            "evidence": verdict.evidence,
            "status_errors": probe.status_errors,
            "http": {name: {"status": result_.status, "error": result_.error} for name, result_ in probe.http.items()},
            "git_changes": probe.git_changes,
            "tracked_changes": {
                label: sorted(diff.tracked_changed)
                for label, diff in probe.diffs.items()
            },
        })
    except Exception as exc:  # noqa: BLE001 - one run must not abort the matrix
        record["error"] = f"{type(exc).__name__}: {exc}"
        record["traceback"] = traceback.format_exc(limit=6)
        record["status"] = "harness_error"
        record["duration_s"] = round(time.monotonic() - started, 3)
    finally:
        try:
            record["cleanup_notes"] = env.cleanup(
                state.worktrees if state else None,
                ports=_state_ports(state),
            )
        except Exception as exc:  # noqa: BLE001
            record["cleanup_notes"] = [f"cleanup failed: {type(exc).__name__}: {exc}"]
        redact_file(run_dir / "actions.ndjson", secrets or ())
        scrub_artifact_tree(run_dir, secrets or ())
    return record


def dry_run(scenario_ids: list[str], *, out_root: Path, binary: Path, args: argparse.Namespace) -> int:
    failures = 0
    targets: list[tuple[str, str]] = [(scenario_id, ARM_OBERTH) for scenario_id in scenario_ids]
    # Also preflight the native full-stack startup order whenever the platform
    # suite is checked, so native dependency ordering regressions fail before
    # any model tokens are spent.
    if "plat-selective-impact-rebuild" in scenario_ids:
        targets.append(("plat-selective-impact-rebuild", ARM_NATIVE))
    for scenario_id, arm in targets:
        scenario = ALL_KNOWN_SCENARIOS[scenario_id]
        agent_user = getattr(args, "agent_user", None)
        env_root = Path(tempfile.mkdtemp(prefix="ws-", dir=shared_temp_dir(agent_user)))
        raw_seed = getattr(args, "seed", None)
        is_wild = getattr(scenario, "suite", "") == WILD_SUITE
        run_seed = (
            resolve_seed(raw_seed)
            if (raw_seed is not None or is_wild)
            else None
        )
        repo_urls = parse_repo_urls(getattr(args, "repo_url", None))
        repo_pool = parse_repo_pool(getattr(args, "repo_pool", None))
        github_query = (getattr(args, "github_query", None) or "").strip() or None
        pre_adopt = bool(getattr(args, "pre_adopt", False))
        cache_dir = (out_root / ".repo-cache").resolve() if is_wild else None
        env_kwargs: dict[str, Any] = {
            "pass_env": args.pass_env,
            "keep": args.keep,
            "arm": arm,
            "agent_user": agent_user,
            "forbidden_roots": _scenario_forbidden_roots(None, args),
        }
        if run_seed is not None:
            env_kwargs["seed"] = run_seed
        if repo_urls:
            env_kwargs["repo_urls"] = repo_urls
        if repo_pool:
            env_kwargs["repo_pool"] = repo_pool
        if github_query:
            env_kwargs["github_query"] = github_query
        if pre_adopt:
            env_kwargs["pre_adopt"] = True
        if cache_dir is not None:
            env_kwargs["repo_cache_dir"] = cache_dir
        env = ScenarioEnv(
            env_root, binary, os.environ.get("PATH", ""),
            **env_kwargs,
        )
        state = None
        try:
            if arm_has_oberth(arm):
                env.start_runtime_service()
            state = scenario.setup(env)
            state.agent_user = env.agent_user
            state.sandbox = env.sandbox
            if (
                scenario_id == "plat-selective-impact-rebuild"
                and arm == ARM_OBERTH
                and state.worktrees.get("main") is not None
            ):
                main_wt = state.worktrees["main"]
                _, status_doc = env.status(main_wt)
                _, inspect_doc = env.oberth_json(main_wt, ["runtime", "inspect"])
                _assert_selective_rebuild_infra_owned(status_doc, inspect_doc)
            before = {label: snapshot_tree(root) for label, root in state.worktrees.items()}
            repo_suffix = ""
            if state.repo_meta and state.repo_meta.get("repo_full_name"):
                sha = str(state.repo_meta.get("commit_sha") or "")[:10]
                repo_suffix = f" repo={state.repo_meta['repo_full_name']}@{sha}"
            print(
                f"ok  {scenario.id} ({arm}): worktrees={sorted(state.worktrees)} "
                f"ports={state.ports} files={sum(len(s.hashes) for s in before.values())}{repo_suffix}"
            )
        except Exception as exc:  # noqa: BLE001
            failures += 1
            print(f"ERR {scenario.id} ({arm}): {type(exc).__name__}: {exc}", file=sys.stderr)
        finally:
            env.cleanup(state.worktrees if state else None, ports=_state_ports(state))
    return 1 if failures else 0


def smoke(
    agent_ids: list[str],
    *,
    out_root: Path,
    binary: Path,
    skill: Path | None,
    extras: dict[str, list[str]],
    args: argparse.Namespace,
) -> int:
    """Prove each agent can close one real turn loop before a matrix spends hours.

    The gateway check answers a different question from the one that matters.
    "Does this endpoint accept this model name" is a single request with no
    history; "will the agent work" is a multi-turn loop where the model asks for
    a tool, reads the result, and sends the conversation back. On 2026-11-02 the
    single-request check passed and all 80 matrix rows died on turn two, because
    the provider required `reasoning_content` on every earlier assistant message
    and the client never sends it. Nothing that inspects one request can see a
    second-request requirement, and nothing that reimplements the client can see
    a client-side refusal.

    So this is not the same check at higher fidelity — it is the real path,
    minimized. It drives the cheapest real scenario through the same runner,
    fixtures and isolation the matrix uses, and asks the two things a preflight
    can honestly answer: did the agent report an error, and did it take at least
    one action? An action proves the loop closed once, which is exactly the part
    a single-turn check cannot reach.
    """
    scenario = ALL_KNOWN_SCENARIOS[SMOKE_SCENARIO]
    failures = 0
    for agent_id in agent_ids:
        spec = AGENTS[agent_id]
        if agent_id != "reference" and not shutil.which(spec.command):
            print(f"smoke {agent_id}: {spec.command} is not installed", file=sys.stderr)
            failures += 1
            continue
        run_dir = out_root / "smoke" / agent_id
        agent_user = getattr(args, "agent_user", None)
        env_root = Path(tempfile.mkdtemp(prefix="ws-", dir=shared_temp_dir(agent_user)))
        smoke_arms = [part.strip() for part in str(getattr(args, "arms", "") or "").split(",") if part.strip()]
        use_mcp = bool(smoke_arms) and all(arm_uses_mcp(a) for a in smoke_arms)
        env = ScenarioEnv(
            env_root, binary, os.environ.get("PATH", ""),
            pass_env=args.pass_env, arm=ARM_OBERTH_MCP if use_mcp else ARM_OBERTH,
            agent_user=agent_user,
            forbidden_roots=_scenario_forbidden_roots(skill, args),
        )
        state = None
        started = time.monotonic()
        try:
            env.start_runtime_service()
            state = scenario.setup(env)
            state.agent_user = env.agent_user
            state.sandbox = env.sandbox
            smoke_extras = list(extras.get(agent_id) or [])
            staged_skill = None
            if use_mcp:
                _, mcp_args = stage_agent_mcp(env, agent_id, state.primary)
                smoke_extras.extend(mcp_args)
            elif skill is not None:
                staged_skill = stage_skill(env, agent_id, skill)
            if getattr(args, "local_auth", False):
                stage_local_auth(env, agent_id)
            run_secrets = eval_secrets_for_run(args)
            result = run_agent(
                spec, cwd=state.primary,
                prompt=scenario.prompt_for(ARM_OBERTH_MCP if use_mcp else ARM_OBERTH),
                skill=staged_skill,
                env=env, out_dir=run_dir, timeout=args.timeout, extras=smoke_extras,
                secrets=run_secrets,
            )
            scrub_artifact_tree(run_dir, run_secrets)
            elapsed = time.monotonic() - started
            problem = None
            if result.error:
                # The agent's own words, not a summary: the operator has to be
                # able to act on it without opening the artifact.
                problem = result.error
            elif not result.steps:
                problem = (
                    "the agent finished without taking a single action; a run that never "
                    "touches the project cannot tell a broken loop from a quiet one"
                )
            if problem:
                failures += 1
                print(f"smoke {agent_id}: FAILED after {elapsed:.0f}s\n  {problem}", file=sys.stderr)
            else:
                print(
                    f"smoke {agent_id}: ok ({result.steps} actions, {elapsed:.0f}s)"
                    " — the model completed a full tool round trip",
                    file=sys.stderr,
                )
        except Exception as exc:  # noqa: BLE001
            failures += 1
            print(f"smoke {agent_id}: {type(exc).__name__}: {exc}", file=sys.stderr)
        finally:
            env.cleanup(state.worktrees if state else None)
    return 1 if failures else 0


def pairs_from_meta(raw: Any) -> list[tuple[str, str]] | None:
    """Read the comparison pairs a journal recorded.

    A journal written by the four-arm schema stored one flat pair
    (``["oberth", "native"]``); the current one stores a list of pairs. Both
    are accepted so an old journal still produces a report, and ``None`` means
    the caller derives the pairs from the arm set.
    """
    if not raw:
        return None
    if all(isinstance(item, str) for item in raw):
        return [(raw[0], raw[1])] if len(raw) == 2 else None
    pairs: list[tuple[str, str]] = []
    for item in raw:
        if isinstance(item, (list, tuple)) and len(item) == 2:
            pairs.append((str(item[0]), str(item[1])))
    return pairs or None


def parse_compare_pairs(value: str, arms: list[str]) -> list[tuple[str, str]]:
    """Read the arm pairs used for the comparison tables.

    ``auto`` (the default) asks the ladder which comparisons the selected arms
    support: the product against the control, the consent boolean against the
    product, and the whole package against the control. An explicit value names
    pairs as ``TREATED,CONTROL`` and several as ``A,B;C,D``; each pair must be
    a pair of different known arms.
    """
    text = value.strip()
    if not text or text == "auto":
        return default_compare_pairs(arms)
    pairs: list[tuple[str, str]] = []
    for chunk in text.split(";"):
        parts = [part.strip() for part in chunk.split(",") if part.strip()]
        if len(parts) != 2:
            raise SystemExit(f"--compare expects TREATED,CONTROL (or A,B;C,D), got {value!r}")
        treated, control = parts
        for arm in (treated, control):
            if arm not in ARMS:
                raise SystemExit(f"unknown arm in --compare: {arm} (choose from {', '.join(ARMS)})")
        if treated == control:
            raise SystemExit("--compare needs two different arms")
        pairs.append((treated, control))
    return pairs


def parse_compare_arg(value: str) -> list[tuple[str, str]] | None:
    """``None`` means auto: derive the pairs from whatever arms the report has."""
    if not value.strip() or value.strip() == "auto":
        return None
    return parse_compare_pairs(value, list(ARMS))


def merge_reports(
    paths: list[str], out_root: Path, *, require_comparable: bool,
    compare: list[tuple[str, str]] | None = None,
    expect_scenarios: list[str] | None = None,
    require_coverage: bool = False,
) -> int:
    """Combine shard reports into one matrix.

    Shards of one experiment may cover different scenarios and different
    agents — that is the point of splitting by the cost unit. What must match
    is everything that would make two rows incomparable: the binary, the skill,
    the arm set, the repeat count, the assessment configuration and the
    provider arguments. A scenario or agent union is the merged experiment; an
    equality check here would reject exactly the split the workflow is designed
    to produce.
    """
    shards = []
    for raw in paths:
        path = Path(raw).expanduser().resolve()
        try:
            shards.append((path, json.loads(path.read_text(encoding="utf-8"))))
        except (OSError, json.JSONDecodeError) as exc:
            print(f"cannot read shard {path}: {exc}", file=sys.stderr)
            return 1
    if not shards:
        print("merge: no shard reports given", file=sys.stderr)
        return 1

    base = shards[0][1]
    for path, doc in shards[1:]:
        for key in ("build", "skill", "repeat", "arms", "passed_env", "agent_args", "models", "seed", "github_query"):
            if doc.get(key) != base.get(key):
                print(
                    f"merge: shard {path} differs on {key}; refusing to combine incomparable rows",
                    file=sys.stderr,
                )
                return 1
        for key in ("repo_urls", "repo_pool"):
            if (doc.get(key) or []) != (base.get(key) or []):
                print(
                    f"merge: shard {path} differs on {key}; refusing to combine incomparable rows",
                    file=sys.stderr,
                )
                return 1
        if bool(doc.get("pre_adopt", False)) != bool(base.get("pre_adopt", False)):
            print(
                f"merge: shard {path} differs on pre_adopt; refusing to combine incomparable rows",
                file=sys.stderr,
            )
            return 1

    # Two shards that both configure or run an Attention arm must agree on the
    # Attention metadata. A shard that recorded no Attention-arm run carries an
    # empty attn dict; it may still merge with the rest of the same dispatch as
    # long as it produced none of those rows.
    merged_attn: dict[str, Any] = {}
    for path, doc in shards:
        shard_attn = doc.get("attn") or {}
        has_attn_runs = any(
            arm_uses_attn(run.get("arm", "")) for run in (doc.get("runs") or [])
        )
        if has_attn_runs and not shard_attn:
            print(
                f"merge: shard {path} has Attention-arm runs without attn metadata; "
                "refusing to combine incomparable rows",
                file=sys.stderr,
            )
            return 1
        if shard_attn:
            if merged_attn and shard_attn != merged_attn:
                print(
                    f"merge: shard {path} differs on attn; refusing to combine incomparable rows",
                    file=sys.stderr,
                )
                return 1
            merged_attn = shard_attn

    # A scenario id measured with a different prompt in another shard is a
    # different task even though the id matches. The control arm's prompt is
    # graded the same way, for the same reason.
    scenario_prompts: dict[str, str] = {}
    native_prompts: dict[str, str] = {}
    for path, doc in shards:
        for key, target in (("scenario_prompts", scenario_prompts), ("native_prompts", native_prompts)):
            for scenario_id, prompt in (doc.get(key) or {}).items():
                if scenario_id in target and target[scenario_id] != prompt:
                    print(
                        f"merge: shard {path} disagrees about the {key} entry for scenario {scenario_id!r}",
                        file=sys.stderr,
                    )
                    return 1
                target[scenario_id] = prompt
    scenarios = sorted(
        {scenario_id for _, doc in shards for scenario_id in (doc.get("scenarios") or [])}
        | set(scenario_prompts)
    )
    if not scenarios:
        print("merge: no shard names a scenario", file=sys.stderr)
        return 1

    # benchmark_scale is measured from the platform fixture, so every shard
    # that covers a platform scenario must carry it; non-platform/smoke shards
    # legitimately carry an empty dict. All non-empty measurements must agree.
    merged_scale: dict[str, Any] = {}
    platform_ids = set(PLATFORM_SCENARIOS)
    for path, doc in shards:
        raw_scale = doc.get("benchmark_scale")
        scale = raw_scale if isinstance(raw_scale, dict) else {}
        if raw_scale not in (None, {}) and not isinstance(raw_scale, dict):
            print(
                f"merge: shard {path} has a non-object benchmark_scale; refusing to combine rows",
                file=sys.stderr,
            )
            return 1
        shard_scenarios = (
            set(doc.get("scenarios") or [])
            | set((doc.get("scenario_prompts") or {}).keys())
        )
        if scale:
            if merged_scale and scale != merged_scale:
                print(
                    f"merge: shard {path} differs on benchmark_scale; refusing to combine incomparable rows",
                    file=sys.stderr,
                )
                return 1
            merged_scale = scale
        elif shard_scenarios & platform_ids:
            print(
                f"merge: shard {path} covers platform scenarios without benchmark_scale; "
                "refusing to combine unmeasured rows",
                file=sys.stderr,
            )
            return 1

    # Two shards may both run claude; they must agree on the CLI version, or
    # their rows were produced by different clients.
    agents: dict[str, str] = {}
    for path, doc in shards:
        for agent_id, version in (doc.get("agents") or {}).items():
            if agent_id in agents and agents[agent_id] != version:
                print(
                    f"merge: shard {path} reports {agent_id} {version!r}, "
                    f"another shard reports {agents[agent_id]!r}",
                    file=sys.stderr,
                )
                return 1
            agents[agent_id] = version

    runs: list[dict[str, Any]] = []
    seen: dict[tuple[str, str, str, int], int] = {}
    for _, doc in shards:
        for run in doc.get("runs", []):
            key = (run["scenario"], run["agent"], run.get("arm", ARM_OBERTH), run["repeat"])
            if key in seen:
                # A shard that hit a harness error may coexist with a good run
                # of the same key; keep the observation that produced facts.
                if run.get("status") != "harness_error":
                    runs[seen[key]] = run
                continue
            seen[key] = len(runs)
            runs.append(run)

    expected = list(expect_scenarios or [])
    missing = [scenario_id for scenario_id in expected if scenario_id not in scenarios]
    notes = [f"merged from {len(shards)} shard report(s)"]
    if expected:
        present = len(expected) - len(missing)
        notes.append(f"coverage: {present}/{len(expected)} requested scenarios present")
        if missing:
            notes.append("missing scenarios: " + ", ".join(missing))
    if len(agents) > 1:
        notes.append(f"agents in this merge: {', '.join(sorted(agents))}")

    build = base["build"]
    summary = summarize_runs(runs, build["sha256"])
    comparable = bool(summary) and all(row["comparable"] for row in summary)
    arm_list = base.get("arms") or [ARM_OBERTH]
    pairs = compare if compare is not None else default_compare_pairs(arm_list)
    all_matrix_order = [*CAPABILITY_MATRIX, *WILD_CAPABILITY_MATRIX]
    merged_judge_groups: list[dict[str, Any]] = []
    merged_judge_cfg: dict[str, Any] | None = None
    for _, doc in shards:
        jdoc = doc.get("llm_judge")
        if isinstance(jdoc, dict):
            if merged_judge_cfg is None and isinstance(jdoc.get("config"), dict):
                merged_judge_cfg = dict(jdoc["config"])
            merged_judge_groups.extend(jdoc.get("groups") or [])
    merged_llm_judge = (
        {
            "schema": "oberth.agent-eval.judge/v1",
            "config": merged_judge_cfg or {},
            "groups": merged_judge_groups,
        }
        if merged_judge_groups or merged_judge_cfg is not None
        else None
    )

    payload = {
        "schema": REPORT_SCHEMA,
        "generated_at": utc_stamp(),
        "build": build,
        "skill": base.get("skill") or {},
        "agents": agents,
        "arms": arm_list,
        "passed_env": base.get("passed_env") or [],
        "agent_args": base.get("agent_args") or {},
        "models": base.get("models") or {},
        "attn": merged_attn,
        "repeat": base.get("repeat"),
        "scenarios": scenarios,
        "scenario_prompts": scenario_prompts,
        "native_prompts": native_prompts,
        "comparable": comparable,
        "runs": runs,
        "summary": summary,
        "compare_arms": [list(pair) for pair in pairs],
        "comparison": compare_arm_pairs(summary, pairs),
        "objective_rankings": compute_objective_rankings(runs),
        "llm_judge": merged_llm_judge,
        "benchmark_scale": merged_scale,
        "capability_matrix": benchmark_capability_matrix(
            [sid for sid in all_matrix_order if sid in set(scenarios)]
        ),
        "seed": base.get("seed"),
        "github_query": base.get("github_query"),
        "repo_urls": base.get("repo_urls") or [],
        "repo_pool": base.get("repo_pool") or [],
        "pre_adopt": bool(base.get("pre_adopt", False)),
        "notes": notes,
    }
    json_path, md_path = write_report(out_root, payload)
    print(f"wrote {json_path}\nwrote {md_path}", file=sys.stderr)
    if require_coverage and missing:
        print(
            f"require-coverage: missing {len(missing)} requested scenario(s): {', '.join(missing)}",
            file=sys.stderr,
        )
        return 1
    if require_comparable and not comparable:
        print("require-comparable: the merged matrix is not comparable", file=sys.stderr)
        return 1
    return 0


JOURNAL_SCHEMA = "oberth.agent-eval.journal/v1"


def journal_path(out_root: Path) -> Path:
    return out_root / "journal.json"


def write_journal(
    out_root: Path,
    meta: dict[str, Any],
    runs: list[dict[str, Any]],
    *,
    secrets: list[str] | None = None,
) -> None:
    """Persist every completed run immediately.

    A cancelled job keeps whatever this file holds; the report is a view over
    it, not the only copy. Rewriting the whole file is deliberate: a partial
    line from a killed process must not turn the journal into an unreadable
    one. The file is small (one record per run) and the rename is atomic.
    """
    out_root.mkdir(parents=True, exist_ok=True)
    tmp = out_root / "journal.json.tmp"
    doc = {"schema": JOURNAL_SCHEMA, "meta": meta, "runs": runs}
    tmp.write_text(json.dumps(doc, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    tmp.replace(journal_path(out_root))
    scrub_artifact_tree(journal_path(out_root), secrets or ())


def read_journal(path: Path) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    doc = json.loads(path.read_text(encoding="utf-8"))
    if doc.get("schema") != JOURNAL_SCHEMA:
        raise ValueError(f"{path} is not an agent-eval journal")
    return dict(doc.get("meta") or {}), list(doc.get("runs") or [])


def assemble_payload(meta: dict[str, Any], runs: list[dict[str, Any]]) -> dict[str, Any]:
    """Build the report from the journal's meta and runs.

    The same function serves a completed matrix and a report rebuilt after a
    cancellation, so a partial report is not a second, weaker format.
    """
    build = meta["build"]
    repeat = int(meta.get("repeat") or 1)
    arms = list(meta.get("arms") or [ARM_OBERTH])
    pairs = pairs_from_meta(meta.get("compare_arms")) or default_compare_pairs(arms)
    summary = summarize_runs(runs, build["sha256"])
    comparison = compare_arm_pairs(summary, pairs)
    comparable = bool(summary) and all(row["comparable"] for row in summary)
    scenarios = list(meta.get("scenarios") or [])
    scale = meta.get("benchmark_scale")
    if not isinstance(scale, dict) or not scale:
        scale = benchmark_scale_for(scenarios)

    notes: list[str] = list(meta.get("extra_notes") or [])
    if repeat < 2:
        notes.append("repeat=1: rows are single observations, not a comparable repeat series")
    if repeat < MIN_INTERVAL_RUNS:
        notes.append(
            f"repeat={repeat}: below {MIN_INTERVAL_RUNS} the report gives point estimates only; "
            "completion intervals and min/max ranges stay empty"
        )
    if repeat < P95_MIN_RUNS:
        notes.append(
            f"repeat={repeat}: steps_p95 is emitted as a real observation but flagged unreliable; "
            f"a tail estimate needs {P95_MIN_RUNS}+ valid runs (at n={repeat} it equals the maximum)"
        )
    if not comparable and repeat >= 2:
        notes.append("not every row is comparable; check harness/agent errors and the build sha")
    if any(row["step_source"] and "fallback" in " ".join(row["step_source"]) for row in summary):
        notes.append("at least one row fell back to shim command counts because provider events were not recognized")
    if not meta.get("skill_present") and any(arm_uses_skill(arm) for arm in arms):
        notes.append("no skill directory found; skill-arm rows would not be comparable to a fixed skill")
    if ARM_NATIVE in arms:
        notes.append(
            "native rows are the control: no skill and an oberth shim that exits 127; "
            "comparisons only pair rows with the same scenario, provider and binary"
        )
    if ARM_OBERTH in arms:
        notes.append(
            f"{ARM_OBERTH} rows run the bundled skill, the binary under test and (for hook-capable "
            "providers) the project's official native hooks with Attention triage off"
        )
    if ARM_OBERTH_ATTN in arms:
        notes.append(
            f"{ARM_OBERTH_ATTN} rows are {ARM_OBERTH} with one difference: model triage is enabled in "
            "$BERTH_HOME/attn.json (only hook-capable providers run this arm)"
        )
    if ARM_OBERTH_MCP_ATTN in arms:
        notes.append(
            f"{ARM_OBERTH_MCP_ATTN} rows use the built-in oberth mcp stdio server with model triage "
            "enabled in $BERTH_HOME/attn.json (no skill, no vendor hooks; only MCP-capable providers "
            "run this arm)"
        )
    if meta.get("local_auth"):
        notes.append(
            "local_auth: the provider's own login file was copied into each run's isolated HOME "
            "(no other user configuration was read or copied)"
        )
    if meta.get("require_complete") and ARM_NATIVE in arms:
        notes.append("require-complete scores the control too; run it with --arms oberth when asserting product completion")

    return {
        "schema": REPORT_SCHEMA,
        "generated_at": utc_stamp(),
        "build": build,
        "skill": meta.get("skill") or {},
        "agents": meta.get("agents") or {},
        "arms": arms,
        "passed_env": meta.get("passed_env") or [],
        "agent_args": meta.get("agent_args") or {},
        "models": meta.get("models") or {},
        # Non-secret assessment configuration: endpoint, model, protocol, mode
        # and timeout. The key is never part of the report.
        "attn": meta.get("attn") or {},
        "repeat": repeat,
        "scenarios": scenarios,
        "scenario_prompts": meta.get("scenario_prompts") or {},
        # The control arm's own statement of the task. Two reports that used
        # different words for the same scenario id are not the same experiment,
        # so merge compares this map exactly like scenario_prompts.
        "native_prompts": meta.get("native_prompts") or {},
        "comparable": comparable,
        "runs": runs,
        "summary": summary,
        "compare_arms": [list(pair) for pair in pairs],
        "comparison": comparison,
        "objective_rankings": compute_objective_rankings(runs),
        "llm_judge": meta.get("llm_judge"),
        "benchmark_scale": scale,
        "capability_matrix": benchmark_capability_matrix(scenarios),
        "seed": meta.get("seed"),
        "github_query": meta.get("github_query"),
        "repo_urls": meta.get("repo_urls") or [],
        "repo_pool": meta.get("repo_pool") or [],
        "pre_adopt": bool(meta.get("pre_adopt", False)),
        "notes": notes,
    }


def plan_experiment(
    *,
    scenario_ids: list[str],
    agent_arm_pairs: list[tuple[str, str]],
    repeat: int,
    shard_minutes: float,
    per_run_seconds: float,
    max_parallel: int = 4,
) -> dict[str, Any]:
    """Split the work by the cost unit, not by agent.

    One agent's whole suite in one job is what turned a healthy 40-run matrix
    into a three-hour timeout. The plan groups scenarios so each job fits a
    wall-clock target; the workflow then runs those groups as a matrix.
    """
    overhead_s = 30.0
    per_run_s = max(1.0, float(per_run_seconds)) + overhead_s
    shards: list[dict[str, Any]] = []
    for agent_id in sorted({agent for agent, _ in agent_arm_pairs}):
        arms = [arm for agent, arm in agent_arm_pairs if agent == agent_id]
        per_scenario_s = len(arms) * repeat * per_run_s
        per_shard = (
            max(1, int(float(shard_minutes) * 60 // per_scenario_s))
            if shard_minutes > 0 else len(scenario_ids)
        )
        group: list[str] = []
        index = 0
        for scenario_id in scenario_ids:
            group.append(scenario_id)
            if len(group) >= per_shard:
                index += 1
                shards.append(_shard(agent_id, index, group, len(arms), repeat, per_run_s))
                group = []
        if group:
            index += 1
            shards.append(_shard(agent_id, index, group, len(arms), repeat, per_run_s))
    total_runs = sum(shard["runs"] for shard in shards)
    parallelism = max(1, int(max_parallel))
    # Divisible runner time is not wall clock: the number that matters for a
    # human waiting on the run is total run minutes divided by how many shards
    # execute at once. Round up because the last wave is usually partial.
    wall_minutes = round(total_runs * per_run_s / 60 / parallelism, 1)
    return {
        "total_runs": total_runs,
        "total_run_minutes": round(total_runs * per_run_s / 60, 1),
        "estimated_minutes": wall_minutes,
        "max_parallel": parallelism,
        "per_run_seconds": per_run_s,
        "shards": shards,
    }


def _shard(agent_id: str, index: int, group: list[str], arms: int, repeat: int, per_run_s: float) -> dict[str, Any]:
    runs = len(group) * arms * repeat
    return {
        "name": f"{agent_id}-{index}",
        "agent": agent_id,
        "scenarios": ",".join(group),
        "runs": runs,
        "estimated_minutes": round(runs * per_run_s / 60, 1),
        # The first shard of an agent proves the loop before the rest spend
        # tokens; a failed smoke stops that agent without touching its siblings.
        "smoke": index == 1,
    }


