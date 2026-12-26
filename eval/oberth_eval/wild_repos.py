"""Dynamic complex GitHub repository discovery, admission, staging, and commit sampling.

Designed from first principles to eliminate hardcoded fixture repos, synthetic
toy generators, and implicit answer encoding from `oberth-eval`:

1. **Zero hardcoded repository catalog**: candidates are discovered dynamically
   from GitHub's repository Search API using structural complexity queries
   (multi-service compose/monorepo signals across languages, rotated by seed),
   or supplied explicitly via `--repo-url` / `--repo-pool`.
2. **Paired A/B reproducibility**: every arm (`native`, `oberth`)
   within one `(scenario, repeat)` resolves
   the exact same seed -> exact same `(repo_url, commit_sha)`, cloned once into
   a harness-private mirror cache and materialized into isolated clean checkouts.
3. **Repo-agnostic admission gate**: inspects what the cloned repository itself
   declares (`oberth.yaml`, `docker-compose*.yml`/`compose*.yml`, `Procfile`,
   `package.json`, `go.mod`, `pyproject.toml`, `Makefile`) and checks host
   toolchain availability + hard secret blockers before spending model tokens.
4. **Zero-prep black-box by default + optional `--pre-adopt`**:
   - Default (`pre_adopt=False`): hands every arm byte-identical clean clones
     (no pre-baked `oberth.yaml`), testing 100% authentic developer onboarding.
   - Optional (`pre_adopt=True`): on `oberth` arms only, generates a generic
     `oberth.yaml` strictly from discovered runtime declarations using
     `port: auto` with zero synthetic env tags or spoilers.
5. **Real Git history commit sampling**: for `wild-commit-replay`, inspects real
   non-merge commits in the cloned repo, checks out `commit^`, and extracts a
   scrubbed zero-spoiler task intent (paths, SHAs, and diff lines removed).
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
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Callable

GITHUB_SEARCH_API = "https://api.github.com/search/repositories"
USER_AGENT = "option-berth-eval-wild/1.0"

# Structural complexity search profiles (NEVER specific repo names!).
# Prioritize self-contained multi-service docker-compose stacks and self-hosted
# server applications across diverse languages (avoiding SDK/library-heavy topics).
DEFAULT_SEARCH_PROFILES: tuple[str, ...] = (
    'stars:>=100 archived:false fork:false size:200..40000 topic:docker-compose language:Go',
    'stars:>=100 archived:false fork:false size:200..40000 topic:docker-compose language:TypeScript',
    'stars:>=100 archived:false fork:false size:200..40000 topic:docker-compose language:Python',
    'stars:>=100 archived:false fork:false size:200..40000 topic:docker-compose language:JavaScript',
    'stars:>=150 archived:false fork:false size:200..40000 topic:self-hosted language:Go',
    'stars:>=150 archived:false fork:false size:200..40000 topic:self-hosted language:TypeScript',
    'stars:>=150 archived:false fork:false size:200..40000 topic:self-hosted language:Python',
    'stars:>=150 archived:false fork:false size:200..40000 topic:self-hosted language:Rust',
)

# Native-runnable structural search profiles selected automatically when the host
# has no running Docker Engine (still zero hardcoded repository names).
DEFAULT_NATIVE_SEARCH_PROFILES: tuple[str, ...] = (
    'stars:>=150 archived:false fork:false size:200..30000 topic:self-hosted language:Go',
    'stars:>=150 archived:false fork:false size:200..30000 topic:self-hosted language:TypeScript',
    'stars:>=150 archived:false fork:false size:200..30000 topic:self-hosted language:JavaScript',
    'stars:>=150 archived:false fork:false size:200..30000 topic:self-hosted language:Python',
    'stars:>=150 archived:false fork:false size:200..30000 topic:self-hosted language:Rust',
)

_SERVER_BIND_SIGNAL_RE = re.compile(
    r"(?:"
    r"ListenAndServe|net\.Listen\s*\(|http\.Serve\s*\(|gin\.Default|echo\.New|fiber\.New|"
    r"FastAPI\s*\(|Flask\s*\(|uvicorn\.run|aiohttp\.web|ThreadingHTTPServer|HTTPServer\s*\(|"
    r"createServer\s*\(|express\s*\(|fastify\s*\(|new\s+Hono\s*\(|Bun\.serve\s*\(|"
    r"axum::serve|TcpListener::bind|HttpServer::new"
    r")"
)


def docker_engine_running(
    *,
    which: Callable[[str], str | None] = shutil.which,
    timeout: float = 5.0,
) -> bool:
    """Return True iff the `docker` CLI exists AND can reach a running Docker Engine."""
    docker_bin = which("docker")
    if not docker_bin:
        return False
    try:
        proc = subprocess.run(
            [docker_bin, "info", "--format", "{{.ServerVersion}}"],
            capture_output=True,
            text=True,
            timeout=timeout,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return False
    return proc.returncode == 0 and bool((proc.stdout or "").strip())

_EXCLUDED_WALK_DIRS = frozenset({
    ".git", ".hg", ".svn", "node_modules", ".venv", "venv", "__pycache__",
    "dist", "build", "target", ".next", ".turbo", ".berth", ".runtime", "vendor",
})


def discover_compose_files(
    root: Path,
    *,
    max_depth: int = 3,
    max_results: int = 16,
) -> list[str]:
    """Return sorted relative POSIX paths to Docker Compose files up to `max_depth`."""
    resolved = Path(root)
    if not resolved.is_dir():
        return []
    found: list[tuple[int, str]] = []
    root_depth = len(resolved.parts)
    for dirpath, dirnames, filenames in os.walk(resolved):
        current = Path(dirpath)
        depth = len(current.parts) - root_depth
        dirnames[:] = sorted(
            d for d in dirnames
            if d not in _EXCLUDED_WALK_DIRS and not d.startswith(".")
        )
        if depth >= max_depth:
            dirnames[:] = []
        for fname in sorted(filenames):
            low = fname.lower()
            if not (low.endswith(".yml") or low.endswith(".yaml")):
                continue
            if "compose" not in low:
                continue
            full = current / fname
            if full.is_symlink():
                continue
            rel = full.relative_to(resolved).as_posix()
            found.append((depth, rel))
    found.sort(key=lambda item: (item[0], len(item[1]), item[1]))
    return [rel for _, rel in found[: max(1, int(max_results))]]

_CODE_EXTENSIONS = frozenset({
    ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".rs",
    ".java", ".kt", ".rb", ".php", ".cs", ".cpp", ".c", ".h", ".sql",
})

_NON_CODE_PREFIXES = (
    ".github/", "docs/", "doc/", "website/", "examples/", "scripts/ci",
)

_SECRET_VAR_RE = re.compile(
    r"(?:API_KEY|SECRET|TOKEN|PASSWORD|PRIVATE_KEY|CLIENT_SECRET|OAUTH|AWS_ACCESS|STRIPE_|OPENAI_|ANTHROPIC_)",
    re.I,
)

_COMPOSE_REQUIRED_ENV_RE = re.compile(r"\$\{([A-Z0-9_]+):\?([^}]*)\}")
_SHA_RE = re.compile(r"\b[0-9a-f]{7,40}\b")
_PATH_TOKEN_RE = re.compile(r"(?:[A-Za-z0-9_.-]+/)+[A-Za-z0-9_.-]+(?:\.[A-Za-z0-9]+)?")
_PR_REF_RE = re.compile(r"\s*\(#\d+\)\s*")
_NON_APP_REPO_RE = re.compile(
    r"(?:\bawesome[-_ ]|\btutorials?\b|\bleetcode\b|\binterview\b|\bcheatsheet\b|\broadmap\b|\bebook\b|\bcourse\b|\bhandbook\b)",
    re.I,
)
_PLACEHOLDER_TEST_RE = re.compile(
    r"(?:no test specified|not implemented|exit\s+1\b|^echo\b|^true$|^:$)",
    re.I,
)


def is_placeholder_test_script(script_text: str) -> bool:
    """Return True when a test script is an npm init stub or no-op placeholder."""
    cleaned = (script_text or "").strip()
    if not cleaned:
        return True
    if "no test specified" in cleaned.lower():
        return True
    if _PLACEHOLDER_TEST_RE.search(cleaned) and not any(
        tok in cleaned.lower()
        for tok in ("pytest", "jest", "vitest", "mocha", "ava", "tap", "node --test", "go test", "cargo test", "unittest", "rspec", "phpunit")
    ):
        return True
    return False


def validate_zero_spoiler_intent(
    intent: str,
    *,
    touched_files: tuple[str, ...] = (),
    commit_sha: str = "",
    parent_sha: str = "",
) -> tuple[bool, list[str]]:
    """Deterministic anti-spoiler guard for commit-replay task statements."""
    reasons: list[str] = []
    text = (intent or "").strip()
    if len(text) < 12:
        reasons.append("task statement is too short (<12 chars)")
    low = text.lower()
    if "oberth" in low or "option-berth" in low:
        reasons.append("mentions product name")
    if re.search(r"(?:^|\n)\s*(?:diff --git|\+\+\+ |--- |@@ )", text):
        reasons.append("contains raw diff markers")
    if re.search(r"#\d+\b", text):
        reasons.append("contains PR or issue reference (#N)")
    for sha in (commit_sha, parent_sha):
        s = (sha or "").strip().lower()
        if len(s) >= 7 and s[:7] in low:
            reasons.append(f"leaks commit SHA prefix {s[:7]}")
    for rel in touched_files:
        clean_rel = (rel or "").strip().lstrip("./")
        if not clean_rel:
            continue
        if clean_rel in text:
            reasons.append(f"leaks exact touched path {clean_rel!r}")
        elif "/" in clean_rel and Path(clean_rel).name in text and len(Path(clean_rel).name) >= 6:
            reasons.append(f"leaks touched filename {Path(clean_rel).name!r}")
    return not reasons, reasons


class RepoDiscoveryError(RuntimeError):
    """Raised when candidate GitHub repositories cannot be discovered or cloned."""


class RepoAdmissionError(RuntimeError):
    """Raised when no candidate repository passes bootability admission."""


@dataclasses.dataclass(frozen=True)
class WildRepoCandidate:
    kind: str  # "github" | "url" | "local"
    full_name: str
    clone_url: str
    default_branch: str = ""
    stars: int | None = None
    size_kb: int | None = None
    language: str | None = None
    license_spdx: str | None = None
    query_used: str = ""
    html_url: str = ""
    description: str = ""
    topics: tuple[str, ...] = ()


@dataclasses.dataclass(frozen=True)
class DiscoveredService:
    name: str
    source: str  # "oberth" | "compose" | "procfile" | "package.json" | "go" | "python"
    cmd: str
    cwd: str = "."
    port: int | None = None
    depends_on: tuple[str, ...] = ()
    health: str = ""


@dataclasses.dataclass(frozen=True)
class RepoTopology:
    file_count: int
    loc: int
    languages: tuple[str, ...]
    has_oberth_manifest: bool
    compose_files: tuple[str, ...]
    services: tuple[DiscoveredService, ...]
    required_tools: tuple[str, ...]
    missing_tools: tuple[str, ...]
    required_secret_vars: tuple[str, ...]
    detected_test_cmd: tuple[str, ...] = ()
    has_server_signal: bool = True

    def to_dict(self) -> dict[str, Any]:
        return {
            "file_count": self.file_count,
            "loc": self.loc,
            "languages": list(self.languages),
            "has_oberth_manifest": self.has_oberth_manifest,
            "compose_files": list(self.compose_files),
            "service_count": len(self.services),
            "services": [
                {
                    "name": s.name,
                    "source": s.source,
                    "cwd": s.cwd,
                    "port": s.port,
                    "depends_on": list(s.depends_on),
                    "health": s.health,
                }
                for s in self.services
            ],
            "required_tools": list(self.required_tools),
            "missing_tools": list(self.missing_tools),
            "required_secret_vars": list(self.required_secret_vars),
            "detected_test_cmd": list(self.detected_test_cmd),
            "has_server_signal": self.has_server_signal,
        }


@dataclasses.dataclass(frozen=True)
class AdmissionVerdict:
    admitted: bool
    reasons: tuple[str, ...]
    topology: RepoTopology


@dataclasses.dataclass(frozen=True)
class AcquiredRepo:
    candidate: WildRepoCandidate
    commit_sha: str
    root: Path
    topology: RepoTopology
    mode: str  # "zero-prep" | "pre-adopt"
    manifest_preexisted: bool
    skipped_candidates: tuple[dict[str, Any], ...] = ()

    def to_meta(self, *, seed: int) -> dict[str, Any]:
        return {
            "seed": int(seed),
            "source_kind": self.candidate.kind,
            "repo_full_name": self.candidate.full_name,
            "clone_url": self.candidate.clone_url,
            "html_url": self.candidate.html_url,
            "commit_sha": self.commit_sha,
            "stars": self.candidate.stars,
            "size_kb": self.candidate.size_kb,
            "language": self.candidate.language,
            "license_spdx": self.candidate.license_spdx,
            "query_used": self.candidate.query_used,
            "mode": self.mode,
            "manifest_preexisted": self.manifest_preexisted,
            "topology": self.topology.to_dict(),
            "skipped_candidates": list(self.skipped_candidates),
        }


@dataclasses.dataclass(frozen=True)
class SampledCommit:
    sha: str
    parent_sha: str
    raw_subject: str
    scrubbed_intent: str
    touched_files: tuple[str, ...]
    insertions: int
    deletions: int


def resolve_seed(seed: int | None) -> int:
    """Return explicit seed or draw a fresh positive 31-bit random seed."""
    if seed is not None:
        return int(seed)
    return secrets.randbelow(2_147_483_646) + 1


def effective_repeat_seed(base_seed: int, repeat: int) -> int:
    """Derive a per-repeat seed: identical across arms in one repeat, distinct across repeats."""
    return int(base_seed) + (max(1, int(repeat)) - 1) * 10007


_GITHUB_RETRY_STATUSES = frozenset({429, 500, 502, 503, 504})


def _http_get_json(url: str, headers: dict[str, str], timeout: float = 20.0) -> Any:
    req = urllib.request.Request(url, headers=headers, method="GET")
    last_exc: Exception | None = None
    for attempt in range(1, 4):
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return json.loads(resp.read().decode("utf-8", "replace"))
        except urllib.error.HTTPError as exc:
            with exc:
                body = exc.read(512).decode("utf-8", "replace")
                status = exc.code
            last_exc = RepoDiscoveryError(f"GitHub API HTTP {status}: {body.strip()}")
            if status in _GITHUB_RETRY_STATUSES and attempt < 3:
                time.sleep(1.5 * attempt)
                continue
            raise last_exc from exc
        except Exception as exc:
            last_exc = RepoDiscoveryError(f"GitHub API request failed: {exc}")
            if attempt < 3:
                time.sleep(1.5 * attempt)
                continue
            raise last_exc from exc
    assert last_exc is not None
    raise last_exc


def search_github_repos(
    *,
    seed: int,
    query: str | None = None,
    per_page: int = 30,
    max_pages: int = 2,
    profile_count: int = 1,
    token: str | None = None,
    docker_ready: bool | None = None,
    fetcher: Callable[[str, dict[str, str], float], Any] = _http_get_json,
) -> list[WildRepoCandidate]:
    """Dynamically query GitHub Search API for complex multi-service engineering repos.

    Zero hardcoded repository names: rotates across structural complexity search
    profiles (or honors caller-provided `--github-query`) and deterministically
    shuffles candidates by `seed` so each repeat/seed samples fresh repos.
    """
    rng = random.Random(int(seed))
    explicit_query = (query or "").strip()
    if explicit_query:
        queries = [explicit_query]
    else:
        if docker_ready is None:
            effective_docker_ready = docker_engine_running() if fetcher is _http_get_json else True
        else:
            effective_docker_ready = bool(docker_ready)
        profiles = list(DEFAULT_SEARCH_PROFILES if effective_docker_ready else DEFAULT_NATIVE_SEARCH_PROFILES)
        start_idx = rng.randrange(len(profiles))
        count = max(1, min(len(profiles), int(profile_count)))
        queries = [profiles[(start_idx + offset) % len(profiles)] for offset in range(count)]

    auth = (token or os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN") or "").strip()
    headers = {
        "Accept": "application/vnd.github+json",
        "User-Agent": USER_AGENT,
        "X-GitHub-Api-Version": "2022-11-28",
    }
    if auth:
        headers["Authorization"] = f"Bearer {auth}"

    sort_choice = rng.choice(("stars", "updated"))
    start_page = rng.randint(1, 3)
    candidates: list[WildRepoCandidate] = []
    seen: set[str] = set()

    for effective_query in queries:
        query_hits = 0
        for page_offset in range(max(1, int(max_pages))):
            page = start_page + page_offset
            params = urllib.parse.urlencode({
                "q": effective_query,
                "sort": sort_choice,
                "order": "desc",
                "per_page": min(100, max(5, int(per_page))),
                "page": page,
            })
            url = f"{GITHUB_SEARCH_API}?{params}"
            doc = fetcher(url, headers, 20.0)
            items = doc.get("items") if isinstance(doc, dict) else None
            if not isinstance(items, list) or not items:
                if page > 1 and query_hits == 0:
                    # Fall back to page 1 when the randomized page overshot small result sets.
                    fallback_params = urllib.parse.urlencode({
                        "q": effective_query,
                        "sort": sort_choice,
                        "order": "desc",
                        "per_page": min(100, max(5, int(per_page))),
                        "page": 1,
                    })
                    doc = fetcher(f"{GITHUB_SEARCH_API}?{fallback_params}", headers, 20.0)
                    items = doc.get("items") if isinstance(doc, dict) else None
                if not isinstance(items, list) or not items:
                    break

            for item in items:
                if not isinstance(item, dict):
                    continue
                if item.get("archived") or item.get("disabled") or item.get("fork"):
                    continue
                full_name = str(item.get("full_name") or "").strip()
                clone_url = str(item.get("clone_url") or "").strip()
                desc = str(item.get("description") or "").strip()
                if not full_name or not clone_url or full_name in seen:
                    continue
                if _NON_APP_REPO_RE.search(full_name) or _NON_APP_REPO_RE.search(desc):
                    continue
                seen.add(full_name)
                query_hits += 1
                lic = item.get("license")
                lic_spdx = str(lic.get("spdx_id") or "") if isinstance(lic, dict) else ""
                raw_topics = item.get("topics")
                topics = tuple(
                    str(t).strip() for t in (raw_topics if isinstance(raw_topics, list) else []) if str(t).strip()
                )[:12]
                candidates.append(WildRepoCandidate(
                    kind="github",
                    full_name=full_name,
                    clone_url=clone_url,
                    default_branch=str(item.get("default_branch") or ""),
                    stars=int(item["stargazers_count"]) if isinstance(item.get("stargazers_count"), int) else None,
                    size_kb=int(item["size"]) if isinstance(item.get("size"), int) else None,
                    language=str(item.get("language") or "") or None,
                    license_spdx=lic_spdx or None,
                    query_used=effective_query,
                    html_url=str(item.get("html_url") or ""),
                    description=desc[:240],
                    topics=topics,
                ))

    rng.shuffle(candidates)
    return candidates


def _name_from_url(url: str) -> str:
    cleaned = url.strip().rstrip("/")
    if cleaned.endswith(".git"):
        cleaned = cleaned[:-4]
    parts = [p for p in re.split(r"[/:]", cleaned) if p]
    if len(parts) >= 2:
        return f"{parts[-2]}/{parts[-1]}"
    return parts[-1] if parts else "repo"


def discover_candidates(
    *,
    seed: int,
    repo_urls: tuple[str, ...] = (),
    repo_pool: tuple[Path, ...] = (),
    github_query: str | None = None,
    docker_ready: bool | None = None,
    cache_dir: Path | None = None,
    profile_count: int = 1,
    fetcher: Callable[[str, dict[str, str], float], Any] = _http_get_json,
) -> list[WildRepoCandidate]:
    """Collect candidate repositories from explicit URLs, local pools, or dynamic GitHub search."""
    rng = random.Random(int(seed) ^ 0x5EED_CAFE)
    candidates: list[WildRepoCandidate] = []
    seen: set[str] = set()

    def _add(cand: WildRepoCandidate) -> None:
        key = cand.clone_url
        if key not in seen:
            seen.add(key)
            candidates.append(cand)

    for raw_url in repo_urls:
        url = raw_url.strip()
        if not url:
            continue
        _add(WildRepoCandidate(
            kind="url",
            full_name=_name_from_url(url),
            clone_url=url,
            html_url=url[:-4] if url.endswith(".git") else url,
        ))

    repo_markers = (".git", "oberth.yaml", "docker-compose.yml", "docker-compose.yaml",
                    "compose.yml", "compose.yaml", "package.json", "go.mod", "pyproject.toml", "Cargo.toml")
    for raw_entry in repo_pool:
        entry = Path(raw_entry).expanduser().resolve()
        if entry.is_file():
            for line in entry.read_text(encoding="utf-8", errors="replace").splitlines():
                stripped = line.strip()
                if not stripped or stripped.startswith("#"):
                    continue
                if stripped.startswith(("http://", "https://", "git@", "ssh://", "file://")):
                    _add(WildRepoCandidate(
                        kind="url",
                        full_name=_name_from_url(stripped),
                        clone_url=stripped,
                    ))
                else:
                    local_path = Path(stripped).expanduser().resolve()
                    if local_path.is_dir():
                        _add(WildRepoCandidate(
                            kind="local",
                            full_name=local_path.name,
                            clone_url=str(local_path),
                        ))
        elif entry.is_dir():
            if any((entry / m).exists() for m in repo_markers):
                _add(WildRepoCandidate(
                    kind="local",
                    full_name=entry.name,
                    clone_url=str(entry),
                ))
            else:
                for child in sorted(entry.iterdir()):
                    if child.is_dir() and not child.name.startswith("."):
                        if any((child / m).exists() for m in repo_markers):
                            resolved = child.resolve()
                            _add(WildRepoCandidate(
                                kind="local",
                                full_name=resolved.name,
                                clone_url=str(resolved),
                            ))

    if candidates:
        rng.shuffle(candidates)
        return candidates

    cache_file: Path | None = None
    if cache_dir is not None:
        cache_key = hashlib.sha256(
            f"seed={int(seed)}|q={(github_query or '').strip()}|docker={docker_ready}|p={int(profile_count)}".encode("utf-8")
        ).hexdigest()[:16]
        cache_file = Path(cache_dir) / f".search-cache-{cache_key}.json"
        if cache_file.is_file():
            try:
                raw_cached = json.loads(cache_file.read_text(encoding="utf-8"))
                if isinstance(raw_cached, list) and raw_cached:
                    out_cached: list[WildRepoCandidate] = []
                    for item in raw_cached:
                        if isinstance(item, dict):
                            item = dict(item)
                            if isinstance(item.get("topics"), list):
                                item["topics"] = tuple(item["topics"])
                            out_cached.append(WildRepoCandidate(**item))
                    if out_cached:
                        return out_cached
            except (OSError, TypeError, ValueError, json.JSONDecodeError):
                pass

    discovered = search_github_repos(
        seed=seed,
        query=github_query,
        profile_count=profile_count,
        docker_ready=docker_ready,
        fetcher=fetcher,
    )
    if cache_file is not None and discovered:
        try:
            cache_file.parent.mkdir(parents=True, exist_ok=True)
            tmp_file = cache_file.with_suffix(".tmp")
            tmp_file.write_text(
                json.dumps([dataclasses.asdict(c) for c in discovered], indent=2),
                encoding="utf-8",
            )
            os.replace(tmp_file, cache_file)
        except OSError:
            pass
    return discovered


# ------------------------------------------------------------------ Inspection


def _parse_compose_services(compose_path: Path) -> tuple[list[DiscoveredService], list[str]]:
    """Stdlib-only structural parser for Docker Compose top-level services, ports, depends_on, required env."""
    text = compose_path.read_text(encoding="utf-8", errors="replace")
    required_secrets: list[str] = []
    for match in _COMPOSE_REQUIRED_ENV_RE.finditer(text):
        var_name = match.group(1)
        if _SECRET_VAR_RE.search(var_name) and var_name not in required_secrets:
            required_secrets.append(var_name)

    services: list[DiscoveredService] = []
    lines = text.splitlines()
    in_services = False
    services_indent = -1
    cur_name: str | None = None
    cur_indent = -1
    cur_section: str | None = None
    cur_port: int | None = None
    cur_deps: list[str] = []
    cur_health = ""

    def _flush() -> None:
        nonlocal cur_name, cur_port, cur_deps, cur_health
        if cur_name:
            rel_compose = compose_path.name
            services.append(DiscoveredService(
                name=cur_name,
                source="compose",
                cmd=f"docker compose -f {rel_compose} up {cur_name}",
                cwd=".",
                port=cur_port,
                depends_on=tuple(dict.fromkeys(cur_deps)),
                health=cur_health,
            ))
        cur_name = None
        cur_port = None
        cur_deps = []
        cur_health = ""

    for raw in lines:
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw) - len(raw.lstrip(" "))
        if not in_services:
            if stripped == "services:":
                in_services = True
                services_indent = indent
            continue
        if indent <= services_indent and not stripped.startswith("-"):
            _flush()
            in_services = False
            continue
        if cur_indent < 0:
            if stripped.endswith(":") and not stripped.startswith("-"):
                cur_indent = indent
                cur_name = stripped[:-1].strip().strip("'\"")
                cur_section = None
            continue
        if indent == cur_indent and stripped.endswith(":") and not stripped.startswith("-"):
            _flush()
            cur_name = stripped[:-1].strip().strip("'\"")
            cur_section = None
            continue
        if cur_name is None:
            continue
        if indent == cur_indent + 2 or (indent > cur_indent and stripped.endswith(":") and not stripped.startswith("-")):
            key = stripped.split(":", 1)[0].strip()
            if key in ("ports", "depends_on", "healthcheck", "environment", "image", "build", "command"):
                cur_section = key
                rest = stripped.split(":", 1)[1].strip() if ":" in stripped else ""
                if key == "depends_on" and rest.startswith("[") and rest.endswith("]"):
                    for tok in rest[1:-1].split(","):
                        dep = tok.strip().strip("'\"")
                        if dep:
                            cur_deps.append(dep)
                continue
        if cur_section == "ports" and stripped.startswith("-") and cur_port is None:
            val = stripped[1:].strip().strip("'\"")
            # Match "8080:8080", "127.0.0.1:8080:80", "${PORT:-3000}:3000"
            m = re.search(r"(?:^|:)(\d{2,5})(?::\d{2,5})?(?:/tcp|/udp)?$", val)
            if m:
                port_num = int(m.group(1))
                if 1 <= port_num <= 65535:
                    cur_port = port_num
        elif cur_section == "depends_on":
            if stripped.startswith("-"):
                dep = stripped[1:].strip().strip("'\"")
                if dep:
                    cur_deps.append(dep)
            elif stripped.endswith(":"):
                dep = stripped[:-1].strip().strip("'\"")
                if dep and dep not in ("condition", "restart", "required"):
                    cur_deps.append(dep)
        elif cur_section == "healthcheck" and not cur_health:
            if "http" in stripped and "/health" in stripped:
                cur_health = "/health"

    _flush()
    return services, required_secrets


def _parse_oberth_manifest_services(manifest_path: Path) -> list[DiscoveredService]:
    """Lightweight stdlib parser extracting declared services from an existing oberth.yaml."""
    text = manifest_path.read_text(encoding="utf-8", errors="replace")
    services: list[DiscoveredService] = []
    in_services = False
    cur: dict[str, Any] | None = None

    def _flush() -> None:
        nonlocal cur
        if cur and cur.get("name"):
            port_val = cur.get("port")
            port_int = int(port_val) if isinstance(port_val, str) and port_val.isdigit() else None
            services.append(DiscoveredService(
                name=str(cur["name"]),
                source="oberth",
                cmd=str(cur.get("cmd") or ""),
                cwd=str(cur.get("cwd") or "."),
                port=port_int,
                depends_on=tuple(cur.get("depends_on") or ()),
                health=str(cur.get("health") or ""),
            ))
        cur = None

    for raw in text.splitlines():
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw) - len(raw.lstrip(" "))
        if indent == 0 and stripped.endswith(":"):
            _flush()
            in_services = stripped == "services:"
            continue
        if not in_services:
            continue
        if stripped.startswith("- name:"):
            _flush()
            cur = {"name": stripped.split(":", 1)[1].strip().strip("'\"")}
            continue
        if cur is None or ":" not in stripped:
            continue
        key, val = stripped.split(":", 1)
        key = key.strip()
        val = val.strip().strip("'\"")
        if key in ("cmd", "cwd", "port", "health"):
            cur[key] = val
        elif key == "depends_on" and val.startswith("[") and val.endswith("]"):
            cur["depends_on"] = [p.strip().strip("'\"") for p in val[1:-1].split(",") if p.strip()]
    _flush()
    return services


def _parse_procfile_services(procfile_path: Path) -> list[DiscoveredService]:
    services: list[DiscoveredService] = []
    for line in procfile_path.read_text(encoding="utf-8", errors="replace").splitlines():
        stripped = line.strip()
        if not stripped or stripped.startswith("#") or ":" not in stripped:
            continue
        name, cmd = stripped.split(":", 1)
        name, cmd = name.strip(), cmd.strip()
        if name and cmd:
            services.append(DiscoveredService(name=name, source="procfile", cmd=cmd))
    return services


def _parse_package_json_services(root: Path) -> tuple[list[DiscoveredService], tuple[str, ...]]:
    pkg_path = root / "package.json"
    if not pkg_path.is_file():
        return [], ()
    try:
        doc = json.loads(pkg_path.read_text(encoding="utf-8", errors="replace"))
    except json.JSONDecodeError:
        return [], ()
    if not isinstance(doc, dict):
        return [], ()
    scripts = doc.get("scripts") if isinstance(doc.get("scripts"), dict) else {}
    runner = "pnpm" if (root / "pnpm-lock.yaml").is_file() else (
        "yarn" if (root / "yarn.lock").is_file() else "npm"
    )
    services: list[DiscoveredService] = []
    for script_name in ("dev", "start", "serve", "start:dev"):
        if isinstance(scripts.get(script_name), str) and scripts[script_name].strip():
            cmd = f"{runner} run {script_name}" if runner == "npm" else f"{runner} {script_name}"
            services.append(DiscoveredService(name=script_name, source="package.json", cmd=cmd))
            break
    test_cmd: tuple[str, ...] = ()
    raw_test_script = scripts.get("test")
    if isinstance(raw_test_script, str) and not is_placeholder_test_script(raw_test_script):
        test_cmd = (runner, "test") if runner != "npm" else ("npm", "test", "--", "--watchAll=false")
    return services, test_cmd


def _dir_has_go_main(directory: Path) -> bool:
    for go_file in sorted(directory.glob("*.go")):
        if go_file.name.endswith("_test.go"):
            continue
        try:
            head = go_file.read_text(encoding="utf-8", errors="replace")[:4096]
        except OSError:
            continue
        if re.search(r"(?m)^\s*package\s+main\b", head):
            return True
    return False


def _parse_go_cmd_services(root: Path) -> tuple[list[DiscoveredService], tuple[str, ...]]:
    if not (root / "go.mod").is_file():
        return [], ()
    services: list[DiscoveredService] = []
    cmd_dir = root / "cmd"
    if cmd_dir.is_dir():
        for child in sorted(cmd_dir.iterdir()):
            if child.is_dir() and _dir_has_go_main(child):
                services.append(DiscoveredService(
                    name=child.name,
                    source="go",
                    cmd=f"go run ./cmd/{child.name}",
                ))
    if not services and _dir_has_go_main(root):
        services.append(DiscoveredService(
            name=root.name or "app",
            source="go",
            cmd="go run .",
        ))
    return services, ("go", "test", "./...")


def _parse_cargo_services(root: Path) -> list[DiscoveredService]:
    if not (root / "Cargo.toml").is_file():
        return []
    services: list[DiscoveredService] = []
    if (root / "src" / "main.rs").is_file():
        services.append(DiscoveredService(
            name=root.name or "app",
            source="cargo",
            cmd="cargo run",
        ))
    return services


def _parse_makefile_services(root: Path) -> list[DiscoveredService]:
    for mf_name in ("Makefile", "makefile", "GNUmakefile"):
        mf = root / mf_name
        if not mf.is_file():
            continue
        text = mf.read_text(encoding="utf-8", errors="replace")
        for target in ("dev", "serve", "run", "start"):
            if re.search(rf"(?m)^{target}\s*:", text):
                return [DiscoveredService(name=target, source="makefile", cmd=f"make {target}")]
    return []


def inspect_repo_runtime(
    root: Path,
    *,
    which: Callable[[str], str | None] = shutil.which,
    docker_ready: bool | None = None,
) -> RepoTopology:
    """Inspect a repository's real runtime declarations without repo-specific hardcoding."""
    root = Path(root).resolve()
    file_count = 0
    loc = 0
    ext_counts: dict[str, int] = {}
    code_server_signal = False
    scanned_for_server_signal = 0
    ext_to_lang = {
        ".go": "Go", ".py": "Python", ".ts": "TypeScript", ".tsx": "TypeScript",
        ".js": "JavaScript", ".jsx": "JavaScript", ".mjs": "JavaScript",
        ".rs": "Rust", ".java": "Java", ".rb": "Ruby", ".php": "PHP",
    }

    for current, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in _EXCLUDED_WALK_DIRS)
        for name in filenames:
            path = Path(current) / name
            if not path.is_file() or path.is_symlink():
                continue
            file_count += 1
            ext = path.suffix.lower()
            if ext in ext_to_lang:
                lang = ext_to_lang[ext]
                ext_counts[lang] = ext_counts.get(lang, 0) + 1
                try:
                    data = path.read_bytes()
                    if len(data) <= 512_000 and b"\x00" not in data[:1024]:
                        loc += data.count(b"\n") + (1 if data and not data.endswith(b"\n") else 0)
                        if not code_server_signal and scanned_for_server_signal < 120:
                            scanned_for_server_signal += 1
                            if _SERVER_BIND_SIGNAL_RE.search(data[:65536].decode("utf-8", "ignore")):
                                code_server_signal = True
                except OSError:
                    pass

    languages = tuple(lang for lang, _ in sorted(ext_counts.items(), key=lambda kv: (-kv[1], kv[0])))

    manifest_path = root / "oberth.yaml"
    has_manifest = manifest_path.is_file()

    compose_names = ("docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml")
    compose_files = tuple(name for name in compose_names if (root / name).is_file())

    if docker_ready is not None:
        docker_is_ready = bool(docker_ready)
    elif which is shutil.which:
        docker_is_ready = docker_engine_running(which=which)
    else:
        docker_is_ready = which("docker") is not None

    oberth_services: list[DiscoveredService] = (
        _parse_oberth_manifest_services(manifest_path) if has_manifest else []
    )
    compose_services: list[DiscoveredService] = []
    required_secrets: list[str] = []
    detected_test_cmd: tuple[str, ...] = ()

    for cname in compose_files:
        c_svcs, c_secrets = _parse_compose_services(root / cname)
        compose_services.extend(c_svcs)
        for s in c_secrets:
            if s not in required_secrets:
                required_secrets.append(s)

    native_services: list[DiscoveredService] = []
    for pf in ("Procfile.dev", "Procfile"):
        if not native_services and (root / pf).is_file():
            native_services.extend(_parse_procfile_services(root / pf))

    pkg_svcs, pkg_test = _parse_package_json_services(root)
    if not native_services:
        native_services.extend(pkg_svcs)
    if pkg_test:
        detected_test_cmd = pkg_test

    go_svcs, go_test = _parse_go_cmd_services(root)
    if not native_services:
        native_services.extend(go_svcs)
    if not native_services:
        native_services.extend(_parse_cargo_services(root))
    if not native_services:
        native_services.extend(_parse_makefile_services(root))
    if go_test and not detected_test_cmd:
        detected_test_cmd = go_test

    if (root / "pyproject.toml").is_file() and not detected_test_cmd:
        detected_test_cmd = ("pytest",)
    elif (root / "Cargo.toml").is_file() and not detected_test_cmd:
        detected_test_cmd = ("cargo", "test")

    # Selection priority:
    # 1. Repository's own oberth.yaml manifest (authoritative).
    # 2. Compose services when a real Docker Engine is reachable.
    # 3. Native runtime entrypoints (allows repos with optional compose files to run natively).
    # 4. Compose services without Docker Engine (retained so admission fails closed on docker-engine).
    if has_manifest:
        services = oberth_services
    elif compose_services and docker_is_ready:
        services = compose_services
    elif native_services:
        services = native_services
    else:
        services = compose_services

    uses_docker = any(
        s.source == "compose" or (s.source == "oberth" and "docker" in s.cmd.lower().split())
        for s in services
    )
    required_tools: list[str] = []
    if uses_docker:
        required_tools.append("docker")
    if (root / "go.mod").is_file():
        required_tools.append("go")
    if (root / "package.json").is_file():
        if (root / "pnpm-lock.yaml").is_file():
            required_tools.append("pnpm")
        elif (root / "yarn.lock").is_file():
            required_tools.append("yarn")
        else:
            required_tools.append("npm")
    if (root / "Cargo.toml").is_file():
        required_tools.append("cargo")
    if (root / "pyproject.toml").is_file() or (root / "requirements.txt").is_file():
        required_tools.append("python3")
    if any(s.source == "makefile" for s in services):
        required_tools.append("make")
    required_tools = list(dict.fromkeys(required_tools))
    missing_tools: list[str] = []
    for tool in required_tools:
        if which(tool) is None:
            missing_tools.append(tool)
        elif tool == "docker" and not docker_is_ready:
            missing_tools.append("docker-engine")

    has_declarative_server = bool(
        has_manifest
        or any(s.source in ("oberth", "compose", "procfile", "package.json") for s in services)
    )
    has_server_signal = has_declarative_server or code_server_signal

    return RepoTopology(
        file_count=file_count,
        loc=loc,
        languages=languages,
        has_oberth_manifest=has_manifest,
        compose_files=compose_files,
        services=tuple(services),
        required_tools=tuple(required_tools),
        missing_tools=tuple(missing_tools),
        required_secret_vars=tuple(required_secrets),
        detected_test_cmd=detected_test_cmd,
        has_server_signal=has_server_signal,
    )


def evaluate_admission(
    topology: RepoTopology,
    *,
    require_multiple_services: bool = False,
    min_files: int = 3,
    allow_missing_secrets: bool = False,
) -> AdmissionVerdict:
    """Repo-agnostic admission gate checking bootability prerequisites."""
    reasons: list[str] = []
    if topology.file_count < min_files:
        reasons.append(f"too few files ({topology.file_count} < {min_files})")
    if not topology.services:
        reasons.append("no runnable service declarations found (oberth.yaml, compose, Procfile, package.json, cmd/*)")
    elif not topology.has_server_signal:
        reasons.append("no network/server listener primitives detected (appears to be a CLI or library, not a server)")
    if require_multiple_services and len(topology.services) < 2:
        reasons.append(f"fewer than 2 declared services ({len(topology.services)})")
    if topology.missing_tools:
        reasons.append("missing host toolchains: " + ", ".join(topology.missing_tools))
    if topology.required_secret_vars and not allow_missing_secrets:
        reasons.append("hard-required secret env vars without defaults: " + ", ".join(topology.required_secret_vars))
    return AdmissionVerdict(
        admitted=not reasons,
        reasons=tuple(reasons),
        topology=topology,
    )


def adopt_manifest_from_topology(root: Path, project_name: str, topology: RepoTopology) -> Path | None:
    """Generate a generic, zero-spoiler `oberth.yaml` from real repo declarations (`--pre-adopt`).

    Never touches an existing `oberth.yaml`. Never injects synthetic env tags or
    hardcoded repo knowledge. Always uses `port: auto` for port-declaring services.
    """
    target = root / "oberth.yaml"
    if target.exists() or not topology.services:
        return None
    safe_name = re.sub(r"[^a-zA-Z0-9._-]+", "-", project_name).strip("-") or "workspace"
    lines = [f"name: {safe_name}", "", "services:"]
    known_names = {s.name for s in topology.services}
    for svc in topology.services:
        if not svc.cmd:
            continue
        lines.append(f"  - name: {svc.name}")
        if svc.cwd and svc.cwd != ".":
            lines.append(f"    cwd: {svc.cwd}")
        lines.append(f"    cmd: {json.dumps(svc.cmd)}")
        if svc.port is not None:
            lines.append("    port: auto")
        if svc.health:
            lines.append(f"    health: {svc.health}")
        deps = [d for d in svc.depends_on if d in known_names and d != svc.name]
        if deps:
            lines.append("    depends_on: [" + ", ".join(deps) + "]")
    if len(lines) <= 3:
        return None
    target.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return target


# ------------------------------------------------------------ Clone & Staging


def _run_git(args: list[str], *, cwd: Path | None = None, timeout: float = 180.0) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", "-c", "safe.directory=*", *args],
        cwd=str(cwd) if cwd is not None else None,
        capture_output=True,
        text=True,
        timeout=timeout,
        env={**os.environ, "GIT_TERMINAL_PROMPT": "0"},
    )


def _clone_to(url_or_path: str, dst: Path, *, depth: int = 1) -> str:
    dst.parent.mkdir(parents=True, exist_ok=True)
    src_path = Path(url_or_path)
    is_local_git = src_path.is_dir() and (src_path / ".git").exists()
    is_local_plain = src_path.is_dir() and not is_local_git

    if is_local_plain:
        shutil.copytree(
            src_path,
            dst,
            ignore=shutil.ignore_patterns(".git", "__pycache__", "node_modules", ".berth", ".runtime"),
        )
        _run_git(["init", "-q"], cwd=dst)
        _run_git(["add", "-A"], cwd=dst)
        _run_git(
            ["-c", "user.name=oberth-eval", "-c", "user.email=eval@example.invalid",
             "commit", "-q", "-m", "workspace snapshot"],
            cwd=dst,
        )
    else:
        clone_src = f"file://{src_path.resolve()}" if is_local_git else url_or_path
        args = ["clone", "--quiet", "--no-tags"]
        if depth > 0 and not is_local_git:
            args.extend(["--depth", str(depth)])
        args.extend([clone_src, str(dst)])
        proc = _run_git(args, timeout=240.0)
        if proc.returncode != 0:
            raise RepoDiscoveryError(f"git clone {url_or_path} failed: {(proc.stderr or proc.stdout).strip()[-400:]}")

    head = _run_git(["rev-parse", "HEAD"], cwd=dst)
    if head.returncode != 0:
        raise RepoDiscoveryError(f"git rev-parse HEAD failed in {dst}: {head.stderr.strip()}")
    return head.stdout.strip()


def clone_pinned_commit(
    url_or_path: str,
    commit_sha: str,
    dst: Path,
    *,
    depth: int = 1,
    cache_dir: Path | None = None,
) -> str:
    """Clone a fresh clean checkout pinned to an exact `commit_sha` (using mirror cache when set)."""
    if dst.exists():
        shutil.rmtree(dst)
    cache_key = hashlib.sha256(f"{url_or_path}|sha={commit_sha}|d={depth}".encode("utf-8")).hexdigest()[:12]
    if cache_dir is not None:
        mirror = Path(cache_dir) / f"pinned-{cache_key}"
        if not (mirror / ".git").exists():
            if mirror.exists():
                shutil.rmtree(mirror)
            _clone_pinned_fresh(url_or_path, commit_sha, mirror, depth=depth)
        _clone_to(str(mirror), dst, depth=0)
        if commit_sha:
            co = _run_git(["checkout", "--quiet", "--detach", commit_sha], cwd=dst)
            if co.returncode != 0:
                raise RepoDiscoveryError(f"git checkout {commit_sha} failed in {dst}: {co.stderr.strip()}")
        head = _run_git(["rev-parse", "HEAD"], cwd=dst)
        return head.stdout.strip()
    return _clone_pinned_fresh(url_or_path, commit_sha, dst, depth=depth)


def _clone_pinned_fresh(url_or_path: str, commit_sha: str, dst: Path, *, depth: int = 1) -> str:
    head = _clone_to(url_or_path, dst, depth=depth)
    if not commit_sha or head == commit_sha:
        return head
    co = _run_git(["checkout", "--quiet", "--detach", commit_sha], cwd=dst)
    if co.returncode == 0:
        return _run_git(["rev-parse", "HEAD"], cwd=dst).stdout.strip()
    # Fetch specific commit when shallow default branch moved past pinned SHA.
    fetch_args = ["fetch", "--quiet", "origin", commit_sha]
    if depth > 0:
        fetch_args = ["fetch", "--quiet", "--depth", str(max(1, int(depth))), "origin", commit_sha]
    fetched = _run_git(fetch_args, cwd=dst, timeout=240.0)
    if fetched.returncode != 0:
        # Unshallow fallback for remotes that disallow fetching arbitrary SHA with --depth.
        _run_git(["fetch", "--quiet", "--unshallow"], cwd=dst, timeout=240.0)
    co2 = _run_git(["checkout", "--quiet", "--detach", commit_sha], cwd=dst)
    if co2.returncode != 0:
        raise RepoDiscoveryError(
            f"cannot check out pinned commit {commit_sha} from {url_or_path}: {co2.stderr.strip()}"
        )
    return _run_git(["rev-parse", "HEAD"], cwd=dst).stdout.strip()


def acquire_validated_repo(
    *,
    seed: int,
    workspace_dir: Path,
    arm_has_product: bool,
    pre_adopt: bool = False,
    repo_urls: tuple[str, ...] = (),
    repo_pool: tuple[Path, ...] = (),
    github_query: str | None = None,
    cache_dir: Path | None = None,
    clone_depth: int = 1,
    require_multiple_services: bool = False,
    max_attempts: int = 20,
    validator: Callable[[AcquiredRepo], tuple[bool, str, Any]] | None = None,
    docker_ready: bool | None = None,
    fetcher: Callable[[str, dict[str, str], float], Any] = _http_get_json,
    which: Callable[[str], str | None] = shutil.which,
) -> tuple[AcquiredRepo, Any]:
    """Discover, clone (with optional shared mirror cache), admit, validate, and stage a real repo."""
    effective_docker_ready = docker_ready
    if effective_docker_ready is None and which is shutil.which:
        effective_docker_ready = docker_engine_running(which=which)

    candidates = discover_candidates(
        seed=seed,
        repo_urls=repo_urls,
        repo_pool=repo_pool,
        github_query=github_query,
        docker_ready=effective_docker_ready,
        cache_dir=cache_dir,
        fetcher=fetcher,
    )
    if not candidates:
        raise RepoDiscoveryError("no candidate repositories found from configured source/GitHub search")

    skipped: list[dict[str, Any]] = []
    for cand in candidates[:max(1, int(max_attempts))]:
        slug = re.sub(r"[^a-zA-Z0-9._-]+", "-", cand.full_name).strip("-") or "repo"
        cache_key = hashlib.sha256(f"{cand.clone_url}|d={clone_depth}".encode("utf-8")).hexdigest()[:12]
        dst = workspace_dir / slug
        if dst.exists():
            shutil.rmtree(dst)

        try:
            if cache_dir is not None:
                mirror = cache_dir / f"{slug}-{cache_key}"
                if not (mirror / ".git").exists():
                    if mirror.exists():
                        shutil.rmtree(mirror)
                    _clone_to(cand.clone_url, mirror, depth=clone_depth)
                commit_sha = _clone_to(str(mirror), dst, depth=0)
            else:
                commit_sha = _clone_to(cand.clone_url, dst, depth=clone_depth)
        except RepoDiscoveryError as exc:
            skipped.append({"repo": cand.full_name, "reason": str(exc)})
            if dst.exists():
                shutil.rmtree(dst, ignore_errors=True)
            continue

        topology = inspect_repo_runtime(dst, which=which, docker_ready=effective_docker_ready)
        verdict = evaluate_admission(
            topology,
            require_multiple_services=require_multiple_services,
        )
        if not verdict.admitted:
            skipped.append({"repo": cand.full_name, "commit_sha": commit_sha, "reasons": list(verdict.reasons)})
            shutil.rmtree(dst, ignore_errors=True)
            continue

        manifest_preexisted = topology.has_oberth_manifest
        mode = "pre-adopt" if pre_adopt else "zero-prep"
        if pre_adopt and arm_has_product and not manifest_preexisted:
            adopted = adopt_manifest_from_topology(dst, slug, topology)
            if adopted is not None:
                _run_git(["add", "oberth.yaml"], cwd=dst)
                _run_git(
                    ["-c", "user.name=oberth-eval", "-c", "user.email=eval@example.invalid",
                     "commit", "-q", "-m", "chore: adopt oberth manifest"],
                    cwd=dst,
                )
                topology = inspect_repo_runtime(dst, which=which, docker_ready=effective_docker_ready)

        acquired = AcquiredRepo(
            candidate=cand,
            commit_sha=commit_sha,
            root=dst,
            topology=topology,
            mode=mode,
            manifest_preexisted=manifest_preexisted,
            skipped_candidates=tuple(skipped),
        )

        if validator is not None:
            ok, reason, payload = validator(acquired)
            if not ok:
                skipped.append({
                    "repo": cand.full_name,
                    "commit_sha": commit_sha,
                    "reasons": [reason or "failed scenario precondition validation"],
                })
                shutil.rmtree(dst, ignore_errors=True)
                continue
            return acquired, payload

        return acquired, None

    summary = "; ".join(f"{s['repo']}: {s.get('reasons') or s.get('reason')}" for s in skipped)
    raise RepoAdmissionError(f"no candidate repository passed admission ({len(skipped)} tried): {summary}")


def acquire_admitted_repo(
    *,
    seed: int,
    workspace_dir: Path,
    arm_has_product: bool,
    pre_adopt: bool = False,
    repo_urls: tuple[str, ...] = (),
    repo_pool: tuple[Path, ...] = (),
    github_query: str | None = None,
    cache_dir: Path | None = None,
    clone_depth: int = 1,
    require_multiple_services: bool = False,
    max_attempts: int = 20,
    docker_ready: bool | None = None,
    fetcher: Callable[[str, dict[str, str], float], Any] = _http_get_json,
    which: Callable[[str], str | None] = shutil.which,
) -> AcquiredRepo:
    """Discover, clone (with optional shared mirror cache), admit, and stage a real repo."""
    acquired, _ = acquire_validated_repo(
        seed=seed,
        workspace_dir=workspace_dir,
        arm_has_product=arm_has_product,
        pre_adopt=pre_adopt,
        repo_urls=repo_urls,
        repo_pool=repo_pool,
        github_query=github_query,
        cache_dir=cache_dir,
        clone_depth=clone_depth,
        require_multiple_services=require_multiple_services,
        max_attempts=max_attempts,
        validator=None,
        docker_ready=docker_ready,
        fetcher=fetcher,
        which=which,
    )
    return acquired


# --------------------------------------------------- Real Commit History Replay


def scrub_commit_intent(subject: str, body: str = "") -> str:
    """Convert a real git commit message into a zero-spoiler user task statement.

    Strips file paths, commit SHAs, PR numbers, and diff-looking lines so the
    agent receives authentic engineering intent without answer leakage.
    """
    lines: list[str] = []
    for raw in [subject, *body.splitlines()[:6]]:
        cleaned = raw.strip()
        if not cleaned:
            continue
        if cleaned.startswith(("Signed-off-by:", "Co-authored-by:", "Reviewed-by:", "Fixes #", "Closes #", "diff --git", "+++", "---", "@@")):
            continue
        cleaned = _PR_REF_RE.sub(" ", cleaned)
        cleaned = _SHA_RE.sub("", cleaned)
        cleaned = _PATH_TOKEN_RE.sub("the relevant module", cleaned)
        cleaned = re.sub(r"\s{2,}", " ", cleaned).strip()
        if cleaned and cleaned not in lines:
            lines.append(cleaned)
    return "\n".join(lines[:3]) or "Fix the regression described by the failing behavior and verify the affected service."


def sample_replay_commit(root: Path, *, seed: int, max_commits: int = 20) -> SampledCommit | None:
    """Sample one real non-merge code commit from `root`'s git history and check out its parent."""
    log_proc = _run_git(
        ["log", "--no-merges", f"-n{max(2, int(max_commits))}", "--format=%H%x1f%P%x1f%s%x1f%b%x1e"],
        cwd=root,
    )
    if log_proc.returncode != 0:
        return None

    eligible: list[SampledCommit] = []
    for entry in log_proc.stdout.split("\x1e"):
        entry = entry.strip()
        if not entry:
            continue
        parts = entry.split("\x1f")
        if len(parts) < 3:
            continue
        sha = parts[0].strip()
        parents = parts[1].strip().split()
        subject = parts[2].strip()
        body = parts[3].strip() if len(parts) > 3 else ""
        if len(parents) != 1 or not sha:
            continue
        parent_sha = parents[0]

        stat = _run_git(["diff", "--numstat", parent_sha, sha], cwd=root)
        if stat.returncode != 0:
            continue
        touched: list[str] = []
        ins_total = 0
        del_total = 0
        code_files = 0
        for line in stat.stdout.splitlines():
            cols = line.split("\t")
            if len(cols) != 3:
                continue
            a, d, path = cols
            if a == "-" or d == "-":
                continue
            ins_total += int(a)
            del_total += int(d)
            touched.append(path)
            if not path.startswith(_NON_CODE_PREFIXES) and Path(path).suffix.lower() in _CODE_EXTENSIONS:
                code_files += 1

        if code_files == 0 or len(touched) > 12 or (ins_total + del_total) > 400 or (ins_total + del_total) < 2:
            continue

        eligible.append(SampledCommit(
            sha=sha,
            parent_sha=parent_sha,
            raw_subject=subject,
            scrubbed_intent=scrub_commit_intent(subject, body),
            touched_files=tuple(touched),
            insertions=ins_total,
            deletions=del_total,
        ))

    if not eligible:
        return None

    rng = random.Random(int(seed) ^ 0xC0DE_1234)
    chosen = eligible[rng.randrange(len(eligible))]
    checkout = _run_git(["checkout", "--quiet", "--detach", chosen.parent_sha], cwd=root)
    if checkout.returncode != 0:
        return None
    return chosen
