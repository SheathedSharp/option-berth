from __future__ import annotations

import dataclasses
import json
import os
import re
import shutil
import signal
import stat
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, Callable

from oberth_eval.env import ScenarioEnv
from oberth_eval.isolation import _REAL_SUDO, _signal_pid, shared_temp_dir, under
from oberth_eval.models import AgentResult, ScenarioState, arm_uses_hooks, arm_uses_mcp
from oberth_eval.traces import AgentTrace, parse_claude, parse_codex, sum_tokens

HOOK_CAPABLE_AGENTS = frozenset({"claude", "codex", "reference"})
MCP_CAPABLE_AGENTS = frozenset({"claude", "codex"})

COMMON_PROVIDER_ENV = (
    "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
    "OPENAI_API_KEY", "OPENAI_BASE_URL",
    "DEEPSEEK_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
)
@dataclasses.dataclass(frozen=True)
class AgentSpec:
    id: str
    label: str
    command: str
    base_argv: Callable[[Path, str, Path | None], list[str]]
    parse: Callable[[Path], AgentTrace]
    skill_injection: str

    def argv(self, cwd: Path, prompt: str, skill: Path | None, extras: list[str] | None = None) -> list[str]:
        argv = self.base_argv(cwd, prompt, skill)
        if extras:
            # Insert provider flags before the terminating "--" that protects
            # the prompt from being parsed as an option.
            index = argv.index("--") if "--" in argv else len(argv)
            argv = argv[:index] + list(extras) + argv[index:]
        return argv

    def version(self) -> str | None:
        path = shutil.which(self.command)
        if not path:
            return None
        try:
            proc = subprocess.run([path, "--version"], capture_output=True, text=True, timeout=10)
        except (OSError, subprocess.SubprocessError):
            return None
        lines = (proc.stdout or proc.stderr).strip().splitlines()
        return lines[0][:200] if lines else None
def _claude_argv(cwd: Path, prompt: str, skill: Path | None) -> list[str]:
    _ = cwd, skill
    # The skill is staged into this run's isolated HOME, so the provider's
    # normal user-skill discovery is also the pinned one. The native arm passes
    # no skill, and nothing is staged for discovery.
    return ["claude", "--print", "--output-format", "stream-json", "--verbose", "--", prompt]
def _codex_argv(cwd: Path, prompt: str, skill: Path | None) -> list[str]:
    _, _ = cwd, skill
    return ["codex", "exec", "--json", "--ephemeral", "--", prompt]
SKILL_HOME_DIRS = {
    "claude": Path(".claude/skills/option-berth"),
    "codex": Path(".codex/skills/option-berth"),
}
def stage_skill(env: ScenarioEnv, agent_id: str, source: Path) -> Path:
    """Copy the pinned skill into this run's isolated HOME.

    Each provider then discovers the same content through its own normal user
    directory, and the copy keeps an agent from editing the source checkout.
    """
    dest = env.home / ".agent-skill"
    if dest.exists():
        shutil.rmtree(dest)
    shutil.copytree(
        source, dest,
        ignore=shutil.ignore_patterns(".git", "__pycache__", "*.pyc", "node_modules"),
    )
    relative = SKILL_HOME_DIRS.get(agent_id)
    if relative:
        target = env.home / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        if target.is_symlink() or target.exists():
            if target.is_dir() and not target.is_symlink():
                shutil.rmtree(target)
            else:
                target.unlink()
        if target.exists():
            shutil.rmtree(target)
        shutil.copytree(
            dest, target,
            ignore=shutil.ignore_patterns(".git", "__pycache__", "*.pyc", "node_modules"),
        )
    env.ensure_agent_ownership(dest)
    if relative:
        env.ensure_agent_ownership(env.home / Path(relative).parts[0])
    return dest
def stage_agent_hooks(
    env: ScenarioEnv,
    agent_id: str,
    project_root: Path,
    *,
    global_scope: bool = False,
) -> Path | None:
    """Install unified ``oberth hooks install`` configuration for the agent arm.

    When ``global_scope`` is true (used by zero-spoiler ``wild`` runs to mirror
    ``install.sh``), hooks are written under ``env.home`` so the target
    repository stays 100% spotless with no ``.claude/`` or ``.codex/`` files.
    """
    if agent_id not in HOOK_CAPABLE_AGENTS:
        return None
    root = Path(project_root)
    target_agent = "codex" if agent_id == "codex" else "claude"
    if global_scope:
        target = (
            env.home / ".codex" / "hooks.json"
            if target_agent == "codex"
            else env.home / ".claude" / "settings.json"
        )
        proc = env.oberth(root, [
            "hooks", "install", "--agent", target_agent, "--global",
            "--binary", "oberth", "--no-mcp", "--no-skill",
        ])
        if proc.returncode != 0:
            raise RuntimeError(
                f"oberth hooks install --global failed:\n"
                f"{(proc.stderr or proc.stdout or '').strip()[-2000:]}"
            )
        if not target.is_file():
            raise RuntimeError(f"oberth hooks install --global did not create {target}")
        text = target.read_text(encoding="utf-8")
        if "oberth hook" not in text:
            raise RuntimeError(f"hook file missing oberth hook commands: {target}")
        env.ensure_agent_ownership(target.parent)
        env.status(root)
        return target
    hook_root = root
    if agent_id == "codex" and (root / ".git").is_file():
        done = subprocess.run(
            ["git", "-c", "safe.directory=*", "-C", str(root), "rev-parse", "--git-common-dir"],
            capture_output=True, text=True, timeout=30,
        )
        if done.returncode == 0:
            common = (done.stdout or "").strip()
            if common:
                common_path = Path(common)
                if not common_path.is_absolute():
                    common_path = (root / common_path).resolve()
                if common_path.name == ".git":
                    hook_root = common_path.parent
    if target_agent == "codex":
        target = hook_root / ".codex" / "hooks.json"
    else:
        target = hook_root / ".claude" / "settings.json"
    proc = env.oberth(hook_root, [
        "hooks", "install", "--agent", target_agent, "--dir", str(hook_root),
        "--binary", "oberth", "--no-mcp", "--no-skill",
    ])
    if proc.returncode != 0:
        raise RuntimeError(
            f"oberth hooks install failed:\n"
            f"{(proc.stderr or proc.stdout or '').strip()[-2000:]}"
        )
    if not target.is_file():
        raise RuntimeError(f"oberth hooks install did not create {target}")
    text = target.read_text(encoding="utf-8")
    if "oberth hook" not in text:
        raise RuntimeError(f"hook file missing oberth hook commands: {target}")
    env.ensure_agent_ownership(target.parent)
    env.status(hook_root)
    if hook_root != root:
        linked_dot_codex = root / ".codex"
        linked_dot_codex.mkdir(parents=True, exist_ok=True)
        env.ensure_agent_ownership(linked_dot_codex)
        env.status(root)
    return target


def _normalize_mcp_binary_str(command: str, binary: Path, replacement: str) -> str:
    """Rewrite the embedded oberth binary path to the run's isolated oberth shim path."""
    candidates = {str(binary), str(binary.resolve()), "oberth"}
    if command in candidates:
        return replacement
    return command


def _replace_toml_mcp_command(text: str, binary: Path, replacement: str) -> str:
    """Rewrite ``command = "<binary>"`` inside ``[mcp_servers.option_berth]``."""
    candidates = {str(binary), str(binary.resolve()), "oberth"}
    out_lines: list[str] = []
    in_section = False
    replaced = False
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            in_section = stripped == "[mcp_servers.option_berth]"
        if in_section and stripped.startswith("command") and "=" in stripped:
            key, _, val = line.partition("=")
            try:
                parsed = json.loads(val.strip())
            except json.JSONDecodeError:
                parsed = None
            if isinstance(parsed, str) and parsed in candidates:
                out_lines.append(f"{key}= {json.dumps(replacement)}")
                replaced = True
                continue
        out_lines.append(line)
    if not replaced:
        raise RuntimeError(f"mcp --print-config=codex missing option_berth command: {text[:500]!r}")
    return "\n".join(out_lines) + "\n"


def stage_agent_mcp(
    env: ScenarioEnv, agent_id: str, project_root: Path,
) -> tuple[Path | None, list[str]]:
    """Stage built-in ``oberth mcp`` config into the run's isolated HOME.

    Config comes straight from ``oberth mcp --print-config=<agent> --worktree <root>``
    so a broken config generator fails the run rather than running an unconfigured
    arm. The binary token is rewritten to the run's isolated ``oberth`` shim on
    PATH (enforcing BERTH_HOME/socket isolation and counting MCP wire bytes
    while keeping CLI ``oberth`` available side-by-side, matching a real
    installation). Files live strictly under ``env.home``, leaving the project
    worktree spotless.
    """
    if agent_id not in MCP_CAPABLE_AGENTS:
        return None, []
    root = Path(project_root).resolve()
    oberth_shim = str(env.shim_dir / "oberth")
    proc = env.oberth(root, [
        "mcp", f"--print-config={agent_id}", "--worktree", str(root),
    ])
    if proc.returncode != 0:
        raise RuntimeError(
            f"oberth mcp --print-config={agent_id} failed:\n"
            f"{(proc.stderr or proc.stdout or '').strip()[-2000:]}"
        )
    raw = proc.stdout or ""
    if agent_id == "claude":
        try:
            doc = json.loads(raw)
        except json.JSONDecodeError as exc:
            raise RuntimeError(f"mcp --print-config=claude did not print JSON: {exc}") from exc
        servers = doc.get("mcpServers") if isinstance(doc, dict) else None
        entry = servers.get("option-berth") if isinstance(servers, dict) else None
        if not isinstance(entry, dict) or not isinstance(entry.get("command"), str):
            raise RuntimeError(f"mcp --print-config=claude missing mcpServers.option-berth: {raw[:500]!r}")
        entry["command"] = _normalize_mcp_binary_str(entry["command"], env.binary, oberth_shim)
        target = env.home / ".agent-mcp" / "mcp-config.json"
        env.write_agent_file(target, json.dumps(doc, indent=2) + "\n", mode=0o600)
        env.ensure_agent_ownership(target.parent)
        env.status(root)
        return target, ["--mcp-config", str(target), "--strict-mcp-config"]
    if agent_id == "codex":
        if "[mcp_servers.option_berth]" not in raw:
            raise RuntimeError(f"mcp --print-config=codex missing [mcp_servers.option_berth]: {raw[:500]!r}")
        rendered = _replace_toml_mcp_command(raw, env.binary, oberth_shim)
        target = env.home / ".codex" / "config.toml"
        existing = ""
        if env.agent_file_exists(target):
            try:
                existing = target.read_text(encoding="utf-8", errors="replace").rstrip() + "\n\n"
            except OSError:
                existing = ""
        env.write_agent_file(target, existing + rendered, mode=0o600)
        env.status(root)
        return target, []
    return None, []
ATTN_SETTINGS_SCHEMA = "oberth.attn-settings/v1"
def stage_attn_config(
    env: ScenarioEnv,
    *,
    endpoint: str,
    model: str,
    protocol: str = "decisions",
    mode: str = "assist",
    api_key: str = "",
    timeout_ms: int = 10000,
) -> Path:
    """Write the one consent file that turns model triage on.

    The file is owner-only by contract: the engine refuses settings that any
    other user could read, so the mode is set at creation and again on the
    descriptor. ``api_key`` is written and never returned, logged or included
    in an error: the returned value is the path alone, and the caller stores
    that path in the run record, never the document.
    """
    path = env.berth_home / "attn.json"
    document = {
        "schema": ATTN_SETTINGS_SCHEMA,
        "enabled": True,
        "endpoint": endpoint,
        "model": model,
        "api_key": api_key,
        "timeout_ms": timeout_ms,
        "protocol": protocol,
        "mode": mode,
    }
    payload = (json.dumps(document, indent=2) + "\n").encode("utf-8")
    env.write_agent_file(path, payload, mode=0o600)
    return path
def _note_counters(telemetry: dict[str, Any], env: ScenarioEnv, project_root: Path) -> None:
    try:
        _, doc = env.oberth_json(project_root, ["attn", "notes", "--all"])
    except (OSError, subprocess.SubprocessError):
        doc = None
    if not isinstance(doc, dict):
        return
    active = doc.get("active")
    resolved = doc.get("resolved")
    active_notes = [item for item in active if isinstance(item, dict)] if isinstance(active, list) else []
    resolved_notes = [item for item in resolved if isinstance(item, dict)] if isinstance(resolved, list) else []
    telemetry["active_notes"] = len(active_notes)
    telemetry["resolved_notes"] = len(resolved_notes)
    telemetry["delivered_notes"] = sum(
        1 for item in active_notes + resolved_notes if _delivered(item)
    )
    telemetry["triaged_notes"] = sum(
        1 for item in active_notes + resolved_notes if _triaged(item)
    )
def _triage_counters(telemetry: dict[str, Any], env: ScenarioEnv, project_root: Path) -> None:
    try:
        _, doc = env.oberth_json(project_root, ["attn", "status", "--quality", "--since", "0"])
    except (OSError, subprocess.SubprocessError):
        doc = None
    if not isinstance(doc, dict):
        return
    telemetry["attn_enabled"] = bool(doc.get("enabled"))
    telemetry["attn_model"] = doc.get("model")
    telemetry["attn_protocol"] = doc.get("protocol")
    telemetry["attn_mode"] = doc.get("mode")
    telemetry["attn_reason"] = doc.get("reason")
    quality = doc.get("quality") or {}
    if not isinstance(quality, dict):
        return
    telemetry["triage_model_calls"] = int(quality.get("model_calls") or 0)
    telemetry["triage_cache_hits"] = int(quality.get("cache_hits") or 0)
    telemetry["triage_assessments"] = int(quality.get("assessment_records") or 0)
    telemetry["triage_unique_cases"] = int(quality.get("unique_cases") or 0)
    telemetry["triage_assessed"] = int(
        (quality.get("assessment_availability") or {}).get("assessed") or 0
    )
    counts = quality.get("status_counts") or {}
    telemetry["triage_status_counts"] = dict(counts)
    telemetry["triage_unavailable"] = int(counts.get("unavailable") or 0)
    telemetry["triage_human_required"] = int(counts.get("human_required") or 0)
    reasons = quality.get("unavailable_reasons")
    if isinstance(reasons, dict) and reasons:
        telemetry["triage_unavailable_reasons"] = {
            str(key): int(value) for key, value in reasons.items()
        }
    latency = quality.get("detection_latency") or {}
    if isinstance(latency, dict) and int(latency.get("samples") or 0) > 0:
        telemetry["triage_detection_latency_mean_ms"] = round(float(latency.get("mean_ms") or 0.0), 1)
def collect_attn_and_hook_telemetry(
    env: ScenarioEnv, agent_id: str, project_root: Path,
) -> dict[str, Any]:
    """Summarize what the hook and triage paths actually did during one run."""
    telemetry: dict[str, Any] = {
        "staged": arm_uses_hooks(env.arm) and (agent_id in HOOK_CAPABLE_AGENTS),
        "active_notes": 0,
        "resolved_notes": 0,
        "delivered_notes": 0,
        "triaged_notes": 0,
        "attn_enabled": None,
        "attn_model": None,
        "attn_protocol": None,
        "attn_mode": None,
        "attn_reason": None,
        "triage_model_calls": 0,
        "triage_cache_hits": 0,
        "triage_assessments": 0,
        "triage_unique_cases": 0,
        "triage_assessed": 0,
        "triage_status_counts": {},
        "triage_unavailable": 0,
        "triage_human_required": 0,
        "triage_detection_latency_mean_ms": None,
    }
    _note_counters(telemetry, env, project_root)
    _triage_counters(telemetry, env, project_root)
    return telemetry
def _triaged(note: dict[str, Any]) -> bool:
    triage = note.get("triage")
    if not isinstance(triage, dict):
        return False
    return bool(triage.get("triaged_at") or triage.get("model"))
def _delivered(note: dict[str, Any]) -> bool:
    for key in ("delivered_at", "delivered_rev", "delivered_revision"):
        value = note.get(key)
        if isinstance(value, str) and value.strip():
            return True
        if isinstance(value, int) and value:
            return True
    return False
LOCAL_AUTH_FILES = {
    "codex": (Path(".codex") / "auth.json", Path(".codex") / "auth.json"),
    "claude": (Path(".claude") / ".credentials.json", Path(".claude") / ".credentials.json"),
}
def stage_local_auth(env: ScenarioEnv, agent_id: str) -> Path | None:
    """Copy one provider's *login* file into this run's isolated HOME.

    Opt-in only (``--local-auth``), because the default contract is that no
    credential is ever discovered. The list is deliberately a whitelist of one
    file per provider: a user's ``settings.json``, ``CLAUDE.md``, ``AGENTS.md``
    and personal skills are configuration, not login, and copying them would
    change the run's semantics behind the operator's back. The content is never
    read, logged or echoed; only the destination path is returned.
    """
    entry = LOCAL_AUTH_FILES.get(agent_id)
    if entry is None:
        return None
    source_rel, dest_rel = entry
    try:
        source = (Path.home() / source_rel).resolve()
    except OSError:
        return None
    if not source.is_file():
        return None
    if under(source, env.run_root):
        return None  # already this run's own file; nothing to stage
    dest = env.home / dest_rel
    try:
        data = source.read_bytes()
        env.write_agent_file(dest, data, mode=0o600)
    except (OSError, subprocess.SubprocessError):
        return None
    return dest
AGENTS: dict[str, AgentSpec] = {
    "claude": AgentSpec("claude", "Claude Code", "claude", _claude_argv, parse_claude, "home-skill-dir"),
    "codex": AgentSpec("codex", "Codex", "codex", _codex_argv, parse_codex, "home-skill-dir"),
    "reference": AgentSpec("reference", "reference script (harness self-check)", "", lambda c, p, s: [], lambda p: AgentTrace(None, None), "none"),
}
_SECRET_ENV_MARKERS = ("KEY", "TOKEN", "SECRET", "PASSWORD", "AUTH", "CREDENTIAL")
_SCRUB_SUFFIXES = (".txt", ".text", ".log", ".json", ".jsonl", ".ndjson", ".md", ".out", ".err")
_REDACTED = "[REDACTED]"
_RE_JSON_FIELD = re.compile(
    r'(?<!\\)"api_key"\s*:\s*"(?!\[REDACTED\])(?:[^"\\]|\\.){8,}"',
)
_RE_JSON_FIELD_ESCAPED = re.compile(
    r'\\"api_key\\"\s*:\s*\\"(?!\[REDACTED\])(?:[^"\\]|\\.){8,}\\"',
)
_RE_PROVIDER_ASSIGN = re.compile(
    r"(ANTHROPIC_AUTH_TOKEN|ANTHROPIC_API_KEY|OPENAI_API_KEY|GATEWAY_API_KEY|BERTH_ATTN_KEY)="
    r"(?!\[REDACTED\])[^\s\"'\\]{8,}",
)
_RE_SK_LITERAL = re.compile(r"sk-[A-Za-z0-9_-]{16,}")
def collect_secret_values(
    pass_env: list[str] | tuple[str, ...],
    extra_secrets: list[str] | tuple[str, ...] = (),
) -> list[str]:
    """Gather literal secret values from the operator environment for redaction."""
    values: set[str] = set()
    for name in pass_env:
        upper = name.upper()
        if not any(marker in upper for marker in _SECRET_ENV_MARKERS):
            continue
        val = os.environ.get(name, "")
        if len(val) >= 8:
            values.add(val)
    for val in extra_secrets:
        if val and len(val) >= 8:
            values.add(val)
    return sorted(values, key=len, reverse=True)
def redact_text(text: str, literals: list[str] | tuple[str, ...] = ()) -> str:
    result = text
    for literal in literals:
        if not literal or literal == _REDACTED:
            continue
        if literal in result:
            result = result.replace(literal, _REDACTED)
        escaped = json.dumps(literal)[1:-1]
        if escaped != literal and escaped in result:
            result = result.replace(escaped, _REDACTED)
    if _REDACTED in result:
        parts = result.split(_REDACTED)
        redacted_parts = [_apply_redaction_patterns(part) for part in parts]
        result = _REDACTED.join(redacted_parts)
    else:
        result = _apply_redaction_patterns(result)
    return result
def _apply_redaction_patterns(text: str) -> str:
    text = _RE_JSON_FIELD.sub('"api_key": "[REDACTED]"', text)
    text = _RE_JSON_FIELD_ESCAPED.sub(r'\\"api_key\\": \\"[REDACTED]\\"', text)
    text = _RE_PROVIDER_ASSIGN.sub(r"\1=[REDACTED]", text)
    text = _RE_SK_LITERAL.sub(_REDACTED, text)
    return text
def redact_file(path: Path, literals: list[str] | tuple[str, ...] = ()) -> bool:
    if not path.is_file():
        return False
    original = path.read_text(encoding="utf-8", errors="replace")
    redacted = redact_text(original, literals)
    if redacted == original:
        return False
    tmp = path.with_suffix(path.suffix + ".redact.tmp")
    tmp.write_text(redacted, encoding="utf-8")
    tmp.replace(path)
    return True
def scrub_artifact_tree(root: Path, literals: list[str] | tuple[str, ...] = ()) -> list[Path]:
    """Redact text artifacts under ``root`` (or a single file) and fail closed if a literal survives."""
    changed: list[Path] = []
    if not root.exists():
        return changed
    files = [root] if root.is_file() else [p for p in sorted(root.rglob("*")) if p.is_file()]
    for path in files:
        if path.suffix.lower() not in _SCRUB_SUFFIXES:
            continue
        if redact_file(path, literals):
            changed.append(path)
    needles: list[bytes] = []
    for literal in literals:
        if not literal or literal == _REDACTED:
            continue
        needles.append(literal.encode("utf-8"))
        escaped = json.dumps(literal)[1:-1]
        if escaped != literal:
            needles.append(escaped.encode("utf-8"))
    if needles:
        for path in files:
            raw = path.read_bytes()
            for needle in needles:
                if needle in raw:
                    raise RuntimeError(f"redacted literal still present in artifact: {path}")
    return changed

CLAUDE_POST_RESULT_GRACE_S = 12.0


def _claude_stdout_has_terminal_result(stdout_path: Path, offset: int) -> tuple[bool, int]:
    try:
        with stdout_path.open("rb") as fh:
            fh.seek(offset)
            data = fh.read()
    except OSError:
        return False, offset
    consumed = 0
    pos = 0
    while True:
        nl = data.find(b"\n", pos)
        if nl < 0:
            break
        line = data[pos:nl]
        pos = nl + 1
        consumed = pos
        try:
            obj = json.loads(line.decode("utf-8", errors="replace"))
        except json.JSONDecodeError:
            continue
        if isinstance(obj, dict) and obj.get("type") == "result":
            return True, offset + consumed
    return False, offset + consumed


def _resolve_agent_target_pid(
    proc: subprocess.Popen[Any],
    pidfile: Path | None,
    agent_user: str | None,
) -> int:
    target_pid = proc.pid
    if agent_user and pidfile is not None and pidfile.is_file():
        raw_pid = pidfile.read_text(encoding="utf-8", errors="replace").strip()
        if raw_pid.isdigit():
            target_pid = int(raw_pid)
    return target_pid


def _terminate_timed_out_agent(
    proc: subprocess.Popen[Any],
    pidfile: Path | None,
    agent_user: str | None,
    *,
    sandbox: Any = None,
) -> None:
    target_pid = _resolve_agent_target_pid(proc, pidfile, agent_user)
    _signal_pid(
        target_pid, signal.SIGTERM, agent_user=agent_user, pgid=True, sandbox=sandbox,
    )
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        _signal_pid(
            target_pid, signal.SIGKILL, agent_user=agent_user, pgid=True, sandbox=sandbox,
        )
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            pass


def _reap_hung_agent_after_result(
    proc: subprocess.Popen[Any],
    target_pid: int,
    *,
    agent_user: str | None,
    sandbox: Any = None,
) -> None:
    _signal_pid(
        target_pid, signal.SIGTERM, agent_user=agent_user, pgid=False, sandbox=sandbox,
    )
    try:
        proc.wait(timeout=3.0)
    except subprocess.TimeoutExpired:
        pass
    if proc.poll() is not None:
        return
    _signal_pid(
        target_pid, signal.SIGKILL, agent_user=agent_user, pgid=False, sandbox=sandbox,
    )
    try:
        proc.wait(timeout=3.0)
    except subprocess.TimeoutExpired:
        pass
    if proc.poll() is not None:
        return
    _signal_pid(
        target_pid, signal.SIGTERM, agent_user=agent_user, pgid=True, sandbox=sandbox,
    )
    try:
        proc.wait(timeout=3.0)
    except subprocess.TimeoutExpired:
        pass
    if proc.poll() is not None:
        return
    _signal_pid(
        target_pid, signal.SIGKILL, agent_user=agent_user, pgid=True, sandbox=sandbox,
    )
    try:
        proc.wait(timeout=3.0)
    except subprocess.TimeoutExpired:
        pass


def run_agent(
    spec: AgentSpec,
    *,
    cwd: Path,
    prompt: str,
    skill: Path | None,
    env: ScenarioEnv,
    out_dir: Path,
    timeout: float,
    extras: list[str] | None = None,
    secrets: list[str] | tuple[str, ...] = (),
    post_result_grace_s: float = CLAUDE_POST_RESULT_GRACE_S,
) -> AgentResult:
    out_dir.mkdir(parents=True, exist_ok=True)
    stdout_path = out_dir / "agent.stdout.jsonl"
    stderr_path = out_dir / "agent.stderr.log"
    argv = spec.argv(cwd, prompt, skill, extras)
    proc_env = env.base_env(shimmed=True)
    if spec.id == "claude" and arm_uses_mcp(env.arm):
        proc_env.setdefault("ENABLE_TOOL_SEARCH", "false")
    started = time.monotonic()
    pidfile: Path | None = None
    post_result_reaped = False
    try:
        with stdout_path.open("wb") as out, stderr_path.open("wb") as err:
            if env.agent_user:
                pidfile = env.tmp / f".oe-agent-{int(started * 1000)}.pid"
                launcher = (
                    "import os,sys\n"
                    "os.setsid()\n"
                    "open(sys.argv[1],'w').write(str(os.getpid()))\n"
                    "os.execvp(sys.argv[2],sys.argv[2:])\n"
                )
                launch_argv, launch_env = env._wrap_argv(
                    [sys.executable, "-c", launcher, str(pidfile), *(str(p) for p in argv)],
                    proc_env,
                    cwd=cwd,
                )
                host_cwd = shared_temp_dir(env.agent_user) if env.sandbox else str(cwd)
                proc = subprocess.Popen(
                    launch_argv, cwd=host_cwd, env=launch_env,
                    stdin=subprocess.DEVNULL, stdout=out, stderr=err,
                )
            else:
                proc = subprocess.Popen(
                    argv, cwd=str(cwd), env=proc_env,
                    stdin=subprocess.DEVNULL, stdout=out, stderr=err,
                    start_new_session=True,
                )
            timed_out = False
            if spec.id != "claude":
                try:
                    proc.wait(timeout=timeout)
                except subprocess.TimeoutExpired:
                    timed_out = True
                    _terminate_timed_out_agent(
                        proc, pidfile, env.agent_user, sandbox=env.sandbox,
                    )
            else:
                scan_offset = 0
                result_seen_at: float | None = None
                deadline = started + timeout
                while proc.poll() is None:
                    now = time.monotonic()
                    if now >= deadline:
                        timed_out = True
                        _terminate_timed_out_agent(
                            proc, pidfile, env.agent_user, sandbox=env.sandbox,
                        )
                        break
                    if result_seen_at is None:
                        found, scan_offset = _claude_stdout_has_terminal_result(stdout_path, scan_offset)
                        if found:
                            result_seen_at = now
                    if (
                        result_seen_at is not None
                        and now >= result_seen_at + max(0.0, post_result_grace_s)
                    ):
                        target_pid = _resolve_agent_target_pid(proc, pidfile, env.agent_user)
                        _reap_hung_agent_after_result(
                            proc, target_pid, agent_user=env.agent_user, sandbox=env.sandbox,
                        )
                        post_result_reaped = True
                        break
                    remaining = max(0.0, deadline - now)
                    try:
                        proc.wait(timeout=min(0.25, remaining))
                    except subprocess.TimeoutExpired:
                        continue
                    break
    finally:
        if pidfile is not None:
            try:
                pidfile.unlink(missing_ok=True)
            except OSError:
                pass
    duration = time.monotonic() - started
    redaction_literals = collect_secret_values(env.pass_env, secrets)
    redact_file(stdout_path, redaction_literals)
    redact_file(stderr_path, redaction_literals)
    trace = spec.parse(stdout_path)
    # The agent's own verdict outranks anything the harness can infer. An agent
    # that reports "API Error: 400 ..." after taking action has failed; the old
    # rule ("non-zero exit *and* no steps") recorded that as a clean run,
    # because the steps it took before dying suppressed the only error signal
    # the harness looked at. A table built from those rows says the product
    # scored zero when in fact the agent never got to act.
    error = None
    exit_code = proc.returncode if proc.returncode is not None else -1
    if timed_out:
        error = f"agent timed out after {timeout:.0f}s"
    elif trace.error:
        error = trace.error
    elif exit_code != 0 and not post_result_reaped and (not trace.steps or not trace.final):
        error = f"agent exited {exit_code}; see {stderr_path.name}"
    result_notes: tuple[str, ...] = ()
    if post_result_reaped:
        result_notes = ("claude_post_result_hang_reaped",)
    return AgentResult(
        exit_code=exit_code,
        timed_out=timed_out,
        duration_s=round(duration, 3),
        stdout_path=stdout_path,
        stderr_path=stderr_path,
        steps=trace.steps,
        steps_source="agent-events" if trace.steps is not None else "unavailable",
        final_message=trace.final,
        error=error,
        tokens=trace.tokens,
        notes=result_notes,
    )
REFERENCE_ANSWER_CHARS = 131072
def run_reference(scenario: Any, state: ScenarioState, *, env: ScenarioEnv, out_dir: Path, timeout: float) -> AgentResult:
    out_dir.mkdir(parents=True, exist_ok=True)
    stdout_path = out_dir / "reference.stdout.log"
    stderr_path = out_dir / "reference.stderr.log"
    results = []
    captured = ""
    started = time.monotonic()
    timed_out = False
    with stdout_path.open("w", encoding="utf-8") as out, stderr_path.open("w", encoding="utf-8") as err:
        for argv in scenario.reference(state):
            out.write("$ " + " ".join(argv) + "\n")
            out.flush()
            try:
                proc_env = env.base_env(shimmed=True, include_pass_env=False)
                wrapped, launch_env = env._wrap_argv(argv, proc_env, cwd=state.primary)
                host_cwd = (
                    shared_temp_dir(env.agent_user)
                    if env.sandbox
                    else str(state.primary)
                )
                proc = subprocess.run(
                    wrapped, cwd=host_cwd, env=launch_env,
                    capture_output=True, text=True, timeout=timeout,
                )
            except subprocess.TimeoutExpired:
                timed_out = True
                out.write("TIMEOUT\n")
                break
            out.write(proc.stdout)
            err.write(proc.stderr)
            # Keep only the tail, so a chatty command cannot grow the harness's
            # memory over a long reference flow.
            captured = (captured + proc.stdout)[-REFERENCE_ANSWER_CHARS:]
            results.append(proc.returncode)
        out.write("\nexit codes: " + repr(results) + "\n")
    duration = time.monotonic() - started
    tail = captured.strip()
    return AgentResult(
        exit_code=0 if results and all(code == 0 for code in results) and not timed_out else 1,
        timed_out=timed_out,
        duration_s=round(duration, 3),
        stdout_path=stdout_path,
        stderr_path=stderr_path,
        steps=None,
        steps_source="command-shim",
        final_message=tail or None,
        error=None if results and not timed_out else "reference action failed",
    )
