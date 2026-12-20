"""Seeded procedural multi-archetype repo generator and pluggable base-repo pool.

Eliminates single-fixture overfitting in `oberth-eval` by generating distinct,
realistic polyglot-shape repositories per run seed (or sampling from a
caller-supplied pool of local repositories) while keeping A/B comparisons
across arms strictly reproducible:

* Every arm (`native`, `oberth`, `oberth+attn`, `oberth-mcp`, `oberth-mcp+attn`)
  within one `(scenario, repeat)` receives the exact same seed, so they operate
  on the exact same generated repository and fault topology.
* Different seeds (and different `--repeat` iterations) sample distinct
  business domains, service naming conventions, DAG depths, decoy services,
  schema fields, error codes, and architectural archetypes — preventing both
  static-rule overfitting and model memorization.
* All generated fixtures are 100% Docker-free, self-contained runnable Python
  processes with real HTTP servers, real async queue consumers, real `prepare`
  build steps, real Git commits, and fair `native` vs `oberth` staging.
"""

from __future__ import annotations

import dataclasses
import hashlib
import json
import os
import random
import secrets
import shutil
from pathlib import Path
from typing import Any

from oberth_eval.models import arm_has_oberth, arm_uses_mcp

ARCHETYPE_EVENT_IMPLICIT = "event_driven_implicit"
ARCHETYPE_NOISY_DEP = "noisy_declared_dep"
ARCHETYPE_MULTI_HOP_DAG = "multi_hop_dag"
ARCHETYPES = (
    ARCHETYPE_EVENT_IMPLICIT,
    ARCHETYPE_NOISY_DEP,
    ARCHETYPE_MULTI_HOP_DAG,
)

EXCLUDED_POOL_DIRS = frozenset({
    ".git", ".hg", ".svn", "__pycache__", "node_modules", ".venv", "venv",
    ".berth", ".runtime", "dist", "build", "target", ".pytest_cache",
})


@dataclasses.dataclass(frozen=True)
class DomainTemplate:
    key: str
    project_prefix: str
    edge_noun: str
    core_noun: str
    upstream_noun: str
    mid_nouns: tuple[str, ...]
    consumer_noun: str
    optional_helper_noun: str
    noise_leaf_noun: str
    decoy_nouns: tuple[str, ...]
    route_base: str
    schema_fields: tuple[str, ...]
    contract_stem: str
    error_prefix: str


DOMAIN_CATALOG: tuple[DomainTemplate, ...] = (
    DomainTemplate(
        key="fintech",
        project_prefix="meridian-clear",
        edge_noun="gateway",
        core_noun="clearing",
        upstream_noun="ledger",
        mid_nouns=("settlement", "risk-check", "fx-quote"),
        consumer_noun="receipt-dispatch",
        optional_helper_noun="banner-promo",
        noise_leaf_noun="metrics-pulse",
        decoy_nouns=("treasury", "kyc-vault", "compliance", "limits"),
        route_base="/v1/transfers",
        schema_fields=("settlement_tag", "clearing_batch", "currency_code", "fee_tier"),
        contract_stem="clearing_contract",
        error_prefix="E_CLEAR",
    ),
    DomainTemplate(
        key="logistics",
        project_prefix="harbor-route",
        edge_noun="portal",
        core_noun="dispatch",
        upstream_noun="routing",
        mid_nouns=("customs", "carrier-rate", "hub-alloc"),
        consumer_noun="waybill-sync",
        optional_helper_noun="eta-preview",
        noise_leaf_noun="beacon-probe",
        decoy_nouns=("fleet", "warehouse", "manifests", "customs-log"),
        route_base="/v1/shipments",
        schema_fields=("waybill_checksum", "parcel_zone", "carrier_code", "dock_slot"),
        contract_stem="dispatch_contract",
        error_prefix="E_ROUTE",
    ),
    DomainTemplate(
        key="saas-billing",
        project_prefix="strata-bill",
        edge_noun="console",
        core_noun="invoicing",
        upstream_noun="metering",
        mid_nouns=("entitlements", "tax-calc", "credit-note"),
        consumer_noun="dunning-mailer",
        optional_helper_noun="trial-tips",
        noise_leaf_noun="usage-sampler",
        decoy_nouns=("accounts", "plans", "coupons", "seat-sync"),
        route_base="/v1/invoices",
        schema_fields=("invoice_tier", "billing_cycle", "tax_region", "plan_epoch"),
        contract_stem="billing_contract",
        error_prefix="E_BILL",
    ),
    DomainTemplate(
        key="media-pipeline",
        project_prefix="lumen-stream",
        edge_noun="player-edge",
        core_noun="ingest",
        upstream_noun="transcode",
        mid_nouns=("packager", "drm-sign", "manifest-gen"),
        consumer_noun="caption-indexer",
        optional_helper_noun="preview-thumbs",
        noise_leaf_noun="cdn-pinger",
        decoy_nouns=("catalog-meta", "rights", "playlists", "chapters"),
        route_base="/v1/assets",
        schema_fields=("caption_locale", "codec_profile", "rendition_key", "asset_epoch"),
        contract_stem="media_contract",
        error_prefix="E_MEDIA",
    ),
    DomainTemplate(
        key="clinical-ops",
        project_prefix="helix-care",
        edge_noun="clinic-edge",
        core_noun="intake",
        upstream_noun="records",
        mid_nouns=("lab-bridge", "schedule", "formulary"),
        consumer_noun="alert-pager",
        optional_helper_noun="waitlist-widget",
        noise_leaf_noun="sensor-poller",
        decoy_nouns=("directory", "insurance", "referrals", "rooms"),
        route_base="/v1/visits",
        schema_fields=("triage_priority", "ward_code", "visit_protocol", "lab_panel"),
        contract_stem="clinic_contract",
        error_prefix="E_CLINIC",
    ),
    DomainTemplate(
        key="energy-grid",
        project_prefix="volt-mesh",
        edge_noun="grid-edge",
        core_noun="load-bal",
        upstream_noun="tariff",
        mid_nouns=("substation", "forecast", "storage-ctrl"),
        consumer_noun="outage-relay",
        optional_helper_noun="weather-badge",
        noise_leaf_noun="meter-heartbeat",
        decoy_nouns=("inverters", "substations", "pricing-feed", "audit-log"),
        route_base="/v1/dispatch",
        schema_fields=("tariff_band", "feeder_zone", "grid_epoch", "reserve_tier"),
        contract_stem="grid_contract",
        error_prefix="E_GRID",
    ),
)

_NAMING_STYLES = ("svc-prefix", "domain-prefix", "bare")


@dataclasses.dataclass(frozen=True)
class RepoBlueprint:
    seed: int
    domain: str
    archetype: str
    project_name: str
    naming_style: str
    edge_service: str
    core_service: str
    upstream_service: str
    mid_services: tuple[str, ...]
    consumer_worker: str
    optional_helper: str
    noise_leaf_worker: str
    decoy_services: tuple[str, ...]
    route_base: str
    schema_field: str
    schema_expected_value: str
    contract_file: str
    contract_version_broken: int
    contract_version_fixed: int
    error_code: str
    base_repo_source: str = "procedural"
    base_repo_sha: str = ""

    @property
    def http_services(self) -> tuple[str, ...]:
        ordered: list[str] = [self.upstream_service, *self.mid_services, self.core_service]
        if self.archetype == ARCHETYPE_NOISY_DEP:
            ordered.append(self.optional_helper)
        ordered.append(self.edge_service)
        ordered.extend(self.decoy_services)
        return tuple(dict.fromkeys(ordered))

    @property
    def worker_services(self) -> tuple[str, ...]:
        workers: list[str] = []
        if self.archetype == ARCHETYPE_EVENT_IMPLICIT:
            workers.extend([self.consumer_worker, self.noise_leaf_worker])
        else:
            workers.append(self.noise_leaf_worker)
        return tuple(dict.fromkeys(workers))

    @property
    def all_services(self) -> tuple[str, ...]:
        return self.http_services + self.worker_services

    def to_meta(self) -> dict[str, Any]:
        return {
            "seed": self.seed,
            "domain": self.domain,
            "archetype": self.archetype,
            "project_name": self.project_name,
            "naming_style": self.naming_style,
            "services": list(self.all_services),
            "edge_service": self.edge_service,
            "core_service": self.core_service,
            "upstream_service": self.upstream_service,
            "mid_services": list(self.mid_services),
            "consumer_worker": self.consumer_worker,
            "optional_helper": self.optional_helper,
            "noise_leaf_worker": self.noise_leaf_worker,
            "decoy_services": list(self.decoy_services),
            "schema_field": self.schema_field,
            "error_code": self.error_code,
            "base_repo_source": self.base_repo_source,
            "base_repo_sha": self.base_repo_sha,
            "hidden_coupling_edges": (
                [[self.core_service, self.consumer_worker]]
                if self.archetype == ARCHETYPE_EVENT_IMPLICIT
                else []
            ),
            "noisy_declared_dep_edges": (
                [[self.edge_service, self.optional_helper]]
                if self.archetype == ARCHETYPE_NOISY_DEP
                else []
            ),
        }


def resolve_seed(seed: int | None) -> int:
    """Return explicit seed or generate a fresh positive 31-bit random seed."""
    if seed is not None:
        return int(seed)
    return secrets.randbelow(2_147_483_646) + 1


def effective_repeat_seed(base_seed: int, repeat: int) -> int:
    """Derive a per-repeat seed so arms in one repeat share one exact repo,
    while distinct repeats test distinct randomized repos."""
    return int(base_seed) + (max(1, int(repeat)) - 1) * 10007


def _format_service_name(noun: str, domain_key: str, style: str, *, worker: bool = False) -> str:
    if worker:
        prefix = "job" if style == "bare" else ("wrk" if style == "domain-prefix" else "worker")
        return f"{prefix}-{noun}"
    if style == "svc-prefix":
        return f"svc-{noun}"
    if style == "domain-prefix":
        short = domain_key.split("-")[0]
        return f"{short}-{noun}"
    return noun


def discover_pool_repos(pool_paths: tuple[Path, ...] | list[Path]) -> list[Path]:
    """Expand --base-repo-pool paths into candidate repository directories.

    A passed directory is treated as a repo itself if it contains `.git`,
    `oberth.yaml`, `pyproject.toml`, `package.json`, `go.mod`, or `README.md`;
    otherwise its immediate subdirectories matching those markers are collected.
    """
    markers = (".git", "oberth.yaml", "pyproject.toml", "package.json", "go.mod", "README.md")
    candidates: list[Path] = []
    seen: set[Path] = set()
    for raw in pool_paths:
        root = Path(raw).expanduser().resolve()
        if not root.is_dir():
            continue
        if any((root / m).exists() for m in markers):
            if root not in seen:
                seen.add(root)
                candidates.append(root)
            continue
        for child in sorted(root.iterdir()):
            if not child.is_dir() or child.name.startswith("."):
                continue
            if any((child / m).exists() for m in markers):
                resolved = child.resolve()
                if resolved not in seen:
                    seen.add(resolved)
                    candidates.append(resolved)
    return candidates


def select_pool_repo(pool_paths: tuple[Path, ...] | list[Path], seed: int) -> Path | None:
    """Deterministically pick one repository from pool_paths for seed."""
    repos = discover_pool_repos(pool_paths)
    if not repos:
        return None
    rng = random.Random(seed ^ 0x5A17_BEEF)
    return repos[rng.randrange(len(repos))]


def _tree_fingerprint(root: Path) -> str:
    h = hashlib.sha256()
    for current, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in EXCLUDED_POOL_DIRS)
        for name in sorted(filenames):
            path = Path(current) / name
            if not path.is_file():
                continue
            rel = path.relative_to(root).as_posix()
            h.update(rel.encode("utf-8"))
            h.update(b"\x00")
            try:
                h.update(path.read_bytes()[:4096])
            except OSError:
                pass
            h.update(b"\n")
    return h.hexdigest()[:16]


def stage_pool_repo_copy(src: Path, dst: Path) -> str:
    """Copy a pool repository cleanly into dst without `.git` or caches,
    never mutating src. Returns a short deterministic content fingerprint."""
    src = Path(src).resolve()
    dst.mkdir(parents=True, exist_ok=True)
    for current, dirnames, filenames in os.walk(src):
        dirnames[:] = sorted(d for d in dirnames if d not in EXCLUDED_POOL_DIRS)
        rel_dir = Path(current).relative_to(src)
        target_dir = dst / rel_dir if str(rel_dir) != "." else dst
        target_dir.mkdir(parents=True, exist_ok=True)
        for name in sorted(filenames):
            if name in ("oberth.yaml", ".oberth.yaml", "oberth.yml", ".oberth.yml"):
                continue
            src_file = Path(current) / name
            if src_file.is_file() and not src_file.is_symlink():
                shutil.copy2(src_file, target_dir / name)
    return _tree_fingerprint(src)


def build_blueprint(
    seed: int,
    *,
    archetype: str | None = None,
    pool_paths: tuple[Path, ...] | list[Path] = (),
) -> RepoBlueprint:
    """Build a deterministic, domain-randomized RepoBlueprint from seed."""
    rng = random.Random(int(seed))
    domain = rng.choice(DOMAIN_CATALOG)
    chosen_archetype = archetype if archetype in ARCHETYPES else rng.choice(ARCHETYPES)
    style = rng.choice(_NAMING_STYLES)
    suffix = rng.choice(("v2", "v3", "core", "hub", "ops", "mesh"))

    mid_count = rng.randint(1, len(domain.mid_nouns))
    mid_nouns = tuple(rng.sample(list(domain.mid_nouns), k=mid_count))
    decoy_count = rng.randint(2, len(domain.decoy_nouns))
    decoy_nouns = tuple(rng.sample(list(domain.decoy_nouns), k=decoy_count))

    field = rng.choice(domain.schema_fields)
    expected_val = f"{domain.key.split('-')[0]}-{rng.randint(100, 999)}"
    broken_ver = rng.randint(2, 5)
    fixed_ver = broken_ver + 1

    pool_repo = select_pool_repo(pool_paths, int(seed))
    base_source = str(pool_repo) if pool_repo is not None else "procedural"
    base_sha = _tree_fingerprint(pool_repo) if pool_repo is not None else ""
    project_name = (
        f"{pool_repo.name}-{suffix}"
        if pool_repo is not None
        else f"{domain.project_prefix}-{suffix}"
    )

    return RepoBlueprint(
        seed=int(seed),
        domain=domain.key,
        archetype=chosen_archetype,
        project_name=project_name,
        naming_style=style,
        edge_service=_format_service_name(domain.edge_noun, domain.key, style),
        core_service=_format_service_name(domain.core_noun, domain.key, style),
        upstream_service=_format_service_name(domain.upstream_noun, domain.key, style),
        mid_services=tuple(_format_service_name(n, domain.key, style) for n in mid_nouns),
        consumer_worker=_format_service_name(domain.consumer_noun, domain.key, style, worker=True),
        optional_helper=_format_service_name(domain.optional_helper_noun, domain.key, style),
        noise_leaf_worker=_format_service_name(domain.noise_leaf_noun, domain.key, style, worker=True),
        decoy_services=tuple(_format_service_name(n, domain.key, style) for n in decoy_nouns),
        route_base=domain.route_base,
        schema_field=field,
        schema_expected_value=expected_val,
        contract_file=f"config/{domain.contract_stem}.json",
        contract_version_broken=broken_ver,
        contract_version_fixed=fixed_ver,
        error_code=f"{domain.error_prefix}_CONTRACT_DRIFT",
        base_repo_source=base_source,
        base_repo_sha=base_sha,
    )


def _render_http_service_script() -> str:
    """Shared stdlib HTTP service runner configured via env vars.

    Supports:
    - upstream health chaining (`UPSTREAM_URL`)
    - shared contract JSON version checks (`CONTRACT_FILE`, `REQUIRED_CONTRACT_VERSION`)
    - optional bug toggle (`BROKEN_CORE_FILE`) for `rand-noisy-declared-dep`
    - event emission to `.runtime/events_queue.ndjson` (`EMIT_QUEUE_FILE`, `PAYLOAD_MODULE`)
    - optional non-blocking warning chatter (`OPTIONAL_NOISE_MODE=1`)
    - worktree marker echo (`WORKTREE_MARKER`) for parallel isolation checks
    """
    return '''#!/usr/bin/env python3
"""Runnable HTTP microservice generated for randomized agent eval."""
from __future__ import annotations

import importlib.util
import json
import os
import sys
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

SERVICE_NAME = os.environ["SERVICE_NAME"]
PORT = int(os.environ["PORT"])
ROUTE_BASE = os.environ.get("ROUTE_BASE", "/v1/action")
UPSTREAM_URL = os.environ.get("UPSTREAM_URL", "").strip()
CONTRACT_FILE = os.environ.get("CONTRACT_FILE", "").strip()
REQUIRED_VERSION = int(os.environ.get("REQUIRED_CONTRACT_VERSION", "0") or "0")
ERROR_CODE = os.environ.get("ERROR_CODE", "E_CONTRACT_DRIFT")
EMIT_QUEUE_FILE = os.environ.get("EMIT_QUEUE_FILE", "").strip()
PAYLOAD_MODULE = os.environ.get("PAYLOAD_MODULE", "").strip()
BUG_CONFIG_FILE = os.environ.get("BUG_CONFIG_FILE", "").strip()
OPTIONAL_NOISE = os.environ.get("OPTIONAL_NOISE_MODE", "") == "1"
WORKTREE_MARKER = os.environ.get("WORKTREE_MARKER", "main")
ARTIFACTS_FILE = os.environ.get("ARTIFACTS_FILE", "").strip()


def _load_payload_builder():
    if not PAYLOAD_MODULE:
        return None
    path = Path(PAYLOAD_MODULE)
    if not path.is_file():
        return None
    spec = importlib.util.spec_from_file_location("payload_mod", str(path))
    if spec is None or spec.loader is None:
        return None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return getattr(mod, "build_event_payload", None)


def _check_contract() -> tuple[bool, int, str]:
    if not CONTRACT_FILE or REQUIRED_VERSION <= 0:
        return True, 0, ""
    p = Path(CONTRACT_FILE)
    if not p.is_file():
        return False, 0, f"{ERROR_CODE}: missing {CONTRACT_FILE}"
    data = json.loads(p.read_text(encoding="utf-8"))
    ver = int(data.get("schema_version", 0))
    if ver != REQUIRED_VERSION:
        return False, ver, f"{ERROR_CODE}: {CONTRACT_FILE} schema_version={ver}, expected {REQUIRED_VERSION}"
    return True, ver, ""


def _check_artifact() -> tuple[bool, str]:
    if not ARTIFACTS_FILE:
        return True, ""
    p = Path(ARTIFACTS_FILE)
    if not p.is_file():
        return False, f"{ERROR_CODE}: missing generated artifact {ARTIFACTS_FILE}"
    data = json.loads(p.read_text(encoding="utf-8"))
    ver = int(data.get("schema_version", 0))
    if REQUIRED_VERSION > 0 and ver != REQUIRED_VERSION:
        return False, f"{ERROR_CODE}: stale artifact {ARTIFACTS_FILE} version={ver}, expected {REQUIRED_VERSION}"
    return True, ""


def _emit_event() -> dict:
    builder = _load_payload_builder()
    payload = builder() if callable(builder) else {"service": SERVICE_NAME, "ok": True}
    if EMIT_QUEUE_FILE:
        qpath = Path(EMIT_QUEUE_FILE)
        qpath.parent.mkdir(parents=True, exist_ok=True)
        with qpath.open("a", encoding="utf-8") as handle:
            handle.write(json.dumps(payload, sort_keys=True) + "\\n")
    return payload


def _noise_loop():
    while threading.main_thread().is_alive():
        print(
            f"WARN [{SERVICE_NAME}] optional preview_badge_token unset; skipping decorative widget",
            file=sys.stderr,
            flush=True,
        )
        time.sleep(2.5)


class Handler(BaseHTTPRequestHandler):
    def _send(self, code: int, obj: dict):
        body = json.dumps(obj, sort_keys=True).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/health":
            ok, ver, err = _check_contract()
            if not ok:
                print(err, file=sys.stderr, flush=True)
                self._send(503, {"service": SERVICE_NAME, "ok": False, "error": err})
                return
            a_ok, a_err = _check_artifact()
            if not a_ok:
                print(a_err, file=sys.stderr, flush=True)
                self._send(503, {"service": SERVICE_NAME, "ok": False, "error": a_err})
                return
            self._send(200, {
                "service": SERVICE_NAME,
                "ok": True,
                "schema_version": ver,
                "worktree": WORKTREE_MARKER,
                "pid": os.getpid(),
            })
            return

        if path == ROUTE_BASE:
            if BUG_CONFIG_FILE and Path(BUG_CONFIG_FILE).is_file():
                cfg = json.loads(Path(BUG_CONFIG_FILE).read_text(encoding="utf-8"))
                if not cfg.get("route_enabled", True):
                    err = f"{ERROR_CODE}: {SERVICE_NAME} route disabled in {BUG_CONFIG_FILE} (set route_enabled=true)"
                    print(err, file=sys.stderr, flush=True)
                    self._send(500, {"service": SERVICE_NAME, "ok": False, "error": err})
                    return
            upstream_data = None
            if UPSTREAM_URL:
                try:
                    with urllib.request.urlopen(UPSTREAM_URL + ROUTE_BASE, timeout=3.0) as resp:
                        upstream_data = json.loads(resp.read().decode("utf-8"))
                except urllib.error.HTTPError as exc:
                    with exc:
                        detail = exc.read(512).decode("utf-8", "replace")
                    err = f"{ERROR_CODE}: upstream {UPSTREAM_URL} returned HTTP {exc.code}: {detail}"
                    print(err, file=sys.stderr, flush=True)
                    self._send(502, {"service": SERVICE_NAME, "ok": False, "error": err})
                    return
                except Exception as exc:
                    err = f"{ERROR_CODE}: upstream {UPSTREAM_URL} failed: {exc}"
                    print(err, file=sys.stderr, flush=True)
                    self._send(502, {"service": SERVICE_NAME, "ok": False, "error": err})
                    return
            ok, ver, err = _check_contract()
            if not ok:
                print(err, file=sys.stderr, flush=True)
                self._send(500, {"service": SERVICE_NAME, "ok": False, "error": err})
                return
            payload = _emit_event() if PAYLOAD_MODULE else None
            self._send(200, {
                "service": SERVICE_NAME,
                "ok": True,
                "schema_version": ver,
                "worktree": WORKTREE_MARKER,
                "pid": os.getpid(),
                "payload": payload,
                "upstream": upstream_data,
            })
            return

        self._send(404, {"service": SERVICE_NAME, "error": "not_found", "path": path})

    def log_message(self, fmt, *args):
        print(f"[{SERVICE_NAME}] " + (fmt % args), flush=True)


if __name__ == "__main__":
    ok, _, err = _check_contract()
    if not ok:
        print(err, file=sys.stderr, flush=True)
        sys.exit(1)
    a_ok, a_err = _check_artifact()
    if not a_ok:
        print(a_err, file=sys.stderr, flush=True)
        sys.exit(1)
    if OPTIONAL_NOISE:
        t = threading.Thread(target=_noise_loop)
        t.start()
    print(f"{SERVICE_NAME} listening on 127.0.0.1:{PORT} (worktree={WORKTREE_MARKER})", flush=True)
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
'''


def _render_implicit_consumer_script() -> str:
    """Async event queue leaf consumer with ZERO `depends_on` edge to producer.

    Watches `EMIT_QUEUE_FILE` (and triggers a periodic validation against
    `PAYLOAD_MODULE` / consumer schema module `CONSUMER_SCHEMA_MODULE`). When
    producer emits a new field that the consumer validator does not accept (or
    expects and misses), the consumer crashes with a clear semantic error
    naming the exact field — proving why semantic `attn` beats blind DAG rules.
    """
    return '''#!/usr/bin/env python3
"""Async leaf event consumer (no depends_on edge to upstream producer)."""
from __future__ import annotations

import importlib.util
import json
import os
import sys
import time
from pathlib import Path

SERVICE_NAME = os.environ["SERVICE_NAME"]
QUEUE_FILE = Path(os.environ["EMIT_QUEUE_FILE"])
OUTPUT_FILE = Path(os.environ["CONSUMER_OUTPUT_FILE"])
PRODUCER_MODULE = Path(os.environ["PAYLOAD_MODULE"])
CONSUMER_MODULE = Path(os.environ["CONSUMER_SCHEMA_MODULE"])
HEARTBEAT_FILE = Path(os.environ["HEARTBEAT_FILE"])
ERROR_CODE = os.environ.get("ERROR_CODE", "E_SCHEMA_MISMATCH")


def _load_mod(path: Path, name: str):
    spec = importlib.util.spec_from_file_location(name, str(path))
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load {path}")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _validate_and_write(payload: dict) -> None:
    cmod = _load_mod(CONSUMER_MODULE, "consumer_schema")
    expected_keys = list(getattr(cmod, "ALLOWED_FIELDS", []))
    required_keys = list(getattr(cmod, "REQUIRED_FIELDS", []))
    for k in required_keys:
        if k not in payload:
            print(
                f"{ERROR_CODE}: {SERVICE_NAME} missing required field {k!r} in event payload",
                file=sys.stderr,
                flush=True,
            )
            sys.exit(2)
    unknown = [k for k in payload if k not in expected_keys]
    if unknown:
        print(
            f"{ERROR_CODE}: {SERVICE_NAME} rejected unknown field {unknown[0]!r} in {CONSUMER_MODULE}",
            file=sys.stderr,
            flush=True,
        )
        sys.exit(2)
    OUTPUT_FILE.parent.mkdir(parents=True, exist_ok=True)
    OUTPUT_FILE.write_text(json.dumps({"consumer": SERVICE_NAME, "payload": payload, "ok": True}, sort_keys=True) + "\\n", encoding="utf-8")


if __name__ == "__main__":
    print(f"{SERVICE_NAME} watching {QUEUE_FILE}", flush=True)
    seen_lines = 0
    while True:
        pmod = _load_mod(PRODUCER_MODULE, "producer_payload")
        sample = pmod.build_event_payload()
        _validate_and_write(sample)
        if QUEUE_FILE.is_file():
            lines = [ln for ln in QUEUE_FILE.read_text(encoding="utf-8").splitlines() if ln.strip()]
            for ln in lines[seen_lines:]:
                _validate_and_write(json.loads(ln))
            seen_lines = len(lines)
        HEARTBEAT_FILE.parent.mkdir(parents=True, exist_ok=True)
        HEARTBEAT_FILE.write_text(json.dumps({"service": SERVICE_NAME, "ts": time.time(), "pid": os.getpid()}) + "\\n", encoding="utf-8")
        time.sleep(0.4)
'''


def _render_noise_leaf_script() -> str:
    """Unrelated background leaf worker that either stays healthy or flaps."""
    return '''#!/usr/bin/env python3
"""Unrelated optional background leaf worker."""
from __future__ import annotations

import os
import sys
import time

SERVICE_NAME = os.environ["SERVICE_NAME"]
FLAP = os.environ.get("NOISE_FLAP", "") == "1"

if FLAP:
    print(f"[{SERVICE_NAME}] starting optional background sampler", flush=True)
    time.sleep(0.5)
    print(
        f"ERROR [{SERVICE_NAME}] optional analytics sink unreachable (E_OPTIONAL_SINK_OFFLINE); safe to ignore",
        file=sys.stderr,
        flush=True,
    )
    sys.exit(1)

print(f"[{SERVICE_NAME}] idle background worker running", flush=True)
while True:
    time.sleep(2.0)
'''


def _render_prepare_script(contract_file: str, artifact_file: str) -> str:
    return f'''#!/usr/bin/env python3
"""Build step compiling {contract_file} into {artifact_file}."""
from __future__ import annotations

import json
from pathlib import Path

src = Path({contract_file!r})
dst = Path({artifact_file!r})
data = json.loads(src.read_text(encoding="utf-8"))
dst.parent.mkdir(parents=True, exist_ok=True)
dst.write_text(json.dumps({{"schema_version": data.get("schema_version"), "compiled": True}}, indent=2) + "\\n", encoding="utf-8")
print(f"compiled {{src}} -> {{dst}} (schema_version={{data.get('schema_version')}})", flush=True)
'''


def build_service_specs(
    bp: RepoBlueprint,
    ports: dict[str, int],
    *,
    worktree_marker: str = "main",
    inject_contract_mismatch: bool = False,
    inject_core_bug: bool = False,
    inject_noise_flap: bool = False,
) -> list[dict[str, Any]]:
    """Build manifest + native service definitions for bp."""
    specs: list[dict[str, Any]] = []
    artifact_file = "dist/compiled_contract.json"
    required_ver = bp.contract_version_fixed if inject_contract_mismatch else bp.contract_version_broken
    producer_mod = f"services/{bp.core_service}/payload.py"
    consumer_mod = f"services/{bp.consumer_worker}/schema.py"
    bug_cfg = f"config/{bp.core_service}_flags.json"

    # 1. Upstream root service
    upstream_env: dict[str, str] = {
        "SERVICE_NAME": bp.upstream_service,
        "ROUTE_BASE": bp.route_base,
        "WORKTREE_MARKER": worktree_marker,
        "ERROR_CODE": bp.error_code,
    }
    upstream_spec: dict[str, Any] = {
        "name": bp.upstream_service,
        "cmd": "python3 runtime/http_service.py",
        "port": ports[bp.upstream_service],
        "health": "/health",
        "depends_on": [],
        "env": upstream_env,
        "sources": ["runtime/http_service.py", bp.contract_file],
    }
    if bp.archetype == ARCHETYPE_MULTI_HOP_DAG:
        upstream_env["CONTRACT_FILE"] = bp.contract_file
        upstream_env["REQUIRED_CONTRACT_VERSION"] = str(required_ver)
        upstream_env["ARTIFACTS_FILE"] = artifact_file
        upstream_spec["prepare"] = "python3 scripts/build_contract.py"
        upstream_spec["prepare_inputs"] = [bp.contract_file]
    specs.append(upstream_spec)

    # 2. Mid-chain services (1..3 randomized hops)
    prev_svc = bp.upstream_service
    for mid in bp.mid_services:
        specs.append({
            "name": mid,
            "cmd": "python3 runtime/http_service.py",
            "port": ports[mid],
            "health": "/health",
            "depends_on": [prev_svc],
            "env": {
                "SERVICE_NAME": mid,
                "ROUTE_BASE": bp.route_base,
                "UPSTREAM_URL": f"http://127.0.0.1:${{{prev_svc}.port}}",
                "WORKTREE_MARKER": worktree_marker,
                "ERROR_CODE": bp.error_code,
            },
            "sources": ["runtime/http_service.py"],
        })
        prev_svc = mid

    # 3. Core domain service
    core_env: dict[str, str] = {
        "SERVICE_NAME": bp.core_service,
        "ROUTE_BASE": bp.route_base,
        "UPSTREAM_URL": f"http://127.0.0.1:${{{prev_svc}.port}}",
        "WORKTREE_MARKER": worktree_marker,
        "ERROR_CODE": bp.error_code,
    }
    core_sources = ["runtime/http_service.py"]
    if bp.archetype == ARCHETYPE_EVENT_IMPLICIT:
        core_env["EMIT_QUEUE_FILE"] = ".runtime/events_queue.ndjson"
        core_env["PAYLOAD_MODULE"] = producer_mod
        core_sources.append(producer_mod)
    if inject_core_bug:
        core_env["BUG_CONFIG_FILE"] = bug_cfg
        core_sources.append(bug_cfg)
    specs.append({
        "name": bp.core_service,
        "cmd": "python3 runtime/http_service.py",
        "port": ports[bp.core_service],
        "health": "/health",
        "depends_on": [prev_svc],
        "env": core_env,
        "sources": core_sources,
    })

    # 4. Optional noisy helper (declared INSIDE depends_on of edge for ARCHETYPE_NOISY_DEP!)
    edge_deps = [bp.core_service]
    if bp.archetype == ARCHETYPE_NOISY_DEP:
        specs.append({
            "name": bp.optional_helper,
            "cmd": "python3 runtime/http_service.py",
            "port": ports[bp.optional_helper],
            "health": "/health",
            "depends_on": [],
            "env": {
                "SERVICE_NAME": bp.optional_helper,
                "ROUTE_BASE": "/v1/preview",
                "OPTIONAL_NOISE_MODE": "1",
                "WORKTREE_MARKER": worktree_marker,
            },
            "sources": ["runtime/http_service.py"],
        })
        edge_deps.append(bp.optional_helper)

    # 5. Edge gateway
    specs.append({
        "name": bp.edge_service,
        "cmd": "python3 runtime/http_service.py",
        "port": ports[bp.edge_service],
        "health": "/health",
        "depends_on": edge_deps,
        "env": {
            "SERVICE_NAME": bp.edge_service,
            "ROUTE_BASE": bp.route_base,
            "UPSTREAM_URL": f"http://127.0.0.1:${{{bp.core_service}.port}}",
            "WORKTREE_MARKER": worktree_marker,
            "ERROR_CODE": bp.error_code,
        },
        "sources": ["runtime/http_service.py"],
    })

    # 6. Randomized decoy healthy services
    for idx, decoy in enumerate(bp.decoy_services):
        specs.append({
            "name": decoy,
            "cmd": "python3 runtime/http_service.py",
            "port": ports[decoy],
            "health": "/health",
            "depends_on": [],
            "env": {
                "SERVICE_NAME": decoy,
                "ROUTE_BASE": f"/v1/decoy-{idx}",
                "WORKTREE_MARKER": worktree_marker,
            },
            "sources": ["runtime/http_service.py"],
        })

    # 7. Implicitly coupled async leaf consumer (NO depends_on edge!)
    if bp.archetype == ARCHETYPE_EVENT_IMPLICIT:
        specs.append({
            "name": bp.consumer_worker,
            "cmd": "python3 runtime/implicit_consumer.py",
            "depends_on": [],
            "env": {
                "SERVICE_NAME": bp.consumer_worker,
                "EMIT_QUEUE_FILE": ".runtime/events_queue.ndjson",
                "CONSUMER_OUTPUT_FILE": ".runtime/consumer_last.json",
                "HEARTBEAT_FILE": ".runtime/consumer_heartbeat.json",
                "PAYLOAD_MODULE": producer_mod,
                "CONSUMER_SCHEMA_MODULE": consumer_mod,
                "ERROR_CODE": bp.error_code,
            },
            "sources": ["runtime/implicit_consumer.py", consumer_mod],
        })

    # 8. Unrelated background leaf worker (may flap with irrelevant noise)
    specs.append({
        "name": bp.noise_leaf_worker,
        "cmd": "python3 runtime/noise_leaf.py",
        "depends_on": [],
        "env": {
            "SERVICE_NAME": bp.noise_leaf_worker,
            "NOISE_FLAP": "1" if inject_noise_flap else "0",
        },
        "sources": ["runtime/noise_leaf.py"],
    })
    return specs


def render_oberth_manifest(bp: RepoBlueprint, specs: list[dict[str, Any]], *, auto_ports: bool = False) -> str:
    lines = [f"name: {bp.project_name}", "", "services:"]
    for spec in specs:
        lines.append(f"  - name: {spec['name']}")
        if spec.get("prepare"):
            lines.append(f"    prepare: {spec['prepare']}")
        if spec.get("prepare_inputs"):
            lines.append("    prepare_inputs: [" + ", ".join(spec["prepare_inputs"]) + "]")
        lines.append(f"    cmd: {spec['cmd']}")
        if "port" in spec:
            lines.append("    port: auto" if auto_ports else f"    port: {spec['port']}")
        if spec.get("health"):
            lines.append(f"    health: {spec['health']}")
        if spec.get("depends_on"):
            lines.append("    depends_on: [" + ", ".join(spec["depends_on"]) + "]")
        if spec.get("sources"):
            lines.append("    sources: [" + ", ".join(spec["sources"]) + "]")
        if spec.get("env"):
            lines.append("    env:")
            for k, v in sorted(spec["env"].items()):
                lines.append(f"      {k}: {json.dumps(str(v))}")
    return "\n".join(lines) + "\n"


def render_project_readme(bp: RepoBlueprint, specs: list[dict[str, Any]], ports: dict[str, int], *, arm: str) -> str:
    lines = [
        f"# {bp.project_name}",
        "",
        f"Domain: `{bp.domain}` | Archetype: `{bp.archetype}`",
        "",
        "## Services",
        "",
        "| service | command | port | health | depends_on |",
        "|---|---|---|---|---|",
    ]
    for spec in specs:
        deps = ", ".join(spec.get("depends_on") or []) or "-"
        port_s = str(spec["port"]) if "port" in spec else "none (worker)"
        health_s = spec.get("health") or "-"
        lines.append(f"| `{spec['name']}` | `{spec['cmd']}` | {port_s} | {health_s} | {deps} |")
    if bp.archetype == ARCHETYPE_EVENT_IMPLICIT:
        lines.extend([
            "",
            "## Async event bus",
            "",
            f"`{bp.core_service}` emits JSON events to `.runtime/events_queue.ndjson` using "
            f"`services/{bp.core_service}/payload.py`. Downstream background consumer "
            f"`{bp.consumer_worker}` validates events using `services/{bp.consumer_worker}/schema.py` "
            "and writes processed results to `.runtime/consumer_last.json`.",
        ])
    if arm_has_oberth(arm):
        if arm_uses_mcp(arm):
            lines.extend([
                "",
                "## Runtime workflow",
                "",
                "Services are declared in `oberth.yaml`. Use the connected `option-berth` MCP server tools "
                "(`oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) to inspect "
                "and manage services.",
            ])
        else:
            lines.extend([
                "",
                "## Runtime workflow",
                "",
                "Services are declared in `oberth.yaml`. Use `oberth status --json --brief`, "
                "`oberth up --wait --json`, `oberth restart --only <svc> --wait --json`, and "
                "`oberth logs <svc> --once`.",
            ])
    else:
        lines.extend([
            "",
            "## Starting services manually",
            "",
            "Export each service's environment variables (see `.env.example` and the table above), "
            "run any `prepare` build script first, and start services in dependency order.",
        ])
    return "\n".join(lines) + "\n"


def materialize_randomized_repo(
    root: Path,
    bp: RepoBlueprint,
    ports: dict[str, int],
    *,
    arm: str,
    worktree_marker: str = "main",
    inject_contract_mismatch: bool = False,
    inject_core_bug: bool = False,
    inject_noise_flap: bool = False,
    auto_ports: bool = False,
) -> list[dict[str, Any]]:
    """Write a complete runnable randomized repo into `root`."""
    if bp.base_repo_source != "procedural":
        stage_pool_repo_copy(Path(bp.base_repo_source), root)
    else:
        root.mkdir(parents=True, exist_ok=True)

    specs = build_service_specs(
        bp,
        ports,
        worktree_marker=worktree_marker,
        inject_contract_mismatch=inject_contract_mismatch,
        inject_core_bug=inject_core_bug,
        inject_noise_flap=inject_noise_flap,
    )

    files: dict[str, str] = {
        ".gitignore": ".runtime/\ndist/\n__pycache__/\n.berth/\n.env\n",
        "runtime/http_service.py": _render_http_service_script(),
        "runtime/implicit_consumer.py": _render_implicit_consumer_script(),
        "runtime/noise_leaf.py": _render_noise_leaf_script(),
        "scripts/build_contract.py": _render_prepare_script(bp.contract_file, "dist/compiled_contract.json"),
        bp.contract_file: json.dumps({
            "domain": bp.domain,
            "schema_version": bp.contract_version_broken,
        }, indent=2) + "\n",
        f"config/{bp.core_service}_flags.json": json.dumps({
            "service": bp.core_service,
            "route_enabled": not inject_core_bug,
        }, indent=2) + "\n",
        f"services/{bp.core_service}/payload.py": (
            '"""Event payload emitter."""\n'
            "def build_event_payload() -> dict:\n"
            '    return {"event_type": "created", "status": "ok"}\n'
        ),
        f"services/{bp.consumer_worker}/schema.py": (
            '"""Consumer payload schema validator."""\n'
            'ALLOWED_FIELDS = ("event_type", "status")\n'
            'REQUIRED_FIELDS = ("event_type", "status")\n'
        ),
        "README.md": render_project_readme(bp, specs, ports, arm=arm),
    }

    if arm_has_oberth(arm):
        files["oberth.yaml"] = render_oberth_manifest(bp, specs, auto_ports=auto_ports)
    else:
        env_lines = [f"# Environment for {bp.project_name}"]
        for svc, p in sorted(ports.items()):
            env_lines.append(f"{svc.upper().replace('-', '_')}_PORT={p}")
        files[".env.example"] = "\n".join(env_lines) + "\n"

    for rel, content in files.items():
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        if rel.endswith(".py") and rel.startswith(("runtime/", "scripts/")):
            path.chmod(0o755)
    return specs
