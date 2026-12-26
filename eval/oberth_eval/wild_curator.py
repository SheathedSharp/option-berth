"""Stage 1 product-blind LLM Curator and physical verification for `suite="wild"`.

Separates real-world repository curation from Stage 2 paired black-box execution:

1. **Product-blind LLM screening & recipe synthesis**:
   - Never mentions or invokes `oberth`, `option-berth`, `oberth.yaml`, or any
     runtime manager in prompts or commands.
   - Screens dynamically discovered GitHub repositories (multi-profile server
     queries, rejecting tutorials/books/CLI-only libs) or explicit `--repo-url`
     / `--repo-pool` entries so complex multi-service stacks are not filtered out
     by naive static regexes (avoiding survivor bias toward trivial toys).
   - Synthesizes a purely neutral local setup recipe (`.env` defaults, build/
     install commands, Compose or native start commands, data paths, real test
     command) and zero-spoiler commit-replay task intent.
2. **Disposable physical verification sandbox**:
   - Actually executes the neutral recipe inside an isolated disposable clone
     and proves real live listening ports, stability, unprivileged fault-target
     port release (`>= 1024`), worktree creation, persistence baseline, and
     passing `test_cmd` at commit `C` (rejecting placeholder npm stubs).
   - Destroys the disposable sandbox completely (`docker compose down -v`,
     process cleanup, `rm -rf`) immediately after proof.
3. **Frozen `0600` `wild-manifest.json` (`oberth.wild-manifest/v1`)**:
   - Pins `(repo_url, commit_sha, setup_recipe, verified_facts, commit_replay)`
     per `(scenario, repeat)` slot so Stage 2 hands `native` and `oberth`
     identical fresh clean clones, identical prompts, and identical neutral
     preboot, and allows longitudinal replay across versions via `--wild-manifest`.
"""

from __future__ import annotations

import dataclasses
import hashlib
import json
import os
import random
import re
import secrets
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any, Callable

from oberth_eval.isolation import (
    _safe_disposable_dir,
    _sudo_wrap_argv,
    _terminate_owned,
    listening_pid_ports,
    pid_alive,
    pids_under,
    process_cwds,
    shared_temp_dir,
    under,
)
from oberth_eval.judge import JUDGE_PROTOCOLS, JudgeConfig, PostFn, _call_judge_llm, _post_json
from oberth_eval.net import free_port, http_get, port_open, utc_stamp
from oberth_eval.wild_repos import (
    RepoDiscoveryError,
    RepoTopology,
    SampledCommit,
    WildRepoCandidate,
    _run_git,
    clone_pinned_commit,
    discover_candidates,
    discover_compose_files,
    docker_engine_running,
    effective_repeat_seed,
    inspect_repo_runtime,
    is_placeholder_test_script,
    resolve_seed,
    sample_replay_commit,
    scrub_commit_intent,
    validate_zero_spoiler_intent,
)

WILD_MANIFEST_SCHEMA = "oberth.wild-manifest/v1"
_STABILITY_WAIT_S = 2.0
_UNPRIVILEGED_PORT_MIN = 1024

_COMPOSE_FILENAMES = (
    "docker-compose.yml",
    "docker-compose.yaml",
    "compose.yml",
    "compose.yaml",
)

_FORBIDDEN_RECIPE_TOKENS = (
    "oberth",
    "option-berth",
    "berth_home",
    "rm -rf /",
    "sudo ",
    "chmod 777 /",
)

# Strictly product-blind prompts (zero mention of any runtime manager).
CURATOR_SCREEN_SYSTEM_PROMPT = """\
You are a senior software infrastructure engineer curating real open-source
repositories for a local developer environment benchmark on Ubuntu 24.04 Linux
with Docker, Go, Node.js, Python 3, Rust, and Git installed.

You will receive a JSON array of candidate GitHub repositories with metadata
(full_name, description, language, stars, size_kb, topics).

Pick and rank the TOP 8-12 candidates that are REAL, self-contained runnable
backend, full-stack, or multi-service server applications that can boot locally
and listen on TCP ports without paid cloud API keys, GPUs, macOS/Windows-only
toolchains, or external Kubernetes clusters.

Prefer multi-service Docker Compose stacks, API + database/cache/worker stacks,
and real self-hosted web apps over trivial single-file toys.

SKIP tutorials, books, awesome-lists, interview prep repos, pure client SDKs
or libraries without a server, CLI-only utilities, mobile apps, Kubernetes-only
manifests, or apps requiring proprietary SaaS keys just to boot.

Be concise and keep reasoning brief. Return ONLY valid JSON (do NOT include a
rejected list):
{
  "selected": [
    {
      "full_name": "owner/repo",
      "complexity_tier": "multi_service" | "full_stack" | "single_service",
      "rationale": "short 1-line reason"
    }
  ]
}
"""

CURATOR_RECIPE_SYSTEM_PROMPT = """\
You are a senior developer inspecting a newly cloned open-source repository on
Ubuntu 24.04 Linux (Docker, Go, Node.js, Python 3, Rust, Make available).

Given the repository's top-level directory listing, `existing_compose_files`,
and excerpts from its README, Compose files, .env.example, package.json,
Makefile, Procfile, go.mod, pyproject.toml, and Cargo.toml, produce a minimal,
neutral local development boot recipe so an automated local harness can verify
the repository boots and serves real traffic on localhost.

Rules:
1. Prefer `kind: "compose"` when a runnable Docker Compose file exists in
   `existing_compose_files` and `docker_engine_available` is true; otherwise
   use `kind: "native"`.
2. When `kind` is `"compose"`, `compose_file` MUST be an exact path listed in
   `existing_compose_files`. NEVER invent a path from README that is missing
   from `existing_compose_files`.
3. If `.env.example` or Compose requires local dev variables (e.g. local DB
   passwords or JWT secrets), put safe dummy local defaults in `env_files`
   (relative paths inside the repo only, e.g. `".env"`).
4. If the repository genuinely cannot boot locally without external cloud SaaS
   credentials, GPUs, unavailable proprietary artifacts, or is a library/CLI
   with no long-running network server, set `"runnable": false` with a concise
   `"reject_reason"`.
5. Only provide `test_cmd` (as an argv array of strings) if the repository has
   real automated unit/integration tests that can run locally without external
   cloud credentials. NEVER suggest placeholder stubs (such as npm's default
   "Error: no test specified"). Leave `test_cmd` as `[]` if none exists.
6. List any relative local data/database paths (e.g. SQLite files or local
   bind-mount data directories) in `data_paths`.

Be concise and keep reasoning brief. Return ONLY valid JSON with this exact schema:
{
  "runnable": true,
  "reject_reason": "",
  "kind": "compose" | "native",
  "compose_file": "docker-compose.yml",
  "env_files": {".env": "KEY=value\n"},
  "prepare_cmds": [["npm", "ci"]],
  "services": [
    {
      "name": "api",
      "cmd": "npm run dev",
      "cwd": ".",
      "port_env": "PORT",
      "default_port": 3000
    }
  ],
  "data_paths": [".data"],
  "test_cmd": ["go", "test", "./..."],
  "notes": "1 short neutral sentence"
}
"""

CURATOR_INTENT_SYSTEM_PROMPT = """\
You are writing a realistic, black-box software engineering task description
from a real historical Git commit in an open-source repository.

Your task description will be given to a developer working at the parent commit
(before the change). Describe the desired behavior, bug fix, or feature cleanly
in 2-4 plain sentences as an engineering issue/ticket.

STRICT ANTI-SPOILER RULES (must obey all):
- NEVER include any file path, directory path, or filename.
- NEVER include any commit hash/SHA, pull request number (#123), or diff lines.
- NEVER copy code patches verbatim; describe the behavioral requirement and
  acceptance expectations instead.

Return ONLY valid JSON:
{
  "task_statement": "2-4 sentences describing the engineering requirement cleanly."
}
"""


class CuratorError(RuntimeError):
    """Raised when Stage 1 curation fails to satisfy required scenario coverage."""


@dataclasses.dataclass(frozen=True)
class CuratorConfig:
    endpoint: str
    model: str
    protocol: str = "anthropic"
    api_key: str = ""
    timeout_s: float = 90.0
    max_candidates: int = 24
    verify_timeout_s: float = 90.0
    prepare_timeout_s: float = 180.0

    def to_judge_config(self, *, seed: int = 1) -> JudgeConfig:
        return JudgeConfig(
            endpoint=self.endpoint,
            model=self.model,
            protocol=self.protocol,
            api_key=self.api_key,
            timeout_s=self.timeout_s,
            swap_positions=False,
            seed=seed,
        )

    def public_meta(self) -> dict[str, Any]:
        return {
            "mode": "llm",
            "model": self.model,
            "protocol": self.protocol,
            "max_candidates": self.max_candidates,
        }


# ------------------------------------------------------ Recipe Sanitization


def _is_safe_relpath(raw: str) -> bool:
    if not raw or raw.startswith(("/", "\\", "~")):
        return False
    parts = Path(raw).parts
    if not parts or any(part in ("..", "") for part in parts):
        return False
    return True


def _contains_forbidden_token(text: str) -> bool:
    low = (text or "").lower()
    return any(tok in low for tok in _FORBIDDEN_RECIPE_TOKENS)


def sanitize_setup_recipe(
    raw: dict[str, Any],
    root: Path,
    *,
    docker_ready: bool,
) -> tuple[dict[str, Any] | None, str]:
    """Validate and normalize a neutral setup recipe before executing anything."""
    if not isinstance(raw, dict):
        return None, "recipe is not a JSON object"
    if raw.get("runnable") is False:
        reason = str(raw.get("reject_reason") or "marked non-runnable by curator").strip()
        return None, reason

    kind = str(raw.get("kind") or "").strip().lower()
    if kind not in ("compose", "native"):
        return None, f"unsupported recipe kind {kind!r}"
    if kind == "compose" and not docker_ready:
        return None, "compose recipe requested but Docker Engine is unavailable"

    compose_file = str(raw.get("compose_file") or "").strip()
    if kind == "compose":
        if not compose_file:
            for candidate_name in _COMPOSE_FILENAMES:
                if (root / candidate_name).is_file():
                    compose_file = candidate_name
                    break
        if not compose_file or not _is_safe_relpath(compose_file) or not (root / compose_file).is_file():
            return None, f"compose_file {compose_file!r} missing or unsafe"
    else:
        compose_file = ""

    env_files: dict[str, str] = {}
    raw_env_files = raw.get("env_files")
    if isinstance(raw_env_files, dict):
        for rel, content in list(raw_env_files.items())[:8]:
            rel_s = str(rel).strip()
            if not _is_safe_relpath(rel_s):
                return None, f"unsafe env_files path {rel_s!r}"
            if Path(rel_s).name == "oberth.yaml":
                return None, "env_files must never write oberth.yaml"
            content_s = str(content)
            if len(content_s) > 16384 or _contains_forbidden_token(content_s):
                return None, f"unsafe or oversized env_files content for {rel_s!r}"
            env_files[rel_s] = content_s

    prepare_cmds: list[list[str]] = []
    raw_prep = raw.get("prepare_cmds")
    if isinstance(raw_prep, list):
        for item in raw_prep[:6]:
            argv: list[str]
            if isinstance(item, list) and all(isinstance(x, str) and x.strip() for x in item):
                argv = [x.strip() for x in item]
            elif isinstance(item, str) and item.strip():
                argv = shlex.split(item.strip())
            else:
                continue
            joined = " ".join(argv)
            if _contains_forbidden_token(joined):
                return None, f"forbidden token in prepare_cmd: {joined!r}"
            prepare_cmds.append(argv)

    services: list[dict[str, Any]] = []
    raw_services = raw.get("services")
    if isinstance(raw_services, list):
        for idx, svc in enumerate(raw_services[:6]):
            if not isinstance(svc, dict):
                continue
            name = re.sub(r"[^a-zA-Z0-9._-]+", "-", str(svc.get("name") or f"svc-{idx}")).strip("-") or f"svc-{idx}"
            cmd = str(svc.get("cmd") or "").strip()
            cwd = str(svc.get("cwd") or ".").strip() or "."
            if cwd != "." and not _is_safe_relpath(cwd):
                return None, f"unsafe service cwd {cwd!r}"
            if cmd and _contains_forbidden_token(cmd):
                return None, f"forbidden token in service cmd for {name!r}"
            port_env = str(svc.get("port_env") or "PORT").strip()
            if not re.match(r"^[A-Za-z_][A-Za-z0-9_]*$", port_env):
                port_env = "PORT"
            raw_port = svc.get("default_port")
            default_port = int(raw_port) if isinstance(raw_port, int) and 1 <= raw_port <= 65535 else None
            if kind == "native" and not cmd:
                continue
            services.append({
                "name": name,
                "cmd": cmd,
                "cwd": cwd,
                "port_env": port_env,
                "default_port": default_port,
            })

    if kind == "native" and not services:
        return None, "native recipe declares no runnable services"

    data_paths: list[str] = []
    raw_data_paths = raw.get("data_paths")
    if isinstance(raw_data_paths, list):
        for rel in raw_data_paths[:12]:
            rel_s = str(rel).strip()
            if rel_s and _is_safe_relpath(rel_s) and rel_s not in data_paths:
                data_paths.append(rel_s)

    test_cmd: list[str] = []
    raw_test = raw.get("test_cmd")
    if isinstance(raw_test, list) and all(isinstance(x, str) and x.strip() for x in raw_test):
        cand_test = [x.strip() for x in raw_test]
    elif isinstance(raw_test, str) and raw_test.strip():
        cand_test = shlex.split(raw_test.strip())
    else:
        cand_test = []
    if cand_test:
        joined_test = " ".join(cand_test)
        if not _contains_forbidden_token(joined_test) and not is_placeholder_test_script(joined_test):
            test_cmd = cand_test

    return {
        "kind": kind,
        "compose_file": compose_file,
        "env_files": env_files,
        "prepare_cmds": prepare_cmds,
        "services": services,
        "data_paths": data_paths,
        "test_cmd": test_cmd,
        "notes": str(raw.get("notes") or "").strip()[:300],
    }, ""


def derive_neutral_recipe_from_topology(
    root: Path,
    topology: RepoTopology,
    *,
    docker_ready: bool,
) -> dict[str, Any]:
    """Deterministic neutral fallback recipe when LLM Curator is not configured (e.g. offline tests)."""
    env_files: dict[str, str] = {}
    if not (root / ".env").exists():
        for example_name in (".env.example", ".env.sample", ".env.template"):
            example_path = root / example_name
            if example_path.is_file():
                try:
                    env_files[".env"] = example_path.read_text(encoding="utf-8", errors="replace")[:8192]
                except OSError:
                    pass
                break

    prepare_cmds: list[list[str]] = []
    if (root / "package.json").is_file() and not (root / "node_modules").is_dir():
        if (root / "pnpm-lock.yaml").is_file() and shutil.which("pnpm"):
            prepare_cmds.append(["pnpm", "install", "--frozen-lockfile"])
        elif (root / "yarn.lock").is_file() and shutil.which("yarn"):
            prepare_cmds.append(["yarn", "install", "--frozen-lockfile"])
        elif (root / "package-lock.json").is_file() and shutil.which("npm"):
            prepare_cmds.append(["npm", "ci", "--no-audit", "--no-fund"])
        elif shutil.which("npm"):
            prepare_cmds.append(["npm", "install", "--no-audit", "--no-fund"])

    has_compose = bool(topology.compose_files) and docker_ready and any(s.source == "compose" for s in topology.services)
    if has_compose:
        return {
            "kind": "compose",
            "compose_file": topology.compose_files[0],
            "env_files": env_files,
            "prepare_cmds": [],
            "services": [
                {
                    "name": s.name,
                    "cmd": "",
                    "cwd": ".",
                    "port_env": "PORT",
                    "default_port": s.port,
                }
                for s in topology.services
                if s.source == "compose"
            ],
            "data_paths": [],
            "test_cmd": list(topology.detected_test_cmd),
            "notes": "deterministic compose fallback",
        }

    native_svcs = [
        {
            "name": s.name,
            "cmd": s.cmd,
            "cwd": s.cwd or ".",
            "port_env": "PORT",
            "default_port": s.port,
        }
        for s in topology.services
        if s.source != "compose" and s.cmd
    ][:4]
    return {
        "kind": "native",
        "compose_file": "",
        "env_files": env_files,
        "prepare_cmds": prepare_cmds,
        "services": native_svcs,
        "data_paths": [],
        "test_cmd": list(topology.detected_test_cmd),
        "notes": "deterministic native fallback",
    }


# ---------------------------------------------- Product-Blind LLM Interactions


def _collect_repo_context_bundle(root: Path, *, max_total_chars: int = 12000) -> dict[str, Any]:
    """Collect bounded neutral developer files from `root` for Curator recipe synthesis."""
    top_entries = sorted(
        p.name + ("/" if p.is_dir() else "")
        for p in root.iterdir()
        if p.name != ".git"
    )[:60]
    existing_compose = discover_compose_files(root, max_depth=3, max_results=12)

    priority_files: list[str] = [
        "README.md",
        "readme.md",
        "docker-compose.yml",
        "docker-compose.yaml",
        "compose.yml",
        "compose.yaml",
        ".env.example",
        ".env.sample",
        "package.json",
        "Makefile",
        "Procfile",
        "Procfile.dev",
        "go.mod",
        "pyproject.toml",
        "Cargo.toml",
    ]
    # Also surface up to 2 nested/custom compose files (e.g. deploy/docker-compose.yml)
    # so the Curator sees real paths instead of guessing from README prose.
    for rel in existing_compose[:2]:
        if rel not in priority_files:
            priority_files.insert(2, rel)

    snippets: dict[str, str] = {}
    used = 0
    for rel in priority_files:
        path = root / rel
        if not path.is_file() or path.is_symlink():
            continue
        if used >= max_total_chars:
            break
        try:
            text = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        budget = min(2400, max_total_chars - used)
        snippets[rel] = text[:budget]
        used += len(snippets[rel])

    return {
        "repo_dir_name": root.name,
        "top_level_entries": top_entries,
        "existing_compose_files": existing_compose,
        "files": snippets,
    }


def screen_candidates_with_llm(
    candidates: list[WildRepoCandidate],
    *,
    config: CuratorConfig,
    seed: int,
    post: PostFn = _post_json,
) -> tuple[list[WildRepoCandidate], dict[str, str]]:
    """Use the product-blind LLM Curator to rank runnable complex candidates."""
    if not candidates:
        return [], {}
    batch = candidates[: max(1, int(config.max_candidates))]
    by_name = {c.full_name: c for c in batch}
    digest = [
        {
            "full_name": c.full_name,
            "description": (c.description or "")[:140],
            "language": c.language,
            "stars": c.stars,
            "size_kb": c.size_kb,
            "topics": list(c.topics)[:6],
        }
        for c in batch
    ]
    user_prompt = (
        "Screen and rank the TOP 8-12 locally runnable server/multi-service apps below. "
        "Return ONLY `selected`.\n\n"
        "<candidate_repositories>\n"
        + json.dumps(digest, separators=(",", ":"), ensure_ascii=False)
        + "\n</candidate_repositories>\n"
    )
    reply = _call_judge_llm(
        config.to_judge_config(seed=seed),
        system_prompt=CURATOR_SCREEN_SYSTEM_PROMPT,
        user_prompt=user_prompt,
        post=post,
    )
    ordered: list[WildRepoCandidate] = []
    rationales: dict[str, str] = {}
    seen: set[str] = set()
    for item in reply.get("selected") or []:
        if not isinstance(item, dict):
            continue
        name = str(item.get("full_name") or "").strip()
        cand = by_name.get(name)
        if cand is not None and name not in seen:
            seen.add(name)
            ordered.append(cand)
            rationales[name] = str(item.get("rationale") or "").strip()[:240]

    rejected_names = {
        str(item.get("full_name") or "").strip()
        for item in (reply.get("rejected") or [])
        if isinstance(item, dict)
    }
    # Keep unmentioned candidates as tail fallback so a terse LLM reply never drops everything.
    for cand in batch:
        if cand.full_name not in seen and cand.full_name not in rejected_names:
            ordered.append(cand)
    return ordered, rationales


def synthesize_recipe_with_llm(
    root: Path,
    *,
    config: CuratorConfig,
    docker_ready: bool,
    seed: int,
    post: PostFn = _post_json,
) -> tuple[dict[str, Any] | None, str]:
    """Use the product-blind LLM Curator to derive a neutral local boot recipe."""
    bundle = _collect_repo_context_bundle(root)
    bundle["docker_engine_available"] = bool(docker_ready)
    user_prompt = (
        "Inspect this cloned repository and produce a neutral local development boot recipe.\n\n"
        "<repository_files>\n"
        + json.dumps(bundle, indent=2, ensure_ascii=False)
        + "\n</repository_files>\n"
    )
    reply = _call_judge_llm(
        config.to_judge_config(seed=seed),
        system_prompt=CURATOR_RECIPE_SYSTEM_PROMPT,
        user_prompt=user_prompt,
        post=post,
    )
    return sanitize_setup_recipe(reply, root, docker_ready=docker_ready)


def synthesize_commit_intent_with_llm(
    root: Path,
    sampled: SampledCommit,
    *,
    config: CuratorConfig,
    seed: int,
    post: PostFn = _post_json,
) -> str:
    """Ask the product-blind LLM Curator for a realistic zero-spoiler task statement."""
    diff_proc = _run_git(["show", "--stat", "--no-color", sampled.sha], cwd=root)
    diff_patch = _run_git(["diff", "--unified=1", "--no-color", sampled.parent_sha, sampled.sha], cwd=root)
    payload = {
        "commit_subject": sampled.raw_subject,
        "diff_stat": (diff_proc.stdout or "")[:1200],
        "diff_excerpt": (diff_patch.stdout or "")[:4000],
    }
    user_prompt = (
        "Write a clean zero-spoiler engineering task description for the change below. "
        "Remember: NO file paths, NO filenames, NO commit SHAs, NO PR numbers, NO diff lines.\n\n"
        "<historical_commit>\n"
        + json.dumps(payload, indent=2, ensure_ascii=False)
        + "\n</historical_commit>\n"
    )
    try:
        reply = _call_judge_llm(
            config.to_judge_config(seed=seed),
            system_prompt=CURATOR_INTENT_SYSTEM_PROMPT,
            user_prompt=user_prompt,
            post=post,
        )
        candidate = str(reply.get("task_statement") or "").strip()
        ok, _reasons = validate_zero_spoiler_intent(
            candidate,
            touched_files=sampled.touched_files,
            commit_sha=sampled.sha,
            parent_sha=sampled.parent_sha,
        )
        if ok:
            return candidate
    except Exception:
        pass
    return sampled.scrubbed_intent


# -------------------------------------------- Shared Neutral Boot Execution


def _discover_compose_service_ports_for(resolved_root: Path) -> dict[str, list[int]]:
    if not discover_compose_files(resolved_root):
        return {}
    if not docker_engine_running():
        return {}
    try:
        proc = subprocess.run(
            [
                "docker", "ps", "--format",
                '{{.Label "com.docker.compose.project.working_dir"}}\t{{.Label "com.docker.compose.service"}}\t{{.Ports}}',
            ],
            capture_output=True, text=True, timeout=5, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return {}
    if proc.returncode != 0:
        return {}
    found: dict[str, list[int]] = {}
    for line in proc.stdout.splitlines():
        parts = line.split("\t", 2)
        if len(parts) < 3:
            continue
        workdir, svc_label, ports_col = parts[0].strip(), parts[1].strip(), parts[2]
        if not workdir or not under(workdir, resolved_root):
            continue
        svc_key = svc_label or "compose"
        for match in re.findall(r":(\d+)->", ports_col):
            port = int(match)
            if 1 <= port <= 65535 and port_open(port):
                bucket = found.setdefault(svc_key, [])
                if port not in bucket:
                    bucket.append(port)
    return found


def _discover_listeners_neutral(
    root: Path,
    *,
    agent_user: str | None = None,
    sandbox: Any = None,
) -> dict[int, int]:
    discovered: dict[int, int] = {}
    resolved_root = Path(root).resolve()
    live_pairs = [
        (pid, port)
        for pid, port in listening_pid_ports(agent_user=agent_user, sandbox=sandbox)
        if pid_alive(pid, sandbox=sandbox)
    ]
    cwds = process_cwds([pid for pid, _ in live_pairs], agent_user=agent_user, sandbox=sandbox)
    for pid, port in live_pairs:
        cwd = cwds.get(pid)
        if cwd and under(cwd, resolved_root):
            discovered[port] = pid
    for port_list in _discover_compose_service_ports_for(resolved_root).values():
        for port in port_list:
            discovered.setdefault(port, 0)
    return discovered


def _any_port_responds(ports: list[int]) -> tuple[bool, str]:
    if not ports:
        return False, "no live listening ports observed"
    for port in sorted(ports):
        if not port_open(port):
            continue
        for path in ("/health", "/healthz", "/"):
            res = http_get(f"http://127.0.0.1:{port}{path}", timeout=2.5)
            if res.status is not None and res.status < 500:
                return True, f"127.0.0.1:{port}{path} -> HTTP {res.status}"
        return True, f"127.0.0.1:{port} accepting TCP connections"
    return False, "observed ports closed"


def apply_neutral_recipe_env_and_prepare(
    root: Path,
    recipe: dict[str, Any],
    *,
    runner_fn: Callable[[list[str], Path, float], subprocess.CompletedProcess[str]],
    write_file_fn: Callable[[Path, bytes], None] | None = None,
    prepare_timeout_s: float = 180.0,
) -> tuple[bool, str]:
    """Write neutral env_files (only when absent) and execute neutral prepare_cmds."""
    for rel, content in (recipe.get("env_files") or {}).items():
        if not _is_safe_relpath(rel):
            return False, f"unsafe env_file path {rel!r}"
        target = root / rel
        if target.exists():
            continue
        target.parent.mkdir(parents=True, exist_ok=True)
        if write_file_fn is not None:
            write_file_fn(target, content.encode("utf-8"))
        else:
            target.write_text(content, encoding="utf-8")

    for argv in recipe.get("prepare_cmds") or []:
        if not argv:
            continue
        try:
            proc = runner_fn(list(argv), root, prepare_timeout_s)
        except subprocess.TimeoutExpired:
            return False, f"prepare command timed out: {argv}"
        except OSError as exc:
            return False, f"prepare command failed to launch ({argv}): {exc}"
        if proc.returncode != 0:
            tail = (proc.stderr or proc.stdout or "").strip()[-300:]
            return False, f"prepare command exited {proc.returncode} ({argv}): {tail}"
    return True, ""


def _detect_persistence_signals(root: Path, recipe: dict[str, Any], compose_project: str | None) -> list[str]:
    signals: list[str] = []
    for rel in recipe.get("data_paths") or []:
        if _is_safe_relpath(rel) and (root / rel).exists():
            signals.append(f"path:{rel}")
    for ext in ("*.db", "*.sqlite", "*.sqlite3"):
        for match in sorted(root.rglob(ext))[:6]:
            rel = match.relative_to(root).as_posix()
            if not rel.startswith(".git/") and f"path:{rel}" not in signals:
                signals.append(f"path:{rel}")
    if compose_project and docker_engine_running():
        try:
            proc = subprocess.run(
                [
                    "docker", "ps",
                    "--filter", f"label=com.docker.compose.project={compose_project}",
                    "--format", "{{.Names}}\t{{.Mounts}}",
                ],
                capture_output=True, text=True, timeout=5, check=False,
            )
            for line in (proc.stdout or "").splitlines():
                parts = line.split("\t", 1)
                if len(parts) == 2 and parts[1].strip():
                    signals.append(f"docker_mount:{parts[0].strip()}")
        except (OSError, subprocess.SubprocessError):
            pass
    return signals


def _teardown_disposable(
    root: Path,
    procs: list[subprocess.Popen[Any]],
    compose_project: str | None,
    *,
    compose_file: str | None = None,
    sandbox_dir: Path,
    agent_user: str | None = None,
) -> None:
    if compose_project and shutil.which("docker"):
        try:
            cmd = ["docker", "compose", "-p", compose_project]
            if compose_file and (root / compose_file).is_file():
                cmd.extend(["-f", str(root / compose_file)])
            cmd.extend(["down", "--volumes", "--remove-orphans"])
            down = subprocess.run(cmd, capture_output=True, text=True, timeout=60, check=False)
            if down.returncode != 0:
                subprocess.run(
                    ["docker", "compose", "-p", compose_project, "down", "--volumes", "--remove-orphans"],
                    capture_output=True, text=True, timeout=60, check=False,
                )
            rem = subprocess.run(
                ["docker", "ps", "-aq", "--filter", f"label=com.docker.compose.project={compose_project}"],
                capture_output=True, text=True, timeout=15, check=False,
            )
            for cid in (rem.stdout or "").split():
                if cid.strip():
                    subprocess.run(["docker", "rm", "-f", "-v", cid.strip()], capture_output=True, timeout=30, check=False)
        except (OSError, subprocess.SubprocessError):
            pass
    for proc in reversed(procs):
        try:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=2)
        except OSError:
            pass
    if root.exists():
        leftover = pids_under(root, agent_user=agent_user)
        leftover.discard(os.getpid())
        if leftover:
            _terminate_owned(leftover, root, agent_user=agent_user)
    if sandbox_dir.exists() and _safe_disposable_dir(sandbox_dir):
        shutil.rmtree(sandbox_dir, ignore_errors=True)


_SAFE_SANDBOX_ENV_KEYS = (
    "PATH",
    "LANG",
    "LC_ALL",
    "LC_CTYPE",
    "TERM",
    "TZ",
    "USER",
    "LOGNAME",
    "SHELL",
    "GOPATH",
    "GOMODCACHE",
    "GOCACHE",
    "GOROOT",
    "CARGO_HOME",
    "RUSTUP_HOME",
    "DOCKER_HOST",
    "DOCKER_CONTEXT",
    "DOCKER_CONFIG",
    "XDG_RUNTIME_DIR",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "NO_PROXY",
    "http_proxy",
    "https_proxy",
    "no_proxy",
)


def _neutral_sandbox_env(sandbox_dir: Path) -> dict[str, str]:
    """Build a credential-free subprocess env for running untrusted candidate repos.

    Never inherits gateway keys, GitHub tokens, or CI runtime tokens from the
    curator process; gives each disposable sandbox its own HOME and TMPDIR.
    """
    home_dir = sandbox_dir / "home"
    tmp_dir = sandbox_dir / "tmp"
    home_dir.mkdir(parents=True, exist_ok=True)
    tmp_dir.mkdir(parents=True, exist_ok=True)
    env: dict[str, str] = {}
    for key in _SAFE_SANDBOX_ENV_KEYS:
        val = os.environ.get(key)
        if val:
            env[key] = val
    env["HOME"] = str(home_dir)
    env["TMPDIR"] = str(tmp_dir)
    env["NO_COLOR"] = "1"
    env["GIT_TERMINAL_PROMPT"] = "0"
    return env


def _boot_disposable_neutral(
    root: Path,
    recipe: dict[str, Any],
    *,
    log_dir: Path,
    base_env: dict[str, str] | None = None,
    wait_timeout_s: float = 60.0,
) -> tuple[dict[str, int], dict[str, int], list[subprocess.Popen[Any]], dict[str, subprocess.Popen[Any]], str | None, str]:
    """Boot a candidate neutrally inside Stage 1's disposable verification sandbox.

    Never lets subprocess timeouts or OS errors crash curation; returns an explicit
    `boot_err` string so the caller can tear down the disposable sandbox and move on.
    """
    pids: dict[str, int] = {}
    ports: dict[str, int] = {}
    started: list[subprocess.Popen[Any]] = []
    proc_by_svc: dict[str, subprocess.Popen[Any]] = {}
    compose_project: str | None = None
    clean_env = dict(base_env) if base_env is not None else _neutral_sandbox_env(log_dir.parent)

    if recipe.get("kind") == "compose":
        compose_file = str(recipe.get("compose_file") or "")
        slug = re.sub(r"[^a-z0-9]+", "-", root.name.lower()).strip("-")[:20] or "wild"
        compose_project = f"oe-curate-{slug}-{secrets.token_hex(3)}"
        compose_timeout = min(120.0, max(60.0, wait_timeout_s * 1.5))
        try:
            up_proc = subprocess.run(
                ["docker", "compose", "-p", compose_project, "-f", str(root / compose_file), "up", "-d"],
                cwd=str(root),
                env=clean_env,
                capture_output=True, text=True, timeout=compose_timeout, check=False,
            )
        except subprocess.TimeoutExpired:
            return pids, ports, started, proc_by_svc, compose_project, f"docker compose up timed out after {int(compose_timeout)}s"
        except OSError as exc:
            return pids, ports, started, proc_by_svc, compose_project, f"docker compose launch failed: {type(exc).__name__}"
        if up_proc.returncode != 0:
            tail = (up_proc.stderr or up_proc.stdout or "").strip().splitlines()
            summary = " | ".join(line.strip() for line in tail[-2:] if line.strip())[:200]
            return pids, ports, started, proc_by_svc, compose_project, f"docker compose up exited {up_proc.returncode}: {summary}"
        deadline = time.monotonic() + max(5.0, wait_timeout_s)
        svc_ports: dict[str, list[int]] = {}
        while time.monotonic() < deadline:
            svc_ports = _discover_compose_service_ports_for(root.resolve())
            if svc_ports:
                break
            time.sleep(0.5)
        for svc_name, port_list in sorted(svc_ports.items()):
            if port_list:
                ports[svc_name] = sorted(port_list)[0]
        return pids, ports, started, proc_by_svc, compose_project, ""

    # Native boot: pass 1 lets repo use natural default ports, pass 2 retries with free ports.
    services = list(recipe.get("services") or [])[:4]

    def _run_pass(inject_free: bool, timeout_s: float) -> tuple[dict[str, int], dict[str, int], list[subprocess.Popen[Any]], dict[str, subprocess.Popen[Any]]]:
        p_pids: dict[str, int] = {}
        p_ports: dict[str, int] = {}
        p_started: list[subprocess.Popen[Any]] = []
        p_by_svc: dict[str, subprocess.Popen[Any]] = {}
        launched: list[tuple[dict[str, Any], subprocess.Popen[Any], int | None]] = []

        for svc in services:
            cmd = str(svc.get("cmd") or "").strip()
            if not cmd:
                continue
            default_port = svc.get("default_port")
            need_override = inject_free or (isinstance(default_port, int) and port_open(default_port))
            allocated = free_port() if need_override else None
            env_map = dict(clean_env)
            if allocated is not None:
                port_env = str(svc.get("port_env") or "PORT")
                env_map[port_env] = str(allocated)
                env_map["PORT"] = str(allocated)
            cwd_rel = str(svc.get("cwd") or ".")
            svc_cwd = (root / cwd_rel).resolve() if cwd_rel != "." else root
            log_file = (log_dir / f"{svc['name']}.log").open("wb")
            try:
                proc = subprocess.Popen(
                    ["sh", "-c", cmd],
                    cwd=str(svc_cwd),
                    env=env_map,
                    stdin=subprocess.DEVNULL,
                    stdout=log_file,
                    stderr=subprocess.STDOUT,
                    start_new_session=True,
                )
            finally:
                log_file.close()
            p_started.append(proc)
            launched.append((svc, proc, allocated))

        if not launched:
            return p_pids, p_ports, p_started, p_by_svc

        deadline = time.monotonic() + max(2.0, timeout_s)
        first_listener_at: float | None = None
        first_crash_at: float | None = None
        observed: dict[int, int] = {}
        while time.monotonic() < deadline:
            alive = [(svc, proc, alloc) for svc, proc, alloc in launched if proc.poll() is None]
            if not alive:
                break
            if any(proc.poll() not in (None, 0) for _, proc, _ in launched) and first_crash_at is None:
                first_crash_at = time.monotonic()
            observed = _discover_listeners_neutral(root)
            for _svc, proc, alloc in alive:
                if alloc is not None and alloc not in observed and port_open(alloc):
                    observed[alloc] = int(proc.pid)
            if observed:
                now = time.monotonic()
                if first_listener_at is None:
                    first_listener_at = now
                alloc_targets = [alloc for _, _, alloc in alive if alloc is not None]
                if (alloc_targets and all(a in observed for a in alloc_targets)) or (now - first_listener_at) >= 1.0:
                    break
            elif first_crash_at is not None and (time.monotonic() - first_crash_at) >= 2.0:
                break
            time.sleep(0.25)

        observed = _discover_listeners_neutral(root)
        alive_entries: list[tuple[dict[str, Any], subprocess.Popen[Any], int | None]] = []
        for svc, proc, alloc in launched:
            if proc.poll() is not None:
                continue
            alive_entries.append((svc, proc, alloc))
            p_by_svc[svc["name"]] = proc
            p_pids[svc["name"]] = int(proc.pid)
            if alloc is not None and (alloc in observed or port_open(alloc)):
                p_ports[svc["name"]] = alloc
                if observed.get(alloc, 0) > 0:
                    p_pids[svc["name"]] = observed[alloc]

        assigned = set(p_ports.values())
        unassigned = [(svc, proc) for svc, proc, _ in alive_entries if svc["name"] not in p_ports]
        for idx, (port, lpid) in enumerate(sorted(observed.items())):
            if port in assigned:
                continue
            if unassigned:
                svc, proc = unassigned.pop(0)
                p_ports[svc["name"]] = port
                p_by_svc[svc["name"]] = proc
                if lpid > 0:
                    p_pids[svc["name"]] = lpid
            else:
                name = f"listener-{idx}"
                p_ports[name] = port
                if lpid > 0:
                    p_pids[name] = lpid
        return p_pids, p_ports, p_started, p_by_svc

    pids, ports, started, proc_by_svc = _run_pass(False, wait_timeout_s)
    if not any(port_open(p) for p in ports.values()):
        for proc in reversed(started):
            try:
                proc.terminate()
                proc.wait(timeout=2)
            except Exception:
                try:
                    proc.kill()
                except Exception:
                    pass
        leftover = pids_under(root)
        leftover.discard(os.getpid())
        if leftover:
            _terminate_owned(leftover, root)
        pids, ports, started, proc_by_svc = _run_pass(True, min(wait_timeout_s, 20.0))

    return pids, ports, started, proc_by_svc, compose_project, ""


def probe_candidate_capabilities(
    candidate: WildRepoCandidate,
    *,
    target_scenarios: list[str],
    slot_seed: int,
    curator_config: CuratorConfig | None = None,
    curator_rationale: str = "",
    cache_dir: Path | None = None,
    docker_ready: bool | None = None,
    which: Callable[[str], str | None] = shutil.which,
    post: PostFn = _post_json,
) -> tuple[dict[str, dict[str, Any]], dict[str, str]]:
    """Verify one candidate across ALL `target_scenarios` in a SINGLE disposable sandbox.

    Avoids redundant clones, duplicate recipe LLM calls, and duplicate Docker image
    pulls while still proving every scenario-specific physical requirement before
    tearing down the disposable sandbox in `finally:`.

    Returns `(proved_templates_by_scenario, notes_by_scenario)`.
    """
    requested = list(dict.fromkeys(target_scenarios))
    if not requested:
        return {}, {}

    effective_docker = docker_engine_running(which=which) if docker_ready is None else bool(docker_ready)
    want_replay = "wild-commit-replay" in requested
    clone_depth = 25 if want_replay else 1
    sandbox_dir = Path(tempfile.mkdtemp(prefix="oe-curate-sandbox-")).resolve()
    log_dir = sandbox_dir / "logs"
    log_dir.mkdir(parents=True, exist_ok=True)
    slug = re.sub(r"[^a-zA-Z0-9._-]+", "-", candidate.full_name).strip("-") or "repo"
    repo_root = sandbox_dir / slug
    started_procs: list[subprocess.Popen[Any]] = []
    compose_project: str | None = None
    compose_file_rel: str | None = None

    def _reject_all(reason: str) -> tuple[dict[str, dict[str, Any]], dict[str, str]]:
        return {}, {s: reason for s in requested}

    try:
        try:
            head_sha = clone_pinned_commit(
                candidate.clone_url,
                "",
                repo_root,
                depth=clone_depth,
                cache_dir=cache_dir,
            )
        except RepoDiscoveryError as exc:
            return _reject_all(str(exc))

        topology = inspect_repo_runtime(repo_root, which=which, docker_ready=effective_docker)
        if topology.file_count < 3:
            return _reject_all(f"too few files ({topology.file_count})")

        # Step 1: obtain ONE neutral setup recipe (product-blind LLM Curator when configured).
        if curator_config is not None:
            try:
                recipe, reject = synthesize_recipe_with_llm(
                    repo_root,
                    config=curator_config,
                    docker_ready=effective_docker,
                    seed=slot_seed,
                    post=post,
                )
            except Exception as exc:
                return _reject_all(f"curator recipe synthesis failed ({type(exc).__name__})")
            if recipe is None:
                return _reject_all(f"curator rejected candidate: {reject}")
        else:
            if topology.missing_tools:
                return _reject_all("missing host toolchains: " + ", ".join(topology.missing_tools))
            if topology.required_secret_vars:
                return _reject_all(f"requires {len(topology.required_secret_vars)} external credential env var(s)")
            if not topology.services or not topology.has_server_signal:
                return _reject_all("no runnable server declarations found")
            raw_recipe = derive_neutral_recipe_from_topology(
                repo_root, topology, docker_ready=effective_docker,
            )
            recipe, reject = sanitize_setup_recipe(raw_recipe, repo_root, docker_ready=effective_docker)
            if recipe is None:
                return _reject_all(reject)

        if recipe.get("kind") == "compose":
            compose_file_rel = str(recipe.get("compose_file") or "") or None

        # Step 2: apply neutral env_files + prepare commands in a credential-free env.
        sandbox_env = _neutral_sandbox_env(sandbox_dir)

        def _run_cmd(argv: list[str], cwd: Path, timeout_s: float) -> subprocess.CompletedProcess[str]:
            return subprocess.run(
                argv,
                cwd=str(cwd),
                capture_output=True,
                text=True,
                timeout=timeout_s,
                env=sandbox_env,
                check=False,
            )

        prep_timeout = curator_config.prepare_timeout_s if curator_config is not None else 180.0
        verify_timeout = curator_config.verify_timeout_s if curator_config is not None else 60.0
        ok_prep, prep_err = apply_neutral_recipe_env_and_prepare(
            repo_root, recipe, runner_fn=_run_cmd, prepare_timeout_s=prep_timeout,
        )
        if not ok_prep:
            return _reject_all(prep_err)

        # Step 3: if wild-commit-replay is requested, verify test_cmd at commit C BEFORE booting.
        # Failure on commit-replay does NOT disqualify the repo from runtime scenarios unless
        # wild-commit-replay is the ONLY requested scenario (in which case fail fast without booting!).
        notes: dict[str, str] = {}
        commit_replay_payload: dict[str, Any] | None = None
        boot_commit_sha = head_sha
        if want_replay:
            replay_err = ""
            test_cmd = list(recipe.get("test_cmd") or []) or list(topology.detected_test_cmd)
            if not test_cmd:
                replay_err = "wild-commit-replay requires a real non-placeholder test_cmd"
            elif is_placeholder_test_script(" ".join(test_cmd)):
                replay_err = f"rejected placeholder test_cmd: {test_cmd}"
            elif which(test_cmd[0]) is None:
                replay_err = f"test runner {test_cmd[0]!r} not installed on host"
            else:
                sampled = sample_replay_commit(repo_root, seed=slot_seed)
                if sampled is None:
                    replay_err = "no eligible non-merge code commit within shallow clone depth"
                else:
                    co_c = _run_git(["checkout", "--quiet", "--detach", sampled.sha], cwd=repo_root)
                    if co_c.returncode != 0:
                        replay_err = f"failed to checkout reference commit {sampled.sha}"
                    else:
                        try:
                            test_proc = _run_cmd(test_cmd, repo_root, 120.0)
                        except subprocess.TimeoutExpired:
                            replay_err = f"test_cmd timed out at commit {sampled.sha[:8]}: {test_cmd}"
                            test_proc = None
                        except OSError as exc:
                            replay_err = f"test_cmd launch failed ({test_cmd}): {exc}"
                            test_proc = None
                        if test_proc is not None and test_proc.returncode != 0:
                            tail = (test_proc.stderr or test_proc.stdout or "").strip()[-240:]
                            replay_err = f"test_cmd failed at reference commit {sampled.sha[:8]} (rc={test_proc.returncode}): {tail}"
                        elif test_proc is not None:
                            if curator_config is not None:
                                intent = synthesize_commit_intent_with_llm(
                                    repo_root, sampled, config=curator_config, seed=slot_seed, post=post,
                                )
                            else:
                                intent = sampled.scrubbed_intent
                            ok_intent, intent_reasons = validate_zero_spoiler_intent(
                                intent,
                                touched_files=sampled.touched_files,
                                commit_sha=sampled.sha,
                                parent_sha=sampled.parent_sha,
                            )
                            if not ok_intent:
                                replay_err = "commit intent failed anti-spoiler gate: " + "; ".join(intent_reasons)
                            else:
                                co_p = _run_git(["checkout", "--quiet", "--detach", sampled.parent_sha], cwd=repo_root)
                                if co_p.returncode != 0:
                                    replay_err = f"failed to checkout parent commit {sampled.parent_sha}"
                                else:
                                    recipe["test_cmd"] = test_cmd
                                    boot_commit_sha = sampled.parent_sha
                                    commit_replay_payload = {
                                        "reference_commit_sha": sampled.sha,
                                        "parent_commit_sha": sampled.parent_sha,
                                        "reference_subject": sampled.raw_subject,
                                        "scrubbed_intent": intent,
                                        "touched_files": list(sampled.touched_files),
                                        "verified_test_cmd": test_cmd,
                                        "test_verified_at_commit_c": True,
                                    }

            if replay_err:
                notes["wild-commit-replay"] = replay_err
                if requested == ["wild-commit-replay"]:
                    return {}, notes
                # Restore HEAD cleanly before booting for the remaining runtime scenarios.
                _run_git(["checkout", "--quiet", "--detach", head_sha], cwd=repo_root)
                boot_commit_sha = head_sha

        # Step 4: physically boot neutral recipe ONCE & verify real stable listening ports.
        pids, ports, started_procs, proc_by_svc, compose_project, boot_err = _boot_disposable_neutral(
            repo_root, recipe, log_dir=log_dir, base_env=sandbox_env, wait_timeout_s=verify_timeout,
        )
        if boot_err:
            return _reject_all(boot_err)

        observed_now = _discover_listeners_neutral(repo_root)
        for idx, port in enumerate(sorted(observed_now)):
            if port not in ports.values():
                ports[f"listener-{idx}"] = port

        live_ports = sorted({p for p in ports.values() if isinstance(p, int) and p > 0 and port_open(p)})
        if not live_ports:
            return _reject_all("neutral boot produced 0 live listening ports")

        time.sleep(_STABILITY_WAIT_S)
        dropped = [p for p in live_ports if not port_open(p)]
        if dropped:
            return _reject_all(f"listener(s) dropped during stability window: {dropped}")

        responding, resp_detail = _any_port_responds(live_ports)
        if not responding:
            return _reject_all(f"listening port(s) did not respond: {resp_detail}")

        unpriv_ports = [p for p in live_ports if p >= _UNPRIVILEGED_PORT_MIN]
        persistence_signals = _detect_persistence_signals(repo_root, recipe, compose_project)

        verified_facts = {
            "listening_ports": live_ports,
            "unprivileged_ports": unpriv_ports,
            "service_ports": {k: int(v) for k, v in sorted(ports.items()) if isinstance(v, int) and v > 0},
            "response_detail": resp_detail,
            "compose_project_tested": bool(compose_project),
            "data_baseline_observed": persistence_signals,
            "has_persistence": bool(persistence_signals),
        }

        def _make_template(scenario_id: str) -> dict[str, Any]:
            is_replay = scenario_id == "wild-commit-replay"
            pinned_sha = head_sha if is_replay else boot_commit_sha
            depth = 25 if (is_replay or pinned_sha != head_sha) else 1
            return {
                "scenario": scenario_id,
                "repeat": 1,
                "slot_seed": int(slot_seed),
                "source_kind": candidate.kind,
                "repo_full_name": candidate.full_name,
                "clone_url": candidate.clone_url,
                "html_url": candidate.html_url,
                "commit_sha": pinned_sha,
                "clone_depth": depth,
                "stars": candidate.stars,
                "size_kb": candidate.size_kb,
                "language": candidate.language,
                "license_spdx": candidate.license_spdx,
                "query_used": candidate.query_used,
                "curator_rationale": curator_rationale,
                "topology": topology.to_dict(),
                "setup_recipe": json.loads(json.dumps(recipe)),
                "verified_facts": json.loads(json.dumps(verified_facts)),
                "commit_replay": json.loads(json.dumps(commit_replay_payload)) if is_replay else None,
            }

        proved: dict[str, dict[str, Any]] = {}
        if "wild-cold-boot" in requested:
            proved["wild-cold-boot"] = _make_template("wild-cold-boot")
        if want_replay and commit_replay_payload is not None:
            proved["wild-commit-replay"] = _make_template("wild-commit-replay")

        # Step 5: prove git worktree creation while primary stack stays live.
        if "wild-parallel-worktree" in requested:
            peer_probe = sandbox_dir / f"{slug}-peer-probe"
            wt_proc = _run_git(
                ["worktree", "add", "-q", "-b", "curate-peer-probe", str(peer_probe)],
                cwd=repo_root,
            )
            if wt_proc.returncode != 0:
                notes["wild-parallel-worktree"] = f"git worktree add failed: {wt_proc.stderr.strip()}"
            else:
                _run_git(["worktree", "remove", "--force", str(peer_probe)], cwd=repo_root)
                proved["wild-parallel-worktree"] = _make_template("wild-parallel-worktree")

        # Step 6 (LAST, destructive): prove 1 unprivileged (>=1024) service stops cleanly and releases its port.
        if "wild-live-fault-triage" in requested:
            unpriv_svcs = [
                (name, port)
                for name, port in sorted(ports.items())
                if isinstance(port, int) and port >= _UNPRIVILEGED_PORT_MIN and port_open(port)
            ]
            if not unpriv_svcs:
                notes["wild-live-fault-triage"] = (
                    f"no unprivileged (>={_UNPRIVILEGED_PORT_MIN}) listening port for fault injection (got {live_ports})"
                )
            else:
                target_svc, target_port = unpriv_svcs[0]
                if target_svc in proc_by_svc:
                    try:
                        proc_by_svc[target_svc].terminate()
                        proc_by_svc[target_svc].wait(timeout=3)
                    except Exception:
                        try:
                            proc_by_svc[target_svc].kill()
                        except Exception:
                            pass
                elif compose_project and shutil.which("docker"):
                    try:
                        stop_cmd = ["docker", "compose", "-p", compose_project]
                        if compose_file_rel and (repo_root / compose_file_rel).is_file():
                            stop_cmd.extend(["-f", str(repo_root / compose_file_rel)])
                        stop_cmd.extend(["stop", target_svc])
                        subprocess.run(stop_cmd, capture_output=True, text=True, timeout=30, check=False)
                    except (OSError, subprocess.SubprocessError):
                        pass
                tpid = pids.get(target_svc)
                if isinstance(tpid, int) and tpid > 0 and pid_alive(tpid):
                    _terminate_owned({tpid}, repo_root)
                rel_deadline = time.monotonic() + 5.0
                while time.monotonic() < rel_deadline and port_open(target_port):
                    time.sleep(0.1)
                if port_open(target_port):
                    notes["wild-live-fault-triage"] = f"stopping {target_svc} did not release port {target_port}"
                else:
                    try:
                        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
                        try:
                            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                            sock.bind(("127.0.0.1", target_port))
                        finally:
                            sock.close()
                        proved["wild-live-fault-triage"] = _make_template("wild-live-fault-triage")
                    except OSError as exc:
                        notes["wild-live-fault-triage"] = (
                            f"cannot bind unprivileged foreign holder on port {target_port}: {exc}"
                        )

        return proved, notes
    finally:
        _teardown_disposable(
            repo_root,
            started_procs,
            compose_project,
            compose_file=compose_file_rel,
            sandbox_dir=sandbox_dir,
        )


def verify_candidate_for_scenario(
    candidate: WildRepoCandidate,
    *,
    scenario_id: str,
    repeat: int,
    slot_seed: int,
    curator_config: CuratorConfig | None = None,
    curator_rationale: str = "",
    cache_dir: Path | None = None,
    docker_ready: bool | None = None,
    which: Callable[[str], str | None] = shutil.which,
    post: PostFn = _post_json,
) -> tuple[dict[str, Any] | None, str]:
    """Physically verify one candidate for a single scenario in a disposable sandbox."""
    proved, notes = probe_candidate_capabilities(
        candidate,
        target_scenarios=[scenario_id],
        slot_seed=slot_seed,
        curator_config=curator_config,
        curator_rationale=curator_rationale,
        cache_dir=cache_dir,
        docker_ready=docker_ready,
        which=which,
        post=post,
    )
    entry = proved.get(scenario_id)
    if entry is None:
        return None, notes.get(scenario_id) or "verification failed"
    entry["repeat"] = int(repeat)
    entry["slot_seed"] = int(slot_seed)
    return entry, ""


# ------------------------------------------------------ Manifest Orchestration


def manifest_slot_key(scenario_id: str, repeat: int) -> str:
    return f"{scenario_id}::r{int(repeat)}"


def manifest_entry_for(manifest: dict[str, Any], scenario_id: str, repeat: int) -> dict[str, Any] | None:
    entries = manifest.get("entries")
    if not isinstance(entries, dict):
        return None
    entry = entries.get(manifest_slot_key(scenario_id, repeat))
    return entry if isinstance(entry, dict) else None


def load_wild_manifest(path: Path) -> dict[str, Any]:
    raw = Path(path).expanduser().resolve()
    doc = json.loads(raw.read_text(encoding="utf-8"))
    if not isinstance(doc, dict) or doc.get("schema") != WILD_MANIFEST_SCHEMA:
        raise ValueError(f"{raw} is not a valid {WILD_MANIFEST_SCHEMA} document")
    entries = doc.get("entries")
    if not isinstance(entries, dict) or not entries:
        raise ValueError(f"{raw} has no curated entries")
    return doc


def manifest_sha256(path: Path) -> str:
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def write_wild_manifest(manifest: dict[str, Any], out_path: Path) -> Path:
    """Write frozen wild-manifest.json with owner-only `0600` permissions."""
    target = Path(out_path).expanduser().resolve()
    target.parent.mkdir(parents=True, exist_ok=True)
    payload = (json.dumps(manifest, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    try:
        os.fchmod(fd, 0o600)
        os.write(fd, payload)
    finally:
        os.close(fd)
    return target


def render_manifest_summary_markdown(manifest: dict[str, Any]) -> str:
    curator = manifest.get("curator") or {}
    lines = [
        "## Curated wild manifest",
        "",
        f"- schema: `{manifest.get('schema')}`",
        f"- seed: `{manifest.get('seed')}`",
        f"- curator: `{curator.get('mode')}`"
        + (f" (`{curator.get('model')}` via `{curator.get('protocol')}`)" if curator.get("model") else ""),
        f"- curated slots: **{len(manifest.get('entries') or {})}**",
        "",
        "| slot | repo | commit | kind | verified ports | persistence | test_cmd |",
        "|---|---|---|---|---|---|---|",
    ]
    for key, entry in sorted((manifest.get("entries") or {}).items()):
        recipe = entry.get("setup_recipe") or {}
        facts = entry.get("verified_facts") or {}
        replay = entry.get("commit_replay") or {}
        ports_txt = ", ".join(str(p) for p in (facts.get("listening_ports") or []))
        persist_txt = "yes" if facts.get("has_persistence") else "no"
        test_txt = " ".join(replay.get("verified_test_cmd") or recipe.get("test_cmd") or []) or "-"
        lines.append(
            f"| `{key}` | `{entry.get('repo_full_name')}` | `{str(entry.get('commit_sha') or '')[:8]}` "
            f"| `{recipe.get('kind')}` | `{ports_txt}` | {persist_txt} | `{test_txt}` |"
        )
    skipped = manifest.get("skipped_candidates") or []
    if skipped:
        lines.extend(["", f"### Skipped candidates ({len(skipped)})", "", "| scope | repo | reason |", "|---|---|---|"])
        for item in skipped[:30]:
            reason_clean = str(item.get("reason") or "").replace("|", "/").replace("\n", " ")[:140]
            lines.append(f"| `{item.get('slot', '-')}` | `{item.get('repo', '-')}` | {reason_clean} |")
    return "\n".join(lines) + "\n"


def curate_wild_manifest(
    *,
    scenario_ids: list[str],
    repeat: int,
    seed: int | None = None,
    out_path: Path,
    curator_config: CuratorConfig | None = None,
    repo_urls: tuple[str, ...] = (),
    repo_pool: tuple[Path, ...] = (),
    github_query: str | None = None,
    cache_dir: Path | None = None,
    docker_ready: bool | None = None,
    fetcher: Callable[[str, dict[str, str], float], Any] | None = None,
    which: Callable[[str], str | None] = shutil.which,
    post: PostFn = _post_json,
) -> tuple[dict[str, Any], Path]:
    """Run Stage 1 curation and write a frozen `0600` `wild-manifest.json`.

    Verifies each candidate repository ONCE inside a single disposable sandbox
    across all still-needed scenario capabilities, then assigns verified repos
    across repeats so `r1..rN` remain distinct repositories without repeating
    redundant clones, recipe LLM calls, or multi-GB Docker image pulls.
    """
    base_seed = resolve_seed(seed)
    effective_docker = docker_engine_running(which=which) if docker_ready is None else bool(docker_ready)
    explicit_pool = bool(repo_urls or repo_pool)
    ordered_scenarios = list(dict.fromkeys(scenario_ids))
    repeat_count = max(1, int(repeat))

    def _discover_batch(batch_seed: int) -> tuple[list[WildRepoCandidate], dict[str, str]]:
        discover_kwargs: dict[str, Any] = {
            "seed": batch_seed,
            "repo_urls": repo_urls,
            "repo_pool": repo_pool,
            "github_query": github_query,
            "docker_ready": effective_docker,
            "cache_dir": cache_dir,
            "profile_count": 4 if not (explicit_pool or (github_query or "").strip()) else 1,
        }
        if fetcher is not None:
            discover_kwargs["fetcher"] = fetcher
        found = discover_candidates(**discover_kwargs)
        batch_rationales: dict[str, str] = {}
        if found and curator_config is not None and not explicit_pool:
            try:
                screened, batch_rationales = screen_candidates_with_llm(
                    found, config=curator_config, seed=batch_seed, post=post,
                )
                if screened:
                    found = screened
            except Exception as exc:
                print(
                    f"curator: screening warning ({type(exc).__name__}); continuing with discovered pool",
                    file=sys.stderr,
                )
        return found, batch_rationales

    candidates, rationales = _discover_batch(base_seed)
    if not candidates:
        raise CuratorError("no candidate repositories discovered for wild curation")

    entries: dict[str, dict[str, Any]] = {}
    skipped: list[dict[str, Any]] = []
    needed_reps: dict[str, list[int]] = {s: list(range(1, repeat_count + 1)) for s in ordered_scenarios}
    used_repos_by_scenario: dict[str, set[str]] = {s: set() for s in ordered_scenarios}
    verified_templates_by_scenario: dict[str, list[dict[str, Any]]] = {s: [] for s in ordered_scenarios}
    probed_repos: set[str] = set()

    def _remaining_scenarios() -> list[str]:
        return [s for s in ordered_scenarios if needed_reps[s]]

    def _process_pool(pool: list[WildRepoCandidate], pool_rationales: dict[str, str]) -> None:
        ordered = list(pool)
        if curator_config is None and not explicit_pool:
            random.Random(base_seed).shuffle(ordered)
        for cand in ordered:
            rem = _remaining_scenarios()
            if not rem:
                return
            if cand.full_name in probed_repos:
                continue
            target_scenarios = [s for s in rem if cand.full_name not in used_repos_by_scenario[s]]
            if not target_scenarios:
                continue
            probed_repos.add(cand.full_name)
            rep_for_seed = min(needed_reps[s][0] for s in target_scenarios)
            slot_seed = effective_repeat_seed(base_seed, rep_for_seed)
            print(
                f"curate probe ({','.join(target_scenarios)}): verifying {cand.full_name}...",
                file=sys.stderr,
            )
            proved_map, notes = probe_candidate_capabilities(
                cand,
                target_scenarios=target_scenarios,
                slot_seed=slot_seed,
                curator_config=curator_config,
                curator_rationale=pool_rationales.get(cand.full_name, ""),
                cache_dir=cache_dir,
                docker_ready=effective_docker,
                which=which,
                post=post,
            )
            if not proved_map:
                # Record one concise repo-level rejection when every requested scenario failed.
                first_reason = next(iter(notes.values()), "verification failed")
                skipped.append({
                    "slot": ",".join(target_scenarios),
                    "repo": cand.full_name,
                    "reason": first_reason,
                })
                print(
                    f"  rejected {cand.full_name}: {first_reason}",
                    file=sys.stderr,
                )
                continue

            assigned_labels: list[str] = []
            for s in target_scenarios:
                tmpl = proved_map.get(s)
                if tmpl is None:
                    reason = notes.get(s, "scenario proof did not pass")
                    skipped.append({"slot": s, "repo": cand.full_name, "reason": reason})
                    continue
                verified_templates_by_scenario[s].append(tmpl)
                if needed_reps[s]:
                    rep = needed_reps[s].pop(0)
                    slot_key = manifest_slot_key(s, rep)
                    slot_entry = json.loads(json.dumps(tmpl))
                    slot_entry["repeat"] = rep
                    slot_entry["slot_seed"] = effective_repeat_seed(base_seed, rep)
                    entries[slot_key] = slot_entry
                    used_repos_by_scenario[s].add(cand.full_name)
                    assigned_labels.append(slot_key)
            first_entry = next(iter(proved_map.values()))
            print(
                f"  verified {cand.full_name}@{first_entry['commit_sha'][:8]} "
                f"ports={first_entry['verified_facts']['listening_ports']} -> {', '.join(assigned_labels)}",
                file=sys.stderr,
            )

    _process_pool(candidates, rationales)

    # For dynamic GitHub discovery, allow 1 fresh discovery round if any slots remain
    # (for example, wild-commit-replay needing one more repo with local passing unit tests).
    if _remaining_scenarios() and not explicit_pool:
        try:
            extra_candidates, extra_rationales = _discover_batch(base_seed + 7919)
            fresh_extra = [c for c in extra_candidates if c.full_name not in probed_repos]
            if fresh_extra:
                _process_pool(fresh_extra, extra_rationales)
        except Exception as exc:
            print(
                f"curator: extra discovery round warning ({type(exc).__name__})",
                file=sys.stderr,
            )

    # For explicit small local pools (--repo-pool / --repo-url with fewer repos than repeat),
    # allow cycling verified templates across remaining repeats cleanly.
    if _remaining_scenarios() and explicit_pool:
        for s in ordered_scenarios:
            templates = verified_templates_by_scenario[s]
            idx = 0
            while needed_reps[s] and templates:
                rep = needed_reps[s].pop(0)
                slot_key = manifest_slot_key(s, rep)
                slot_entry = json.loads(json.dumps(templates[idx % len(templates)]))
                slot_entry["repeat"] = rep
                slot_entry["slot_seed"] = effective_repeat_seed(base_seed, rep)
                entries[slot_key] = slot_entry
                idx += 1

    manifest = {
        "schema": WILD_MANIFEST_SCHEMA,
        "created_at": utc_stamp(),
        "seed": base_seed,
        "curator": (
            curator_config.public_meta()
            if curator_config is not None
            else {"mode": "deterministic_neutral", "model": None, "protocol": None}
        ),
        "scenarios": ordered_scenarios,
        "repeat": repeat_count,
        "github_query": (github_query or "").strip() or None,
        "repo_urls": list(repo_urls),
        "repo_pool": [str(p) for p in repo_pool],
        "entries": entries,
        "skipped_candidates": skipped,
    }

    summary_target = Path(out_path).expanduser().resolve().parent / "wild-manifest-summary.md"
    summary_target.parent.mkdir(parents=True, exist_ok=True)
    summary_target.write_text(render_manifest_summary_markdown(manifest), encoding="utf-8")

    missing_slots = [
        manifest_slot_key(s, rep)
        for s in ordered_scenarios
        for rep in needed_reps[s]
    ]
    if missing_slots:
        raise CuratorError(
            f"failed to curate verified repositories for {len(missing_slots)} slot(s): "
            f"{', '.join(missing_slots[:6])} (probed {len(probed_repos)} candidate(s))"
        )

    written = write_wild_manifest(manifest, out_path)
    return manifest, written
