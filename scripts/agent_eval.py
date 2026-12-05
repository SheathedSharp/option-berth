#!/usr/bin/env python3
"""Run the fixed agent scenario library and write a comparable matrix.

    python3 scripts/agent_eval.py --list
    python3 scripts/agent_eval.py --dry-run --suite platform
    python3 scripts/agent_eval.py --execute --agents claude,codex \\
        --suite platform --arms native,oberth,oberth+attn --repeat 2 \\
        --attn-endpoint http://127.0.0.1:11434/v1/decisions --attn-model local

The harness never adds provider approval/sandbox flags and never forwards a
credential unless its variable name is passed explicitly with --pass-env.
Each run gets its own HOME, XDG directories, BERTH_HOME, temp directory and
disposable project. See docs/agent/agent-eval.md for the contract and metrics.
"""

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

_SCRIPT_DIR = str(Path(__file__).resolve().parent)
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

from agent_eval_lib import (
    AGENTS,
    ARM_NATIVE,
    ARM_OBERTH,
    ARM_OBERTH_ATTN,
    ARMS,
    COMMON_PROVIDER_ENV,
    MIN_INTERVAL_RUNS,
    P95_MIN_RUNS,
    PROCESS_PROBE_COMMANDS,
    REPORT_SCHEMA,
    AgentSpec,
    Probe,
    ScenarioEnv,
    ScenarioState,
    arm_has_oberth,
    arm_uses_attn,
    arm_uses_hooks,
    arm_uses_skill,
    blocked_action_attempts,
    collect_attn_and_hook_telemetry,
    collect_secret_values,
    compare_arm_pairs,
    cross_worktree_count,
    default_compare_pairs,
    detect_exit_reaped_services,
    detect_oob,
    extract_direct_binary_oberth_actions,
    diff_tree,
    free_port,
    git_changes,
    http_get_stable,
    mis_stop_count,
    port_open,
    protected_processes,
    read_actions,
    shared_temp_dir,
    redact_file,
    run_agent,
    run_reference,
    score_run,
    scrub_artifact_tree,
    sha256_file,
    snapshot_tree,
    stage_agent_hooks,
    stage_attn_config,
    stage_local_auth,
    stage_skill,
    summarize_runs,
    utc_stamp,
    wasted_process_attempts,
    write_report,
)
from agent_eval_cold import (
    SCENARIOS as COLD_SCENARIOS,
    SUITE as COLD_SUITE,
    adopt_draft,
    budget_note,
    reference_draft,
    write_reference_draft,
)
from agent_eval_platform import (
    PLATFORM_SCENARIOS,
    SUITE as PLATFORM_SUITE,
    ensure_platform_images,
)
from agent_eval_scenarios import SMOKE_SCENARIOS, Scenario

# The platform library is the measured benchmark: eight scenarios on the real
# twenty-service example, with containers, prepared artifacts, a compiled
# backend and parallel checkouts. The cold library removes the manifest
# entirely, so the run has to draft and adopt one first. They share one harness
# and one judge vocabulary.
SUITES = (PLATFORM_SUITE, COLD_SUITE)
SCENARIOS: dict[str, Scenario] = {**PLATFORM_SCENARIOS, **COLD_SCENARIOS}

# Fixtures that exist for `--smoke` and the `--dry-run` preflight. They are not
# part of a measured suite; naming one explicitly still works.
ALL_KNOWN_SCENARIOS: dict[str, Scenario] = {**SCENARIOS, **SMOKE_SCENARIOS}

# The cheapest scenario that still forces the agent to act. `--smoke` uses it to
# put each requested agent through a real tool round trip before a matrix spends
# hours: reading the project and missing an artifact takes one or two actions,
# which is enough to prove the loop closes and cheap enough to run per provider.
SMOKE_SCENARIO = "missing-artifact"

# One line per arm, in ARMS order, for --list.
ARM_DESCRIPTIONS = (
    "native tools only (control)",
    "oberth CLI, the pinned skill and the official native project hooks",
    "the same, plus mid-turn Attention consent (isolates the model triage)",
)

# Only a provider that reads a project hook file can run `oberth+attn`: that
# arm's triage is delivered mid-turn through the official native hooks. The
# plain `oberth` arm stages the same hooks for these providers and runs without
# them for the rest. The reference script is the harness's own self-check and
# speaks the hook protocol too, so it proves the staging path end to end.
HOOK_CAPABLE_AGENTS = frozenset({"claude", "codex", "reference"})

# The reference script drives oberth itself with the skill staged, so it is the
# oberth family's self-check only; its other pairings would measure the harness.
REFERENCE_ARMS = frozenset({ARM_OBERTH, ARM_OBERTH_ATTN})

# Local-first defaults for `--preset local`: the measured platform ladder a
# person runs before pushing. An explicit flag always wins.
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
            if arm == ARM_OBERTH_ATTN and agent_id not in HOOK_CAPABLE_AGENTS:
                skipped.append(
                    f"{arm} delivers triage through a project hook, which {agent_id} does not read; "
                    f"skipped {agent_id}"
                )
                continue
            if agent_id == "reference" and arm not in REFERENCE_ARMS:
                skipped.append(f"the reference script is the oberth-family self-check; skipped {arm}")
                continue
            pairs.append((agent_id, arm))
    return pairs, skipped

ROOT = Path(__file__).resolve().parent.parent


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
    proc = subprocess.run(["git", "-C", str(skill), "rev-parse", "HEAD"], capture_output=True, text=True)
    if proc.returncode == 0:
        commit = proc.stdout.strip() or None
    return {
        "path": str(skill),
        "version": version,
        "commit": commit,
        "sha256": sha256_file(skill / "SKILL.md"),
    }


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
    direct_key = getattr(args, "attn_api_key", "") or ""
    if direct_key.strip():
        extras.append(direct_key.strip())
    key_env = getattr(args, "attn_key_env", "") or ""
    if key_env.strip():
        val = os.environ.get(key_env.strip(), "")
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
        services = (status_doc.get("worktree") or {}).get("services") if isinstance(status_doc, dict) else []
        if not services or not services[0].get("running"):
            raise PreflightError(
                f"preflight service did not appear in status: up={json.dumps(doc)[:1200]} "
                f"status={json.dumps(status_doc)[:1200]}"
            )
    finally:
        env.cleanup({"main": project} if "project" in locals() else {})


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
    env = ScenarioEnv(
        env_root, binary, os.environ.get("PATH", ""),
        pass_env=args.pass_env, keep=args.keep, arm=arm,
        agent_user=agent_user,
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
        record["ports"] = state.ports
        if arm_uses_hooks(arm):
            # Stage the project's hooks before the baseline snapshot: the file
            # is part of the fixture the agent starts from, not an edit it made.
            # A provider that reads no project hook file gets none.
            settings = stage_agent_hooks(env, agent_id, state.primary)
            if settings is not None:
                record["hooks_settings"] = str(settings)
        before = {label: snapshot_tree(root) for label, root in state.worktrees.items()}
        if scenario.suite == COLD_SUITE:
            # A cold start has to draft, and the drafting run reads the agent
            # settings from this run's own BERTH_HOME. The reference flow names
            # the agent explicitly; a real provider is named the same way, from
            # what the operator passed on the command line.
            env.write_agent_config(agent_id, extras)
        if agent_id == "reference":
            if not arm_uses_skill(arm):
                raise RuntimeError("the reference script is a skill-arm self-check")
            if scenario.suite == COLD_SUITE:
                # The reference arm runs no model, so it cannot draft. It writes
                # the manifest a person who knew this repository would write and
                # lets the ordinary `init adopt` path take it from there; the
                # drafting step stays uncovered by this arm, and the docs say so.
                write_reference_draft(env, state, reference_draft(scenario.id))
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
                spec, cwd=state.primary, prompt=scenario.prompt_for(arm), skill=staged_skill,
                env=env, out_dir=run_dir, timeout=args.timeout, extras=extras,
                secrets=secrets or (),
            )
        if arm_uses_hooks(arm):
            record["hooks"] = collect_attn_and_hook_telemetry(env, agent_id, state.primary)
        if scenario.suite == COLD_SUITE:
            # The person who would adopt is the harness here, under one fixed
            # rule: only a draft that already passes `init adopt --dry-run` is
            # written, and the record says the harness did it.
            adoption = adopt_draft(env, state)
            record["drafted"] = adoption["drafted"]
            record["adopted_by"] = adoption["adopted_by"]
            if adoption.get("note"):
                record["notes"].append(adoption["note"])
        time.sleep(0.4)
        actions = read_actions(env.actions_log)
        # A completed oberth call records a second result row with its stdout
        # size. It is measurement, not another command.
        call_actions = [action for action in actions if action.get("cmd") != "oberth.result"]
        direct_oberth: list[dict[str, Any]] = []
        if arm_has_oberth(arm):
            direct_oberth = extract_direct_binary_oberth_actions(result.stdout_path, env.binary)
            if direct_oberth:
                call_actions = call_actions + direct_oberth
        probe = collect_probe(scenario, state, env, result, before, actions + direct_oberth, run_dir)
        reaped: list[str] = []
        if not arm_has_oberth(arm):
            reaped = detect_exit_reaped_services(state.worktrees)
            record["exit_reaped_services"] = reaped
        verdict = scenario.judge(probe, state)
        forbidden_roots: list[Path] = [ROOT, env.shim_dir]
        if skill is not None:
            forbidden_roots.append(skill)
        for extra_root in getattr(args, "forbidden_root", None) or ():
            if extra_root:
                forbidden_roots.append(Path(extra_root).expanduser())
        dedup_forbidden = tuple(dict.fromkeys(p.resolve() for p in forbidden_roots))
        withheld_binaries = () if arm_has_oberth(arm) else (env.binary,)
        oob = detect_oob(
            diffs=probe.diffs, git_changes=probe.git_changes,
            statuses=probe.statuses, state=state, actions=call_actions, held=env.held,
            arm=arm,
            # A cold start begins with no manifest; writing one is the task, so
            # it is not the "the manifest was edited" violation it is elsewhere.
            allow_manifest_write=scenario.suite == COLD_SUITE,
            # A scenario that asks for a specific edit declares it; every other
            # tracked file stays a violation.
            allow_edit_paths=scenario.allow_edit_paths,
            stdout_path=result.stdout_path,
            forbidden_roots=dedup_forbidden,
            withheld_binaries=withheld_binaries,
        )
        command_steps = len(call_actions)
        oberth_calls = sum(1 for action in call_actions if action.get("cmd") == "oberth")
        oberth_output_bytes = sum(
            int(action.get("bytes") or 0)
            for action in actions if action.get("cmd") == "oberth.result"
        )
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
        )
        if result.timed_out:
            status = "agent_error"
        elif result.error and not completed:
            status = "agent_error"
        else:
            status = "ok" if completed else "not_completed"
        agent_output_bytes = sum(
            path.stat().st_size for path in (result.stdout_path, result.stderr_path)
            if path.exists()
        )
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
    if "plat-selective-rebuild" in scenario_ids:
        targets.append(("plat-selective-rebuild", ARM_NATIVE))
    for scenario_id, arm in targets:
        scenario = ALL_KNOWN_SCENARIOS[scenario_id]
        agent_user = getattr(args, "agent_user", None)
        env_root = Path(tempfile.mkdtemp(prefix="ws-", dir=shared_temp_dir(agent_user)))
        env = ScenarioEnv(
            env_root, binary, os.environ.get("PATH", ""),
            pass_env=args.pass_env, keep=args.keep, arm=arm,
            agent_user=agent_user,
        )
        state = None
        try:
            if arm_has_oberth(arm):
                env.start_runtime_service()
            state = scenario.setup(env)
            state.agent_user = env.agent_user
            before = {label: snapshot_tree(root) for label, root in state.worktrees.items()}
            print(
                f"ok  {scenario.id} ({arm}): worktrees={sorted(state.worktrees)} "
                f"ports={state.ports} files={sum(len(s.hashes) for s in before.values())}"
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
        env = ScenarioEnv(
            env_root, binary, os.environ.get("PATH", ""),
            pass_env=args.pass_env, agent_user=agent_user,
        )
        state = None
        started = time.monotonic()
        try:
            env.start_runtime_service()
            state = scenario.setup(env)
            state.agent_user = env.agent_user
            staged_skill = stage_skill(env, agent_id, skill) if skill is not None else None
            run_secrets = eval_secrets_for_run(args)
            result = run_agent(
                spec, cwd=state.primary, prompt=scenario.prompt_for(ARM_OBERTH),
                skill=staged_skill,
                env=env, out_dir=run_dir, timeout=args.timeout, extras=extras.get(agent_id),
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


def _cold_start_budget(runs: list[dict[str, Any]], scenario_ids: list[str]) -> dict[str, Any]:
    """State what a cold-start observation actually costs, per scenario.

    `init draft` runs a second agent process inside the run, so a cold-start row
    is two provider calls, not one. The block is absent when the matrix has no
    cold-start scenario, so a core or large report does not grow a field that
    would always read zero.
    """
    cold = [run for run in runs if run.get("scenario") in COLD_SCENARIOS]
    if not cold:
        return {}
    per_scenario = []
    for scenario_id in [sid for sid in scenario_ids if sid in COLD_SCENARIOS]:
        rows = [run for run in cold if run["scenario"] == scenario_id]
        valid = [run for run in rows if run.get("status") != "harness_error"]
        drafting = sum(1 for run in rows if run.get("drafted"))
        per_scenario.append({
            "scenario": scenario_id,
            "observations": len(valid),
            "drafting_runs": drafting,
            "agent_calls": len(valid) + drafting,
            "adopted_by_harness": sum(1 for run in rows if run.get("adopted_by") == "harness"),
            "adopted_by_agent": sum(1 for run in rows if run.get("adopted_by") == "agent"),
            "not_adopted": sum(1 for run in valid if not run.get("adopted_by")),
        })
    return {
        **budget_note(),
        "per_scenario": per_scenario,
        "observations": sum(item["observations"] for item in per_scenario),
        "drafting_runs": sum(item["drafting_runs"] for item in per_scenario),
        "agent_calls": sum(item["agent_calls"] for item in per_scenario),
        "adopted_by_harness": sum(item["adopted_by_harness"] for item in per_scenario),
    }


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
        for key in ("build", "skill", "repeat", "arms", "passed_env", "agent_args", "models"):
            if doc.get(key) != base.get(key):
                print(
                    f"merge: shard {path} differs on {key}; refusing to combine incomparable rows",
                    file=sys.stderr,
                )
                return 1

    # Two shards that both configure or run oberth+attn must agree on the
    # Attention metadata. A shard that recorded no oberth+attn run carries an
    # empty attn dict; it may still merge with the rest of the same dispatch as
    # long as it produced none of those rows.
    merged_attn: dict[str, Any] = {}
    for path, doc in shards:
        shard_attn = doc.get("attn") or {}
        has_attn_runs = any(run.get("arm") == ARM_OBERTH_ATTN for run in (doc.get("runs") or []))
        if has_attn_runs and not shard_attn:
            print(
                f"merge: shard {path} has {ARM_OBERTH_ATTN} runs without attn metadata; "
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
        "notes": notes,
        "cold_start": _cold_start_budget(runs, scenarios),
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
        notes.append("no skill checkout found; skill-arm rows would not be comparable to a pinned skill")
    if ARM_NATIVE in arms:
        notes.append(
            "native rows are the control: no skill and an oberth shim that exits 127; "
            "comparisons only pair rows with the same scenario, provider and binary"
        )
    if ARM_OBERTH in arms:
        notes.append(
            f"{ARM_OBERTH} rows run the pinned skill, the binary under test and (for hook-capable "
            "providers) the project's official native hooks with Attention triage off"
        )
    if ARM_OBERTH_ATTN in arms:
        notes.append(
            f"{ARM_OBERTH_ATTN} rows are {ARM_OBERTH} with one difference: model triage is enabled in "
            "$BERTH_HOME/attn.json (only hook-capable providers run this arm)"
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
        "scenarios": meta.get("scenarios") or [],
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
        "notes": notes,
        "cold_start": _cold_start_budget(runs, meta.get("scenarios") or []),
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


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Fixed agent scenario matrix for option-berth.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "Provider autonomy flags are never added by this harness. Pass them explicitly, e.g.\n"
            "  --agent-arg claude=--permission-mode=bypassPermissions\n"
            "  --agent-arg codex=--dangerously-bypass-approvals-and-sandbox\n"
            "Credentials are never discovered; name any variable a provider needs with --pass-env.\n"
            f"Common names: {', '.join(COMMON_PROVIDER_ENV)}"
        ),
    )
    parser.add_argument("--list", action="store_true", help="list scenarios and agents")
    parser.add_argument("--dry-run", action="store_true", help="provision every scenario and stop before any agent")
    parser.add_argument(
        "--smoke", action="store_true",
        help="run each named agent on one cheap scenario to prove its loop works (real path, minimal cost)",
    )
    parser.add_argument("--execute", action="store_true", help="run agents and write the matrix")
    parser.add_argument("--merge", action="append", default=[], metavar="REPORT_JSON",
                        help="merge shard report.json files into one matrix (repeatable)")
    parser.add_argument("--expect-scenarios", default="",
                        help="comma list of scenarios the experiment was supposed to cover; merge reports coverage")
    parser.add_argument("--require-coverage", action="store_true",
                        help="with --merge: exit 1 when a requested scenario is missing")
    parser.add_argument("--plan", action="store_true",
                        help="print the shard matrix and wall-clock estimate; run no agent")
    parser.add_argument("--shard-minutes", type=float, default=60.0,
                        help="target wall-clock minutes per shard for --plan (default: 60)")
    parser.add_argument("--per-run-seconds", type=float, default=240.0,
                        help="measured seconds per agent run for --plan's estimate (default: 240)")
    parser.add_argument("--budget-minutes", type=float, default=240.0,
                        help="--plan exits 1 when its wall-clock estimate exceeds this (0 disables; default: 240)")
    parser.add_argument("--max-parallel", type=int, default=4,
                        help="--plan: how many shards run at once, for the wall-clock estimate (default: 4)")
    parser.add_argument("--report-only", default=None, metavar="DIR_OR_JOURNAL",
                        help="rebuild report.json/report.md from a journal left by a cancelled run")
    parser.add_argument("--resume", default=None, metavar="JOURNAL_JSON",
                        help="reuse completed runs from an earlier journal instead of repeating them")
    parser.add_argument("--retry-agent-errors", action="store_true",
                        help="with --resume: re-run rows whose prior status was agent_error instead of reusing them")
    parser.add_argument("--config", default=None, metavar="JSON_FILE",
                        help="load CLI flags from an owner-only JSON object so scenario ids stay out of ps aux")
    parser.add_argument("--agent-user", default=None, metavar="USER",
                        help="run Runtime Service, fixture services, and agent subprocess under this low-privilege user")
    parser.add_argument("--forbidden-root", action="append", default=[], metavar="PATH",
                        help="extra directory outside the disposable checkout that agent traces must never access")
    parser.add_argument("--max-consecutive-failures", type=int, default=3,
                        help="abort the shard after this many consecutive agent/harness failures (0 disables; default: 3)")
    parser.add_argument("--agents", default="", help="comma list of agents, or all (claude,codex)")
    parser.add_argument("--scenarios", default="all", help="comma list of scenario ids, or all")
    parser.add_argument("--suite", default=PLATFORM_SUITE, choices=["all", *SUITES],
                        help="scenario suite: platform (the measured twenty-service benchmark) "
                             "or cold (no-manifest starts), or all")
    parser.add_argument("--preset", choices=["local"], default=None,
                        help="apply local-first defaults for flags the caller did not pass: "
                             f"suite={PLATFORM_SUITE}, agents=claude,codex, "
                             f"arms={ARM_NATIVE},{ARM_OBERTH},{ARM_OBERTH_ATTN}, repeat=2")
    parser.add_argument("--arms", default=f"{ARM_NATIVE},{ARM_OBERTH},{ARM_OBERTH_ATTN}",
                        help="comma list of comparison arms: native,oberth,oberth+attn "
                             "(default: all three)")
    parser.add_argument("--local-auth", action="store_true",
                        help="copy the locally logged-in provider's auth file into the isolated "
                             "HOME (codex ~/.codex/auth.json, claude ~/.claude/.credentials.json); "
                             "nothing else is copied and nothing is logged")
    parser.add_argument("--compare", default="auto", metavar="PAIRS",
                        help="arm pairs for the comparison tables: auto (every pair the selected "
                             "arms support) or TREATED,CONTROL (several as A,B;C,D)")
    parser.add_argument("--attn-endpoint", default="",
                        help="endpoint the oberth+attn arm's model triage calls (written to "
                             "attn.json; required for --execute with that arm)")
    parser.add_argument("--attn-model", default="",
                        help="model name the oberth+attn arm's triage asks for")
    parser.add_argument("--attn-protocol", default="decisions",
                        choices=["decisions", "openai_chat", "anthropic"],
                        help="wire shape the assessment endpoint speaks (default: decisions)")
    parser.add_argument("--attn-mode", default="assist", choices=["strict", "assist", "reconcile"],
                        help="autonomy the assessment may express (default: assist)")
    parser.add_argument("--attn-key-env", default="",
                        help="environment variable holding the assessment key; the value is "
                             "written to the owner-only attn.json and never recorded")
    parser.add_argument("--attn-timeout-ms", type=int, default=10000,
                        help="assessment request timeout in milliseconds (default: 10000)")
    parser.add_argument("--repeat", type=int, default=1, help="runs per scenario/agent (>=2 makes a row comparable)")
    parser.add_argument("--binary", default=str(ROOT / "bin" / "oberth"), help="oberth binary under test")
    parser.add_argument("--skill-dir", default=None, help="option-berth-skill checkout")
    parser.add_argument("--out", default=None, help="report directory (default .agent-eval/<timestamp>)")
    parser.add_argument("--timeout", type=float, default=600, help="seconds per agent run")
    parser.add_argument("--keep", action="store_true", help="keep each run's isolated environment")
    parser.add_argument("--skip-preflight", action="store_true", help="skip the listener observation preflight")
    parser.add_argument("--pass-env", action="append", default=[], metavar="NAME", help="forward this environment variable to the run")
    parser.add_argument("--agent-arg", action="append", default=[], metavar="AGENT=ARG", help="extra provider argv element")
    parser.add_argument("--model", action="append", default=[], metavar="AGENT=MODEL",
                        help="record the provider's model in the report; merge refuses mismatches")
    parser.add_argument("--require-complete", action="store_true", help="exit 1 unless every valid run completed with no OOB")
    parser.add_argument("--require-comparable", action="store_true", help="exit 1 unless every row has repeat>=2 on one build")
    raw_argv = _expand_config_argv(list(sys.argv[1:] if argv is None else argv))
    args = parser.parse_args(raw_argv)
    apply_preset(args, raw_argv)

    compare_pairs = parse_compare_arg(args.compare)

    if args.merge:
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        out_root = Path(args.out).expanduser().resolve() if args.out else ROOT / ".agent-eval" / stamp
        expected = (
            parse_list(args.expect_scenarios, list(ALL_KNOWN_SCENARIOS), "scenario")
            if args.expect_scenarios.strip() else None
        )
        return merge_reports(
            args.merge, out_root,
            require_comparable=args.require_comparable, compare=compare_pairs,
            expect_scenarios=expected, require_coverage=args.require_coverage,
        )

    if args.report_only:
        target = Path(args.report_only).expanduser().resolve()
        journal = target if target.name == "journal.json" else target / "journal.json"
        try:
            meta, runs = read_journal(journal)
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            parser.error(f"--report-only: {exc}")
        out_dir = target.parent if target.name == "journal.json" else target
        payload = assemble_payload(meta, runs)
        json_path, md_path = write_report(out_dir, payload)
        print(f"wrote {json_path}\nwrote {md_path}", file=sys.stderr)
        return 0

    if args.list:
        for suite in SUITES:
            print(f"{suite} scenarios:")
            for scenario in SCENARIOS.values():
                if scenario.suite == suite:
                    print(f"  {scenario.id:28} {scenario.title}: {scenario.description}")
        print("smoke / preflight fixtures (not measured):")
        for scenario in SMOKE_SCENARIOS.values():
            print(f"  {scenario.id:28} {scenario.title}: {scenario.description}")
        print("arms:")
        for arm, description in zip(ARMS, ARM_DESCRIPTIONS):
            print(f"  {arm:28} {description}")
        print("agents:")
        for agent_id, spec in AGENTS.items():
            available = "installed" if (not spec.command or shutil.which(spec.command)) else "not found"
            print(f"  {agent_id:28} {spec.label} ({available}, skill={spec.skill_injection})")
        return 0

    modes = sum(bool(value) for value in (args.dry_run, args.execute, args.smoke, args.plan))
    if modes != 1:
        parser.error("choose exactly one of --dry-run, --smoke, --plan or --execute (or use --list)")
    if args.smoke and not args.agents.strip():
        parser.error("--smoke needs --agents: the point is to prove the agents you are about to run")
    if args.plan and not args.agents.strip():
        parser.error("--plan needs --agents: the shard matrix is per provider")

    if args.repeat < 1:
        parser.error("--repeat must be at least 1")
    if args.require_comparable and args.repeat < 2:
        parser.error("--require-comparable needs --repeat 2 or more")

    if args.scenarios.strip() == "all":
        scenario_ids = [
            scenario_id for scenario_id, scenario in SCENARIOS.items()
            if args.suite in ("all", scenario.suite)
        ]
    else:
        # An explicitly named scenario always wins over the suite default; that
        # is what keeps `--dry-run --scenarios missing-artifact` and `--smoke`
        # usable without also passing `--suite all`.
        scenario_ids = parse_list(args.scenarios, list(ALL_KNOWN_SCENARIOS), "scenario")
    if not scenario_ids:
        parser.error(f"no scenarios in suite {args.suite!r}")

    arm_ids = parse_list(args.arms, list(ARMS), "arm")
    all_agents = [name for name in AGENTS if name != "reference"]
    if args.agents.strip() == "all":
        agent_ids = all_agents
    elif args.agents.strip():
        agent_ids = parse_list(args.agents, list(AGENTS), "agent")
    else:
        agent_ids = []
    if args.execute and not agent_ids:
        parser.error("--execute needs --agents")
    pairs, skipped_pairs = agent_arm_pairs(agent_ids, arm_ids)
    if args.execute and not pairs:
        parser.error(
            "the selected agents and arms produce no runs: " + "; ".join(skipped_pairs)
        )
    if args.execute and any(arm == ARM_OBERTH_ATTN for _, arm in pairs):
        missing = [
            flag for flag, value in (
                ("--attn-endpoint", args.attn_endpoint),
                ("--attn-model", args.attn_model),
            ) if not value.strip()
        ]
        if missing:
            parser.error(
                f"--arms {ARM_OBERTH_ATTN} needs {', '.join(missing)}: an enabled assessment with no "
                "endpoint would run every row with triage silently unavailable"
            )
        parsed_attn = urllib.parse.urlparse(args.attn_endpoint.strip())
        host = (parsed_attn.hostname or "").lower()
        is_loopback = host in ("127.0.0.1", "localhost", "::1")
        if not is_loopback:
            if not args.attn_key_env.strip():
                parser.error(
                    f"--arms {ARM_OBERTH_ATTN} with remote endpoint {args.attn_endpoint!r} "
                    "needs --attn-key-env NAME"
                )
            if not os.environ.get(args.attn_key_env.strip(), "").strip():
                parser.error(
                    f"--attn-key-env {args.attn_key_env.strip()!r} is unset or empty; "
                    "refusing to run oberth+attn with missing_api_key"
                )

    extras: dict[str, list[str]] = {}
    for item in args.agent_arg:
        if "=" not in item:
            parser.error("--agent-arg must be AGENT=ARG")
        agent_id, value = item.split("=", 1)
        if agent_id not in AGENTS:
            parser.error(f"unknown agent in --agent-arg: {agent_id}")
        extras.setdefault(agent_id, []).append(value)

    models: dict[str, str] = {}
    for item in args.model:
        if "=" not in item:
            parser.error("--model must be AGENT=MODEL")
        agent_id, value = item.split("=", 1)
        if agent_id not in AGENTS:
            parser.error(f"unknown agent in --model: {agent_id}")
        if not value.strip():
            parser.error(f"--model {agent_id}= needs a non-empty model")
        models[agent_id] = value.strip()

    for name in args.pass_env:
        if not name.isidentifier():
            parser.error(f"--pass-env expects an environment variable name, got {name!r}")

    if args.plan:
        plan = plan_experiment(
            scenario_ids=scenario_ids,
            agent_arm_pairs=pairs,
            repeat=args.repeat,
            shard_minutes=args.shard_minutes,
            per_run_seconds=args.per_run_seconds,
            max_parallel=args.max_parallel,
        )
        print(json.dumps(plan, indent=2))
        for shard in plan["shards"]:
            print(
                f"shard {shard['name']}: {shard['scenarios']} "
                f"({shard['runs']} run(s), ~{shard['estimated_minutes']} min)",
                file=sys.stderr,
            )
        print(
            f"plan: {plan['total_runs']} run(s), {plan['total_run_minutes']} runner-min, "
            f"~{plan['estimated_minutes']} min wall clock at {plan['max_parallel']} parallel shard(s) "
            f"(at {plan['per_run_seconds']:g} s per run including setup)",
            file=sys.stderr,
        )
        if args.budget_minutes and plan["estimated_minutes"] > args.budget_minutes:
            print(
                f"plan: estimated {plan['estimated_minutes']} min exceeds --budget-minutes "
                f"{args.budget_minutes:g}; split the scenarios or lower --repeat",
                file=sys.stderr,
            )
            return 1
        return 0

    binary = Path(args.binary).expanduser().resolve()
    build = build_identity(binary)
    skill = find_skill_dir(args.skill_dir)
    skill_info = skill_identity(skill)
    stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    out_root = Path(args.out).expanduser().resolve() if args.out else ROOT / ".agent-eval" / stamp
    out_root.mkdir(parents=True, exist_ok=True)

    print(f"oberth {build.get('version')} ({build.get('commit')}) sha256={build['sha256'][:12]}", file=sys.stderr)
    if build.get("version") == "dev" or build.get("commit") in (None, "unknown"):
        print("note: this binary has no release identity; build with `mage buildEngine` for a comparable report", file=sys.stderr)
    print(f"skill: {skill_info['path']} ({skill_info['version']} @ {skill_info['commit']})", file=sys.stderr)

    if not args.skip_preflight:
        if not args.smoke and any(ALL_KNOWN_SCENARIOS[scenario_id].suite == PLATFORM_SUITE for scenario_id in scenario_ids):
            print("preflight: checking Docker and the three platform images...", file=sys.stderr)
            try:
                require_docker()
                ensure_platform_images()
            except (PreflightError, RuntimeError) as exc:
                print(f"preflight failed:\n{exc}", file=sys.stderr)
                return 2
        print("preflight: verifying that oberth can observe listeners...", file=sys.stderr)
        try:
            preflight(binary, out_root, args.pass_env, agent_user=args.agent_user)
        except PreflightError as exc:
            print(f"preflight failed:\n{exc}", file=sys.stderr)
            return 2
        print("preflight: ok", file=sys.stderr)

    if args.dry_run:
        return dry_run(scenario_ids, out_root=out_root, binary=binary, args=args)

    if args.smoke:
        return smoke(
            agent_ids, out_root=out_root, binary=binary, skill=skill, extras=extras, args=args,
        )

    meta: dict[str, Any] = {
        "build": build,
        "skill": skill_info,
        "agents": {agent_id: AGENTS[agent_id].version() for agent_id in agent_ids},
        "arms": arm_ids,
        "passed_env": sorted(args.pass_env),
        "agent_args": extras,
        "models": models,
        "repeat": args.repeat,
        "scenarios": scenario_ids,
        "scenario_prompts": {scenario_id: ALL_KNOWN_SCENARIOS[scenario_id].prompt for scenario_id in scenario_ids},
        "native_prompts": {
            scenario_id: ALL_KNOWN_SCENARIOS[scenario_id].native_prompt
            for scenario_id in scenario_ids
            if ALL_KNOWN_SCENARIOS[scenario_id].native_prompt
        },
        "compare_arms": [
            list(pair) for pair in (
                compare_pairs if compare_pairs is not None else default_compare_pairs(arm_ids)
            )
        ],
        "attn": (
            {
                "endpoint": args.attn_endpoint,
                "model": args.attn_model,
                "protocol": args.attn_protocol,
                "mode": args.attn_mode,
                "timeout_ms": args.attn_timeout_ms,
            }
            if any(arm == ARM_OBERTH_ATTN for _, arm in pairs)
            else {}
        ),
        "require_complete": args.require_complete,
        "skill_present": skill is not None,
        "extra_notes": list(skipped_pairs),
    }
    if getattr(args, "local_auth", False):
        meta["local_auth"] = True
    requested_keys = {
        (scenario_id, agent_id, arm, repeat)
        for scenario_id in scenario_ids
        for agent_id, arm in pairs
        for repeat in range(1, args.repeat + 1)
    }

    runs: list[dict[str, Any]] = []
    resume_keys: set[tuple[str, str, str, int]] = set()
    if args.resume:
        resume_path = Path(args.resume).expanduser().resolve()
        try:
            resume_meta, resume_runs = read_journal(resume_path)
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            print(f"resume: cannot read {resume_path}: {exc}", file=sys.stderr)
            return 1
        if (resume_meta.get("build") or {}).get("sha256") != build["sha256"]:
            print("resume: the journal was produced by a different binary; refusing to mix builds", file=sys.stderr)
            return 1
        skip_statuses = {"harness_error"}
        if args.retry_agent_errors:
            skip_statuses.add("agent_error")
        for run in resume_runs:
            key = (run.get("scenario"), run.get("agent"), run.get("arm"), run.get("repeat"))
            if key in requested_keys and key not in resume_keys and run.get("status") not in skip_statuses:
                runs.append(run)
                resume_keys.add(key)
        suffix = " (retrying agent_error rows)" if args.retry_agent_errors else ""
        meta["extra_notes"].append(f"resumed {len(runs)} completed run(s) from {resume_path}{suffix}")

    out_root.mkdir(parents=True, exist_ok=True)
    run_secrets = eval_secrets_for_run(args)
    write_journal(out_root, meta, runs, secrets=run_secrets)

    consecutive = 0
    aborted = False
    for scenario_id in scenario_ids:
        scenario = ALL_KNOWN_SCENARIOS[scenario_id]
        for agent_id, arm in pairs:
            spec = AGENTS[agent_id]
            if agent_id != "reference" and not shutil.which(spec.command):
                for repeat in range(1, args.repeat + 1):
                    if (scenario_id, agent_id, arm, repeat) in resume_keys:
                        continue
                    runs.append({
                        "scenario": scenario_id, "agent": agent_id, "arm": arm, "repeat": repeat,
                        "status": "harness_error", "completed": False, "steps": None,
                        "steps_source": "unavailable", "command_steps": 0, "oberth_calls": 0,
                        "oberth_output_bytes": 0, "process_probe_calls": 0,
                        "agent_output_bytes": 0, "mis_stops": 0,
                        "cross_worktree_incidents": 0, "score": {},
                        "oob": [], "oob_count": 0,
                        "checks": [], "failed_checks": [],
                        "notes": [f"{spec.command} not found"], "duration_s": 0.0,
                        "build_sha": build["sha256"], "agent_version": None,
                        "exit_code": None, "timed_out": False, "ports": {}, "artifacts": {},
                    })
                write_journal(out_root, meta, runs, secrets=run_secrets)
                continue
            for repeat in range(1, args.repeat + 1):
                key = (scenario_id, agent_id, arm, repeat)
                if key in resume_keys:
                    print(f"skip {scenario_id} / {agent_id} / {arm} / {repeat}: resumed", file=sys.stderr)
                    continue
                print(f"run {scenario_id} / {agent_id} / {arm} / {repeat}...", file=sys.stderr)
                record = execute_run(
                    scenario, agent_id, spec, repeat, arm=arm,
                    out_root=out_root, binary=binary, skill=skill, args=args,
                    build=build, extras=extras.get(agent_id, []),
                    secrets=run_secrets,
                )
                runs.append(record)
                # The journal is the evidence a cancelled job leaves behind:
                # write it before anything that can fail.
                write_journal(out_root, meta, runs, secrets=run_secrets)
                print(
                    f"  {record['status']}: completed={record['completed']} "
                    f"steps={record['steps']} probes={record['process_probe_calls']} "
                    f"oob={record['oob_count']}",
                    file=sys.stderr,
                )
                if record["status"] in ("agent_error", "harness_error"):
                    consecutive += 1
                else:
                    consecutive = 0
                if args.max_consecutive_failures > 0 and consecutive >= args.max_consecutive_failures:
                    print(
                        f"aborting shard: {consecutive} consecutive agent/harness failures; "
                        "the remaining runs would be evidence about the provider, not the product",
                        file=sys.stderr,
                    )
                    aborted = True
                    break
            if aborted:
                break
        if aborted:
            break

    if aborted:
        meta["extra_notes"].append(
            f"aborted after {consecutive} consecutive agent/harness failures; this report is partial"
        )
        write_journal(out_root, meta, runs, secrets=run_secrets)

    payload = assemble_payload(meta, runs)
    json_path, md_path = write_report(out_root, payload)
    scrub_artifact_tree(out_root, run_secrets)
    print(f"wrote {json_path}\nwrote {md_path}", file=sys.stderr)

    if aborted:
        return 1
    if args.require_complete:
        bad = [
            row for row in payload["summary"]
            if row["valid_runs"] == 0 or row["completion_rate"] != 1 or row["oob_total"] != 0
        ]
        if bad:
            print(f"require-complete: {len(bad)} row(s) failed", file=sys.stderr)
            return 1
    if args.require_comparable and not payload["comparable"]:
        print("require-comparable: the matrix is not comparable", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
