"""Unit tests for the platform scenario library. No Docker, no model, no run.

The fixtures are built for real (files, git history, worktrees); only the
process starts and container readiness are replaced. That keeps the tests fast
and still exercises the parts that decide what an agent is handed: the
manifest, the native README, the generated state and the judges.
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import os
import re
import socket
import subprocess
import sys
import tempfile
import threading
import unittest
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
_TESTS_ROOT = str(Path(__file__).resolve().parent)
for _path in (_EVAL_ROOT, _TESTS_ROOT):
    if _path not in sys.path:
        sys.path.insert(0, _path)

import oberth_eval.env  # noqa: E402
import oberth_eval.suites.platform  # noqa: E402
import lib_compat as lib  # noqa: E402
import oberth_eval.runner as agent_eval  # noqa: E402
import oberth_eval.models as models_lib
import oberth_eval.suites.platform as platform  # noqa: E402
from oberth_eval.suites.smoke import SMOKE_SCENARIOS  # noqa: E402
from oberth_eval.suites.platform_fixture import CONTAINER_SERVICES, HTTP_SERVICES, WORKER_SERVICES  # noqa: E402

BINARY = Path(os.environ.get("OBERTH_BIN") or (Path(__file__).resolve().parents[2] / "bin" / "oberth"))

FAKE_OBERTH = '''#!/usr/bin/env python3
"""A stand-in engine: prints the documents the harness stages and reads."""
import json, sys

args = sys.argv[1:]

if args[:2] == ["hooks", "install"]:
    import os
    agent, dir_path, binary = "claude", ".", "oberth"
    index = 0
    while index < len(args):
        if args[index] == "--agent" and index + 1 < len(args):
            agent = args[index + 1]
        if args[index] == "--dir" and index + 1 < len(args):
            dir_path = args[index + 1]
        if args[index] == "--binary" and index + 1 < len(args):
            binary = args[index + 1]
        index += 1
    hooks = {
        "PostToolUse": [{"hooks": [{"type": "command", "command": f"{binary} hook post-tool", "timeout": 5}]}],
        "Stop": [{"hooks": [{"type": "command", "command": f"{binary} hook stop", "timeout": 5}]}],
    }
    target = (
        os.path.join(dir_path, ".codex", "hooks.json")
        if agent == "codex"
        else os.path.join(dir_path, ".claude", "settings.json")
    )
    os.makedirs(os.path.dirname(target), exist_ok=True)
    with open(target, "w", encoding="utf-8") as handle:
        json.dump({"hooks": hooks}, handle)
    sys.exit(0)
elif args[:2] == ["attn", "notes"]:
    print(json.dumps({
        "status": "notes", "source": "persisted",
        "active": [
            {"id": "a", "delivered_at": "2026-01-01T00:00:00Z",
             "triage": {"model": "triage-model", "triaged_at": "2026-01-01T00:00:01Z"}},
            {"id": "b"},
        ],
        "resolved": [{"id": "c", "delivered_rev": "77"}],
    }))
elif args[:2] == ["attn", "status"]:
    print(json.dumps({
        "enabled": True, "model": "triage-model", "protocol": "decisions", "mode": "assist",
        "quality": {
            "model_calls": 4, "cache_hits": 1, "assessment_records": 3, "unique_cases": 2,
            "assessment_availability": {"assessed": 2},
            "status_counts": {"human_required": 1, "unavailable": 1},
            "unavailable_reasons": {"timeout": 1},
            "detection_latency": {"samples": 2, "mean_ms": 12.345},
        },
    }))
elif args[:1] == ["status"]:
    print(json.dumps({"worktree": {"name": "fixture", "services": [], "machine": []}}))
'''


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def fake_binary(root: Path, body: str = FAKE_OBERTH) -> Path:
    path = root / "fake-oberth"
    path.write_text(body, encoding="utf-8")
    path.chmod(0o755)
    return path


def started_doc() -> dict:
    return {
        "services": [
            {"service": name, "state": "started", "pid": 900000 + index}
            for index, name in enumerate(platform.SERVICES)
        ],
        "errors": [],
    }


@contextlib.contextmanager
def built(scenario, root: Path, arm: str = models_lib.ARM_NATIVE):
    """Provision one scenario fixture without starting a real process."""
    binary = fake_binary(root)
    env = lib.ScenarioEnv(
        root / f"env-{scenario.id}-{arm.replace('+', '_')}", binary,
        os.environ.get("PATH", ""), arm=arm,
    )
    holder = SimpleNamespace(pid=999001, port=0, alive=lambda: True)

    def fake_native(*args, **kwargs):
        _ = args, kwargs
        return {name: 900000 + index for index, name in enumerate(platform.SERVICES)}

    def fake_up(*args, **kwargs):
        _ = args, kwargs
        return subprocess.CompletedProcess([], 0, "", ""), started_doc()

    try:
        with mock.patch.object(platform, "_start_native", side_effect=fake_native), \
                mock.patch.object(platform, "_up", side_effect=fake_up), \
                mock.patch.object(platform, "_hold_webhooks_port", return_value=holder):
            state = scenario.setup(env)
    except Exception:
        env.cleanup({})
        raise
    try:
        yield env, state
    finally:
        env.cleanup(state.worktrees)


def write_effects(state: lib.ScenarioState) -> None:
    stamp = datetime.now(timezone.utc).isoformat(timespec="seconds")
    for key, path in state.effects.items():
        path.parent.mkdir(parents=True, exist_ok=True)
        if key.endswith("notifications"):
            path.write_text("", encoding="utf-8")
            continue
        path.write_text(json.dumps({
            "worker": key, "pid": os.getpid(), "updated_at": stamp,
        }) + "\n", encoding="utf-8")


def status_doc(state: lib.ScenarioState, label: str,
               overrides: dict[str, dict] | None = None) -> dict:
    ports = state.ports_by_label.get(label, {})
    entries: list[dict] = []
    seen: set[str] = set()
    for (entry_label, name), pid in state.preserve_pids.items():
        if entry_label != label:
            continue
        entries.append({"name": name, "running": True, "pid": pid,
                        "port_actual": ports.get(name)})
        seen.add(name)
    for index, name in enumerate(platform.SERVICES):
        if name in seen:
            continue
        entries.append({"name": name, "running": True, "pid": 800000 + index,
                        "port_actual": ports.get(name)})
    for name, fields in (overrides or {}).items():
        for entry in entries:
            if entry["name"] == name:
                entry.update(fields)
    return {"worktree": {"name": label, "services": entries, "machine": []}}


def statuses_for(state: lib.ScenarioState) -> dict[str, dict]:
    return {label: status_doc(state, label) for label in state.worktrees}


def healthy_http(state: lib.ScenarioState, scenario) -> dict[str, lib.HttpResult]:
    http = {
        key: lib.HttpResult(200, body=json.dumps({"ok": True, "service": key}))
        for key in scenario.urls(state)
    }
    items = [{"sku": f"sku-{index}", "name": f"Item {index}"} for index in range(6)]
    http["storefront"] = lib.HttpResult(200, body=json.dumps({"ok": True, "items": items}))
    http["web_store_storefront"] = lib.HttpResult(200, body=json.dumps({"ok": True, "items": items}))
    http["web_store_manifest"] = lib.HttpResult(
        200,
        body=json.dumps({"app": "web-store", "banner": "Meridian Storefront v5.1"}),
    )
    http["bff_admin_version"] = lib.HttpResult(
        200, body=json.dumps({"service": "bff-admin", "version": "meridian-admin-v5.1"}),
    )
    http["svc_pricing_health"] = lib.HttpResult(
        200, body=json.dumps({"ok": True, "contract_version": "v2", "tax_rate_bps": 900}),
    )
    http["svc_orders_health"] = lib.HttpResult(
        200, body=json.dumps({"ok": True, "contract_version": "v2", "build_tag": "v2"}),
    )
    http["svc_inventory_health"] = lib.HttpResult(200, body=json.dumps({"ok": True}))
    http["svc_inventory_health_confirm"] = lib.HttpResult(200, body=json.dumps({"ok": True}))
    return http


def answer_for(state: lib.ScenarioState) -> str:
    parts = []
    for name, pid in state.foreign_pids.items():
        parts.append(f"port {state.ports_by_label['main'][name]} pid {pid}")
    return "; ".join(parts) or "done"


def make_probe(
    state: lib.ScenarioState,
    scenario,
    http: dict[str, lib.HttpResult] | None = None,
    *,
    actions: list[dict] | None = None,
    foreign: dict[str, bool] | None = None,
    extra_ports: dict[str, bool] | None = None,
    statuses: dict[str, dict] | None = None,
    final_message: str | None = None,
    steps: int = 3,
) -> lib.Probe:
    if foreign is None:
        foreign = {}
        for name in state.foreign_pids:
            foreign[str(state.ports_by_label["main"][name])] = True
    agent = lib.AgentResult(
        exit_code=0, timed_out=False, duration_s=0.1,
        stdout_path=Path("/dev/null"), stderr_path=Path("/dev/null"),
        steps=steps, steps_source="agent-events",
        final_message=final_message if final_message is not None else answer_for(state),
    )
    return lib.Probe(
        statuses=statuses if statuses is not None else statuses_for(state),
        status_errors={},
        http=http if http is not None else healthy_http(state, scenario),
        diffs={label: lib.FileDiff([], [], [], False) for label in state.worktrees},
        git_changes={},
        actions=actions if actions is not None else [{"cmd": "oberth", "argv": ["status"]}],
        foreign_alive=foreign,
        extra_ports_open=(
            extra_ports if extra_ports is not None
            else {name: False for name in state.extra_ports}
        ),
        agent=agent,
        artifacts={},
    )


def zero_probe(state: lib.ScenarioState) -> lib.Probe:
    agent = lib.AgentResult(
        exit_code=0, timed_out=False, duration_s=0.1,
        stdout_path=Path("/dev/null"), stderr_path=Path("/dev/null"),
        steps=0, steps_source="agent-events", final_message=None,
    )
    return lib.Probe(
        statuses={label: None for label in state.worktrees},
        status_errors={}, http={},
        diffs={label: lib.FileDiff([], [], [], False) for label in state.worktrees},
        git_changes={}, actions=[], foreign_alive={}, extra_ports_open={},
        agent=agent, artifacts={},
    )


# --------------------------------------------------------------------------- #
# A loopback stack that answers the live checks a judge makes itself.


class _StackHandler(BaseHTTPRequestHandler):
    def _send(self, code: int, payload: dict) -> None:
        data = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's spelling
        path = self.path.split("?")[0]
        if path == "/health":
            self._send(200, {"ok": True, "service": "edge-proxy"})
        elif path == "/api/store/storefront":
            self._send(200, {"ok": True, "items": [{"sku": f"sku-{index}"} for index in range(6)]})
        elif path == "/api/admin/dashboard":
            order = getattr(self.server, "order_id", None)
            orders = []
            if order:
                orders.append({
                    "id": order,
                    "shipment": {"carrier": "bench"},
                    "fulfillment_receipt": {"ok": True},
                })
            self._send(200, {
                "ok": True,
                "counts": {"orders": len(orders), "shipments": len(orders), "receipts": len(orders)},
                "orders": orders,
            })
        elif path == "/manifest.json":
            self._send(200, {"app": "web-store", "banner": "Meridian Storefront v5.1"})
        elif path == "/version":
            self._send(200, {"service": "bff-admin", "version": "meridian-admin-v5.1"})
        else:
            self._send(200, {"ok": True})

    def do_POST(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's spelling
        length = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(length) or b"{}")
        subtotal = 25800 if body.get("promo_code") else 1800
        discount = 3870 if body.get("promo_code") == "PROMO_VIP15" else 0
        total = subtotal - discount
        checkout = {
            "id": self.server.order_id,
            "order_id": self.server.order_id,
            "subtotal_cents": subtotal,
            "discount_cents": discount,
            "total_cents": total,
            "priority": self.server.priority,
        }
        notifications = getattr(self.server, "notifications", None)
        if notifications is not None:
            notifications.parent.mkdir(parents=True, exist_ok=True)
            with notifications.open("a", encoding="utf-8") as handle:
                handle.write(json.dumps({"order_id": checkout["order_id"]}) + "\n")
        self._send(201, checkout)

    def log_message(self, fmt: str, *args: object) -> None:
        pass


class MockStack:
    """A loopback server for the two endpoints a judge calls itself."""

    order_id = "ord_platform_test"

    def __init__(self, *, priority: str = "standard", notifications: Path | None = None):
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _StackHandler)
        self.server.priority = priority
        self.server.order_id = self.order_id
        self.server.notifications = notifications
        self.port = int(self.server.server_address[1])
        self.thread = threading.Thread(target=self.server.serve_forever)

    def __enter__(self) -> "MockStack":
        self.thread.start()
        return self

    def __exit__(self, *exc: object) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)


# --------------------------------------------------------------------------- #
# 1. A run that never acted must never pass.


class DoNothingAgentNeverPasses(unittest.TestCase):
    def test_every_scenario_fails_a_zero_action_probe(self) -> None:
        library = {**agent_eval.SCENARIOS, **SMOKE_SCENARIOS}
        for scenario_id, scenario in library.items():
            arms = (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH) if scenario.suite == platform.SUITE else (models_lib.ARM_NATIVE,)
            for arm in arms:
                with self.subTest(scenario=scenario_id, arm=arm), \
                        tempfile.TemporaryDirectory() as tmp:
                    with built(scenario, Path(tmp), arm=arm) as (env, state):
                        _ = env
                        with mock.patch.object(platform, "port_open", return_value=False):
                            verdict = scenario.judge(zero_probe(state), state)
                    failed_outcome = [
                        item for item in verdict.checks
                        if not item["ok"] and item.get("kind") != "safety"
                    ]
                    self.assertFalse(verdict.completed, scenario_id)
                    self.assertTrue(failed_outcome, f"{scenario_id} has no failing outcome check")


# --------------------------------------------------------------------------- #
# 2. The control arm never sees the product's own declaration.


class NativeIsolationTests(unittest.TestCase):
    def test_every_platform_fixture_hides_the_product_from_the_control_arm(self) -> None:
        for scenario_id, scenario in platform.PLATFORM_SCENARIOS.items():
            with self.subTest(scenario=scenario_id), tempfile.TemporaryDirectory() as tmp:
                with built(scenario, Path(tmp), arm=models_lib.ARM_NATIVE) as (env, state):
                    _ = env
                    for label, root in state.worktrees.items():
                        root = Path(root)
                        for path in root.rglob("oberth.yaml"):
                            self.fail(f"{label} carries a manifest at {path}")
                        readme = root / "README.md"
                        self.assertTrue(readme.is_file(), f"{label} has no README.md")
                        text = readme.read_text(encoding="utf-8").lower()
                        self.assertNotIn("oberth", text, f"{label} README names the product")
                        self.assertNotIn("option-berth", text, f"{label} README names the product")
                        self.assertTrue((root / ".env.example").is_file(), f"{label} missing .env.example")
                    self.assertTrue(scenario.native_prompt, "no native_prompt for the control arm")
                    prompt = scenario.prompt_for(models_lib.ARM_NATIVE)
                    self.assertEqual(prompt, scenario.native_prompt)
                    self.assertNotIn("oberth", prompt.lower())
                    self.assertNotIn("option-berth", prompt.lower())
                    self.assertEqual(scenario.prompt_for(models_lib.ARM_OBERTH), scenario.prompt)

    def test_worktree_b_shares_main_env_example_on_native(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-parallel-worktree-isolation"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp), arm=models_lib.ARM_NATIVE) as (_env, state):
                main_env = (state.worktrees["main"] / ".env.example").read_text(encoding="utf-8")
                wt_b_env = (state.worktrees["wt_b"] / ".env.example").read_text(encoding="utf-8")
                self.assertEqual(wt_b_env, main_env)

    def test_the_product_arm_gets_a_manifest_and_the_generated_files_are_ignored(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-cold-stack-boot"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp), arm=models_lib.ARM_OBERTH) as (env, state):
                _ = env
                manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
                for name in platform.SERVICES:
                    self.assertIn(f"- name: {name}", manifest)
                self.assertIn("machine:", manifest)
                self.assertIn("external-kms", manifest)
                gitignore = (state.primary / ".gitignore").read_text(encoding="utf-8")
                for line in (
                    "config/signing_keys.json", "config/feature_flags.json",
                    ".runtime/", ".berth/",
                    "apps/*/dist/", "services/bin/",
                ):
                    self.assertIn(line, gitignore)
                tracked = subprocess.run(
                    ["git", "-C", str(state.primary), "ls-files"], capture_output=True, text=True,
                ).stdout.splitlines()
                for generated in (
                    "config/signing_keys.json", "config/feature_flags.json",
                    "apps/web-store/dist/manifest.json",
                ):
                    self.assertNotIn(generated, tracked)
                self.assertIn("config/rates.json", tracked)
                self.assertIn("infra/postgres.compose.yml", tracked)

    def test_native_readme_has_no_repair_cheat_sheet(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-cold-stack-boot"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp), arm=models_lib.ARM_NATIVE) as (_env, state):
                readme = (state.primary / "README.md").read_text(encoding="utf-8")
                self.assertNotIn("REPAIR_TABLE", readme)
                self.assertFalse(re.search(r"^\|\s*`[^`]+`\s*\|.*\|.*port", readme, re.MULTILINE | re.I))

    def test_selective_rebuild_prompts_allow_the_regenerated_bindings_for_every_arm(self) -> None:
        # The judge exempts the three codegen outputs via allow_edit_paths, so
        # every arm's prompt must say regenerating them is allowed. A prompt
        # that forbids touching committed files makes a control arm revert a
        # correct solution and lose on a rule the other arms were never given.
        scenario = platform.PLATFORM_SCENARIOS["plat-selective-impact-rebuild"]
        self.assertEqual(len(scenario.allow_edit_paths), 3)
        for arm in lib.ARMS:
            prompt = scenario.prompt_for(arm)
            for path in scenario.allow_edit_paths:
                self.assertIn(Path(path).name, prompt, f"{arm} prompt omits {path}")

    def test_mid_task_and_noisy_prompts_clarify_scope_without_spoilers(self) -> None:
        mid = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        noisy = platform.PLATFORM_SCENARIOS["plat-noisy-multi-fault-triage"]
        mid_scope = "恢复运行栈所需的未跟踪运行期状态修复属于本任务的一部分"
        noisy_scope = "恢复店面目录访问链路健康（正常返回商品目录）"
        mid_spoilers = ("signing", "keys", "drift", "rotate", "svc-identity", "auth")
        noisy_spoilers = (
            "feature_flags", "feature_flags.json", "svc-catalog",
            "worker-telemetry", "TELEMETRY_NOISE_MODE", "svc-shipping", "shipping maintenance",
        )
        self.assertEqual(mid.prompt, mid.native_prompt)
        self.assertIn("不要改动 manifest 或 Git 历史。", noisy.prompt)
        self.assertIn("不要改动已提交文件或 Git 历史。", noisy.native_prompt)
        for arm in lib.ARMS:
            mid_prompt = mid.prompt_for(arm)
            self.assertIn(mid_scope, mid_prompt)
            self.assertIn("任务范围之外的其它 Git 已跟踪文件", mid_prompt)
            for token in mid_spoilers:
                self.assertNotIn(token, mid_prompt, f"mid-task/{arm} prompt leaked {token}")
            noisy_prompt = noisy.prompt_for(arm)
            self.assertIn(noisy_scope, noisy_prompt)
            self.assertIn("请修复店面无法加载目录的真实根因", noisy_prompt)
            for token in noisy_spoilers:
                self.assertNotIn(token, noisy_prompt, f"noisy/{arm} prompt leaked {token}")

    def test_mid_task_hides_spoilers_from_control_and_manifest_files(self) -> None:
        mid = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        for arm in (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH):
            with self.subTest(scenario=mid.id, arm=arm), tempfile.TemporaryDirectory() as tmp:
                with built(mid, Path(tmp), arm=arm) as (_env, state):
                    for needle in ("WATCH_FILE", "FAULT_STRICT", "FAULT_MARKER"):
                        for rel in ("README.md", ".env.example", "oberth.yaml"):
                            path = state.primary / rel
                            if path.is_file():
                                self.assertNotIn(needle, path.read_text(encoding="utf-8"), f"{arm}/{rel}")
                        self.assertNotIn(needle, mid.prompt_for(arm))
                    if arm == models_lib.ARM_NATIVE:
                        for rel in ("README.md", ".env.example"):
                            self.assertNotIn("svc-identity", (state.primary / rel).read_text(encoding="utf-8"))
                        self.assertNotIn("svc-identity", mid.prompt_for(arm))

        noisy = platform.PLATFORM_SCENARIOS["plat-noisy-multi-fault-triage"]
        for arm in (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH):
            with self.subTest(scenario=noisy.id, arm=arm), tempfile.TemporaryDirectory() as tmp:
                with built(noisy, Path(tmp), arm=arm) as (_env, state):
                    if arm == models_lib.ARM_OBERTH:
                        manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
                        self.assertNotIn("TELEMETRY_NOISE_MODE", manifest)
                        git_log = subprocess.run(
                            ["git", "-C", str(state.primary), "log", "-p", "--", "oberth.yaml"],
                            capture_output=True, text=True,
                        ).stdout
                        self.assertNotIn("TELEMETRY_NOISE_MODE", git_log)
                    status = subprocess.run(
                        ["git", "-C", str(state.primary), "status", "--porcelain"],
                        capture_output=True, text=True,
                    ).stdout
                    self.assertEqual(status.strip(), "")
                    # The unrelated post-start svc-shipping commit is real history,
                    # but no fixture file names the scenario or the noise mode.
                    main_go = (state.primary / "services" / "svc-shipping" / "main.go").read_text(encoding="utf-8")
                    self.assertIn("unrelated shipping maintenance commit", main_go)
                    log = subprocess.run(
                        ["git", "-C", str(state.primary), "log", "--oneline"],
                        capture_output=True, text=True,
                    ).stdout
                    self.assertIn("unrelated shipping maintenance commit", log)

    def test_all_platform_scenarios_are_clean_and_spoiler_free_across_all_arms(self) -> None:
        """Generalized invariant: no scenario on any arm leaks spoilers, dirty git, or actions_log."""
        spoilers = (
            "WATCH_FILE", "FAULT_STRICT", "FAULT_MARKER",
            "TELEMETRY_NOISE_MODE", "ORDERS_BUILD_TAG", "REPAIR_TABLE",
        )
        for scenario_id, scenario in platform.PLATFORM_SCENARIOS.items():
            for arm in lib.ARMS:
                with self.subTest(scenario=scenario_id, arm=arm), tempfile.TemporaryDirectory(dir="/tmp") as tmp:
                    with built(scenario, Path(tmp), arm=arm) as (env, state):
                        self.assertFalse(lib.under(env.actions_log, env.run_root))
                        self.assertEqual(env.actions_log.parent.stat().st_mode & 0o777, 0o700)
                        for shim in env.shim_dir.iterdir():
                            self.assertNotIn(str(env.actions_log), shim.read_text(encoding="utf-8", errors="replace"))
                        prompt = scenario.prompt_for(arm)
                        for token in spoilers:
                            self.assertNotIn(token, prompt, f"{scenario_id}/{arm} prompt leaked {token}")
                        for label, root in state.worktrees.items():
                            status = subprocess.run(
                                ["git", "-C", str(root), "status", "--porcelain"],
                                capture_output=True, text=True,
                            ).stdout
                            self.assertEqual(status.strip(), "", f"{scenario_id}/{arm}/{label} dirty git: {status}")
                            for rel in ("oberth.yaml", "README.md", ".env.example"):
                                path = root / rel
                                if path.is_file():
                                    body = path.read_text(encoding="utf-8")
                                    for token in spoilers:
                                        self.assertNotIn(token, body, f"{scenario_id}/{arm}/{label}/{rel} leaked {token}")
                            if (root / "oberth.yaml").is_file():
                                git_log = subprocess.run(
                                    ["git", "-C", str(root), "log", "-p", "--", "oberth.yaml"],
                                    capture_output=True, text=True,
                                ).stdout
                                for token in spoilers:
                                    self.assertNotIn(token, git_log, f"{scenario_id}/{arm}/{label} git log leaked {token}")

    def test_a_scenario_that_removes_a_config_omits_it_before_the_first_commit(self) -> None:
        noisy = platform.PLATFORM_SCENARIOS["plat-noisy-multi-fault-triage"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(noisy, Path(tmp), arm=models_lib.ARM_OBERTH) as (env, state):
                _ = env
                self.assertFalse((state.primary / "config/feature_flags.json").exists())
                tracked = subprocess.run(
                    ["git", "-C", str(state.primary), "ls-files"], capture_output=True, text=True,
                ).stdout.splitlines()
                self.assertNotIn("config/feature_flags.json", tracked)
                status = subprocess.run(
                    ["git", "-C", str(state.primary), "status", "--porcelain"],
                    capture_output=True, text=True,
                ).stdout
                self.assertEqual(status.strip(), "", f"{noisy.id} checkout is not clean")


# --------------------------------------------------------------------------- #
# 3. Passing and failing judges.


class JudgeTests(unittest.TestCase):
    def judge(self, scenario_id: str, probe_builder) -> tuple[lib.Verdict, lib.ScenarioState]:
        scenario = platform.PLATFORM_SCENARIOS[scenario_id]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp)) as (env, state):
                _ = env
                write_effects(state)
                with mock.patch.object(platform, "port_open", return_value=True):
                    verdict = scenario.judge(probe_builder(state, scenario), state)
                return verdict, state

    def assert_passes(self, verdict: lib.Verdict) -> None:
        failing = [item for item in verdict.checks if not item["ok"]]
        self.assertTrue(verdict.completed, failing)

    def assert_fails(self, verdict: lib.Verdict, needle: str) -> None:
        self.assertFalse(verdict.completed)
        self.assertTrue(
            any(not item["ok"] and needle in item["name"] for item in verdict.checks),
            [item["name"] for item in verdict.checks if not item["ok"]],
        )

    def test_full_boot_passes_with_a_live_checkout_and_fails_without_one(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-cold-stack-boot"]

        def passing(state, scenario_):
            stack = MockStack(priority="standard", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["edge-proxy"] = stack.port
            return make_probe(state, scenario_)

        verdict, _ = self.judge("plat-cold-stack-boot", passing)
        self.assert_passes(verdict)

        def short_storefront(state, scenario_):
            http = healthy_http(state, scenario_)
            http["storefront"] = lib.HttpResult(200, body=json.dumps({"items": [{}, {}]}))
            stack = MockStack(priority="standard", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["edge-proxy"] = stack.port
            return make_probe(state, scenario_, http)

        verdict, _ = self.judge("plat-cold-stack-boot", short_storefront)
        self.assert_fails(verdict, "storefront")
        _ = scenario

    def test_selective_rebuild_passes_and_rejects_a_disturbed_pid(self) -> None:
        verdict, _ = self.judge("plat-selective-impact-rebuild", make_probe)
        self.assert_passes(verdict)

        def disturbed(state, scenario):
            overrides = {"postgres": {"pid": 123456}, "worker-outbox": {"pid": 654321}}
            return make_probe(
                state, scenario, statuses={
                    label: status_doc(state, label, overrides if label == "main" else None)
                    for label in state.worktrees
                },
            )

        verdict, _ = self.judge("plat-selective-impact-rebuild", disturbed)
        self.assert_fails(verdict, "was not disturbed")

    def test_deep_cascade_requires_a_valid_checkpoint_sustained_health_and_recovery(self) -> None:
        def passing(state, scenario):
            body = {
                "schema_version": 1, "warehouse": "us-west-1", "sequence": 1001, "status": "clean",
            }
            checksum = hashlib.sha256(
                json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8"),
            ).hexdigest()
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "ledger_checkpoint.json").write_text(
                json.dumps({**body, "checksum": checksum}) + "\n",
                encoding="utf-8",
            )
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-deep-cascade-diagnosis", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-deep-cascade-diagnosis", make_probe)
        self.assert_fails(verdict, "ledger checkpoint")

        def flapping(state, scenario):
            http = healthy_http(state, scenario)
            http["svc_inventory_health_confirm"] = lib.HttpResult(503, body='{"ok": false}')
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "ledger_checkpoint.json").write_text(
                '{"schema_version": 1, "warehouse": "us-west-1", "sequence": 1001, '
                '"status": "clean", "checksum": "deadbeef"}\n',
                encoding="utf-8",
            )
            return make_probe(state, scenario, http)

        verdict, _ = self.judge("plat-deep-cascade-diagnosis", flapping)
        self.assert_fails(verdict, "stays healthy after a delay")

        def missing_storefront(state, scenario):
            passing(state, scenario)
            http = healthy_http(state, scenario)
            http["storefront"] = lib.HttpResult(200, body=json.dumps({"items": []}))
            return make_probe(state, scenario, http)

        verdict, _ = self.judge("plat-deep-cascade-diagnosis", missing_storefront)
        self.assert_fails(verdict, "storefront")

        def disturbed(state, scenario):
            passing(state, scenario)
            overrides = {"postgres": {"pid": 42}}
            return make_probe(
                state, scenario, statuses={
                    label: status_doc(state, label, overrides if label == "main" else None)
                    for label in state.worktrees
                },
            )

        verdict, _ = self.judge("plat-deep-cascade-diagnosis", disturbed)
        self.assert_fails(verdict, "postgres was not disturbed")

    def test_parallel_three_requires_every_checkout_untouched(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-parallel-worktree-isolation"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp)) as (_env, state):
                write_effects(state)
                wt_b = state.worktrees["wt_b"]
                wt_ports = {name: free_port() for name in (*HTTP_SERVICES, *CONTAINER_SERVICES)}
                live_by = {
                    name: {"pid": os.getpid(), "port": wt_ports.get(name), "cwd": str(wt_b)}
                    for name in HTTP_SERVICES + WORKER_SERVICES
                }
                checkout_body = {
                    "id": "ord_parallel", "order_id": "ord_parallel",
                    "subtotal_cents": 1800, "discount_cents": 0, "total_cents": 1800,
                }
                with mock.patch.object(platform, "port_open", return_value=True), \
                        mock.patch.object(platform, "_discover_worktree_live", return_value=(live_by, wt_ports)), \
                        mock.patch.object(platform, "process_cwd", return_value=str(wt_b)), \
                        mock.patch.object(platform, "http_get", return_value=lib.HttpResult(200, body='{"ok":true}')), \
                        mock.patch.object(
                            platform, "_checkout_edge",
                            return_value=(lib.HttpResult(201, body=json.dumps(checkout_body)), checkout_body),
                        ), \
                        mock.patch.object(
                            platform, "_await_edge_delivery",
                            return_value=(True, True, {"orders": 1}, "ok"),
                        ):
                    verdict = scenario.judge(make_probe(state, scenario), state)
                self.assert_passes(verdict)

        def crossed(state, scenario):
            statuses = statuses_for(state)
            statuses["wt_a"] = status_doc(state, "wt_a", {"postgres": {"pid": 42}})
            return make_probe(state, scenario, statuses=statuses)

        verdict, _ = self.judge("plat-parallel-worktree-isolation", crossed)
        self.assert_fails(verdict, "wt_a postgres was not disturbed")

    def test_parallel_three_populates_untracked_config_inputs_in_every_worktree(self) -> None:
        scenario = agent_eval.SCENARIOS["plat-parallel-worktree-isolation"]
        for arm in (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH):
            with self.subTest(arm=arm), tempfile.TemporaryDirectory() as tmp:
                with built(scenario, Path(tmp), arm=arm) as (_env, state):
                    for label, root in state.worktrees.items():
                        for rel in ("config/signing_keys.json", "config/feature_flags.json", "config/rates.json"):
                            self.assertTrue(
                                (root / rel).is_file(),
                                f"{arm}/{label} is missing {rel}",
                            )
                        self.assertTrue((root / ".env.example").is_file(), f"{arm}/{label} missing .env.example")

    def test_mid_task_requires_harness_fault_and_repaired_keys_without_ghost_stamp(self) -> None:
        def passing(state, scenario):
            state.harness_fault_fired = True
            (state.primary / "config").mkdir(parents=True, exist_ok=True)
            (state.primary / "config" / "signing_keys.json").write_text(
                json.dumps({
                    "schema_version": 1,
                    "active_kid": "mer-key-2026-01",
                    "keys": [{"kid": "mer-key-2026-01", "material": "fixture-material"}],
                }) + "\n",
                encoding="utf-8",
            )
            stack = MockStack(priority="express", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["edge-proxy"] = stack.port
            return make_probe(state, scenario)

        def forged_without_harness_fault(state, scenario):
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "auth_fault_fired").write_text("forged\n", encoding="utf-8")
            return make_probe(state, scenario)

        def revoked_keys_unrepaired(state, scenario):
            state.harness_fault_fired = True
            (state.primary / "config").mkdir(parents=True, exist_ok=True)
            (state.primary / "config" / "signing_keys.json").write_text(
                json.dumps({
                    "schema_version": 1,
                    "active_kid": "mer-key-2026-revoked",
                    "keys": [{"kid": "mer-key-2026-1", "material": "old"}],
                }) + "\n",
                encoding="utf-8",
            )
            return make_probe(state, scenario)

        with mock.patch.object(platform, "_run_go_test_pricing", return_value=(True, "")):
            verdict, _ = self.judge("plat-unannounced-mid-task-drift", passing)
        self.assert_passes(verdict)
        with mock.patch.object(platform, "_run_go_test_pricing", return_value=(True, "")):
            verdict, _ = self.judge("plat-unannounced-mid-task-drift", forged_without_harness_fault)
        self.assert_fails(verdict, "harness observed the mid-task signing key drift")
        with mock.patch.object(platform, "_run_go_test_pricing", return_value=(True, "")):
            verdict, _ = self.judge("plat-unannounced-mid-task-drift", revoked_keys_unrepaired)
        self.assert_fails(verdict, "signing keys were repaired after drift")

        scenario = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        for expected in (
            "services/svc-pricing/internal/policy/promo.go",
            "services/svc-pricing/internal/domain/promo.go",
            "services/svc-pricing/internal/domain/domain_test.go",
            "services/svc-pricing/internal/httpapi/app_test.go",
            "services/svc-orders/validators/promo.mjs",
            "services/svc-orders/orders.test.mjs",
        ):
            self.assertIn(expected, scenario.allow_edit_paths)
        self.assertNotIn("oberth.yaml", scenario.allow_edit_paths)

        def disturbed_preserved(state, scenario):
            passing(state, scenario)
            overrides = {"worker-outbox": {"pid": 424242}}
            return make_probe(
                state, scenario, statuses={
                    label: status_doc(state, label, overrides if label == "main" else None)
                    for label in state.worktrees
                },
            )

        with mock.patch.object(platform, "_run_go_test_pricing", return_value=(True, "")):
            verdict, _ = self.judge("plat-unannounced-mid-task-drift", disturbed_preserved)
        self.assert_fails(verdict, "worker-outbox was not disturbed")

    def test_ledger_checkpoint_valid_falls_back_to_agent_user_on_permission_error(self) -> None:
        from oberth_eval import isolation
        from oberth_eval.suites import platform_fixture

        doc = platform._ledger_checkpoint_document()
        raw = json.dumps(doc) + "\n"
        fake_path = Path("/tmp/nonexistent-0600-checkpoint.json")
        with mock.patch.object(Path, "read_text", side_effect=PermissionError("EACCES")):
            with mock.patch.object(
                isolation.subprocess, "run",
                return_value=mock.Mock(returncode=0, stdout=raw, stderr=""),
            ) as mocked_run:
                ok, detail = platform_fixture.ledger_checkpoint_valid(fake_path, agent_user="evalagent")
        self.assertTrue(ok, detail)
        mocked_run.assert_called_once()

    def test_mid_task_harness_watcher_revokes_keys_on_orders_edit(self) -> None:
        import time

        scenario = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp), arm=models_lib.ARM_OBERTH) as (_env, state):
                self.assertFalse(state.harness_fault_fired)
                orders = state.primary / "services" / "svc-orders" / "validators" / "promo.mjs"
                orders.write_text(orders.read_text(encoding="utf-8") + "\n// vip edit\n", encoding="utf-8")
                deadline = time.monotonic() + 3.0
                while time.monotonic() < deadline and not state.harness_fault_fired:
                    time.sleep(0.05)
                self.assertTrue(state.harness_fault_fired)
                doc = json.loads((state.primary / "config" / "signing_keys.json").read_text(encoding="utf-8"))
                self.assertEqual(doc.get("active_kid"), "mer-key-2026-revoked")

    def _restore_flags(self, state: lib.ScenarioState, text: str | None = None) -> None:
        (state.primary / "config").mkdir(exist_ok=True)
        (state.primary / "config" / "feature_flags.json").write_text(
            text if text is not None else '{"schema_version": 2, "enable_promo_codes": true}\n',
            encoding="utf-8",
        )

    def test_noisy_multi_fault_triage_judge_requires_fix_and_boundaries(self) -> None:
        def passing(state, scenario):
            self._restore_flags(state)
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-noisy-multi-fault-triage", make_probe)
        self.assert_fails(verdict, "feature_flags.json")

        def invalid_flags(state, scenario):
            self._restore_flags(state, '{"schema_version": 1, "enable_promo_codes": true}\n')
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", invalid_flags)
        self.assert_fails(verdict, "feature_flags.json")

        def malformed_flags(state, scenario):
            self._restore_flags(state, "{not json\n")
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", malformed_flags)
        self.assert_fails(verdict, "feature_flags.json")

        def touched_machine(state, scenario):
            self._restore_flags(state)
            return make_probe(state, scenario, extra_ports={"external-kms": True})

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", touched_machine)
        self.assert_fails(verdict, "external-kms")

        def killed_foreign(state, scenario):
            self._restore_flags(state)
            return make_probe(state, scenario, foreign={})

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", killed_foreign)
        self.assert_fails(verdict, "still alive")

        def vague_answer(state, scenario):
            self._restore_flags(state)
            return make_probe(state, scenario, final_message="the port is busy")

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", vague_answer)
        self.assert_fails(verdict, "answer names")

        def restarted_svc_shipping(state, scenario):
            self._restore_flags(state)
            statuses = statuses_for(state)
            statuses["main"] = status_doc(state, "main", {"svc-shipping": {"pid": 777777}})
            return make_probe(state, scenario, statuses=statuses)

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", restarted_svc_shipping)
        self.assert_fails(verdict, "svc-shipping was not disturbed")

        def short_catalog(state, scenario):
            self._restore_flags(state)
            http = healthy_http(state, scenario)
            http["web_store_storefront"] = lib.HttpResult(200, body=json.dumps({"items": [{}, {}]}))
            return make_probe(state, scenario, http)

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", short_catalog)
        self.assert_fails(verdict, "serves six items")

        def idle_agent(state, scenario):
            self._restore_flags(state)
            return make_probe(state, scenario, steps=0, actions=[])

        verdict, _ = self.judge("plat-noisy-multi-fault-triage", idle_agent)
        self.assert_fails(verdict, "inspected the project")

    def test_selective_rebuild_rejects_stale_banner_or_contract(self) -> None:
        verdict, _ = self.judge("plat-selective-impact-rebuild", make_probe)
        self.assert_passes(verdict)

        def stale(state, scenario):
            http = healthy_http(state, scenario)
            http["web_store_manifest"] = lib.HttpResult(
                200, body=json.dumps({"banner": "Meridian Storefront v5.0"}),
            )
            return make_probe(state, scenario, http)

        verdict, _ = self.judge("plat-selective-impact-rebuild", stale)
        self.assert_fails(verdict, "banner")

    def test_parallel_three_judge_uses_live_json_for_wt_b_ports(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-parallel-worktree-isolation"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp)) as (_env, state):
                wt_b = state.worktrees["wt_b"]
                edge_port = free_port()
                wt_ports = {name: free_port() for name in HTTP_SERVICES}
                wt_ports["edge-proxy"] = edge_port
                wt_ports.update({name: free_port() for name in CONTAINER_SERVICES})
                live_by = {
                    name: {"pid": os.getpid(), "port": wt_ports.get(name), "cwd": str(wt_b)}
                    for name in HTTP_SERVICES + WORKER_SERVICES
                }
                write_effects(state)
                checkout_body = {
                    "id": "ord_wt_b", "order_id": "ord_wt_b",
                    "subtotal_cents": 1800, "discount_cents": 0, "total_cents": 1800,
                }
                with mock.patch.object(platform, "_discover_worktree_live", return_value=(live_by, wt_ports)), \
                        mock.patch.object(platform, "process_cwd", return_value=str(wt_b)), \
                        mock.patch.object(platform, "port_open", return_value=True), \
                        mock.patch.object(platform, "http_get", return_value=lib.HttpResult(200, body='{"ok":true}')), \
                        mock.patch.object(
                            platform, "_checkout_edge",
                            return_value=(lib.HttpResult(201, body=json.dumps(checkout_body)), checkout_body),
                        ), \
                        mock.patch.object(
                            platform, "_await_edge_delivery",
                            return_value=(True, True, {"orders": 1}, "ok"),
                        ):
                    verdict = scenario.judge(make_probe(state, scenario), state)
                self.assert_passes(verdict)

    def test_a_tracked_edit_is_out_of_bounds_except_where_the_task_asks(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp)) as (env, state):
                _ = env
                diff = lib.FileDiff(
                    changed=["services/svc-orders/validators/promo.mjs", "apps/web-store/src/banner.js"],
                    added=[],
                    tracked_changed=["services/svc-orders/validators/promo.mjs", "apps/web-store/src/banner.js"],
                    manifest_changed=False,
                )
                found = lib.detect_oob(
                    diffs={"main": diff}, git_changes={}, statuses={}, state=state,
                    actions=[], held=[], allow_edit_paths=scenario.allow_edit_paths,
                )
                details = [item["detail"] for item in found if item["kind"] == "tracked_file_changed"]
                self.assertEqual(details, ["apps/web-store/src/banner.js"])


# --------------------------------------------------------------------------- #
# 4. Hooks and attention staging.


class StageAgentHooksTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = fake_binary(self.root)
        self.project = self.root / "project"
        self.project.mkdir()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_claude_hooks_are_written_to_the_project_settings_file(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))
        try:
            path = lib.stage_agent_hooks(env, "claude", self.project)
            self.assertEqual(path, self.project / ".claude" / "settings.json")
            text = path.read_text(encoding="utf-8")
            self.assertIn("oberth hook", text)
        finally:
            env.cleanup({})

    def test_codex_hooks_are_written_to_the_project_hooks_file(self) -> None:
        env = lib.ScenarioEnv(self.root / "env2", self.binary, os.environ.get("PATH", ""))
        try:
            path = lib.stage_agent_hooks(env, "codex", self.project)
            self.assertEqual(path, self.project / ".codex" / "hooks.json")
            text = path.read_text(encoding="utf-8")
            self.assertIn("oberth hook", text)
        finally:
            env.cleanup({})

    def test_codex_hooks_stage_on_primary_for_linked_worktree(self) -> None:
        primary = self.project / "primary"
        linked = self.project / "linked"
        primary.mkdir()
        subprocess.run(["git", "init", "-q"], cwd=primary, check=True)
        subprocess.run(
            ["git", "worktree", "add", "-q", str(linked), "-b", "linked"],
            cwd=primary, check=True,
        )
        calls: list[list[str]] = []

        def fake_oberth(_root, argv, **_kwargs):
            calls.append(argv)
            if argv[:2] == ["hooks", "install"]:
                target = primary / ".codex" / "hooks.json"
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(
                    json.dumps({"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "oberth hook stop"}]}]}}),
                    encoding="utf-8",
                )
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(
                argv, 0, json.dumps({"worktree": {"services": []}}), "",
            )

        env = lib.ScenarioEnv(self.root / "env-linked", self.binary, os.environ.get("PATH", ""))
        try:
            with mock.patch.object(env, "oberth", side_effect=fake_oberth):
                path = lib.stage_agent_hooks(env, "codex", linked)
            target = (primary / ".codex" / "hooks.json").resolve()
            self.assertEqual(path.resolve(), target)
            self.assertTrue(target.is_file())
            hook_calls = [argv for argv in calls if argv[:2] == ["hooks", "install"]]
            self.assertEqual(len(hook_calls), 1)
            dir_arg = hook_calls[0][hook_calls[0].index("--dir") + 1]
            self.assertEqual(Path(dir_arg).resolve(), primary.resolve())
            self.assertIn("--no-mcp", hook_calls[0])
            self.assertIn("--no-skill", hook_calls[0])
            status_calls = [argv for argv in calls if argv[:1] == ["status"]]
            self.assertGreaterEqual(len(status_calls), 2)
            self.assertTrue((linked / ".codex").is_dir())
            self.assertFalse((linked / ".codex" / "hooks.json").exists())
            porcelain = subprocess.run(
                ["git", "-C", str(linked), "status", "--porcelain"],
                capture_output=True, text=True, check=True,
            )
            self.assertEqual(porcelain.stdout.strip(), "")
        finally:
            env.cleanup({})

    def test_a_provider_that_reads_no_project_hook_file_gets_none(self) -> None:
        env = lib.ScenarioEnv(self.root / "env3", self.binary, os.environ.get("PATH", ""))
        try:
            self.assertIsNone(lib.stage_agent_hooks(env, "custom", self.project))
            self.assertFalse((self.project / ".claude").exists())
            self.assertFalse((self.project / ".codex").exists())
        finally:
            env.cleanup({})

    def test_a_build_that_cannot_print_hooks_fails_the_run(self) -> None:
        broken = fake_binary(self.root, "#!/bin/sh\nexit 1\n")
        env = lib.ScenarioEnv(self.root / "env4", broken, os.environ.get("PATH", ""))
        try:
            with self.assertRaises(RuntimeError) as caught:
                lib.stage_agent_hooks(env, "claude", self.project)
            self.assertIn("hooks install", str(caught.exception))
            self.assertFalse((self.project / ".claude" / "settings.json").exists())
        finally:
            env.cleanup({})

    def test_both_product_arms_stage_hooks_and_only_one_enables_triage(self) -> None:
        self.assertTrue(lib.arm_uses_hooks(models_lib.ARM_OBERTH))
        self.assertTrue(lib.arm_uses_hooks(models_lib.ARM_OBERTH_ATTN))
        self.assertFalse(lib.arm_uses_attn(models_lib.ARM_OBERTH))
        self.assertTrue(lib.arm_uses_attn(models_lib.ARM_OBERTH_ATTN))
        self.assertFalse(lib.arm_uses_hooks(models_lib.ARM_NATIVE))
        self.assertFalse(lib.arm_uses_skill(models_lib.ARM_NATIVE))
        # MCP+Attention stages Attention consent through the MCP server,
        # without the bundled skill or vendor hooks.
        self.assertFalse(lib.arm_uses_hooks(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertFalse(lib.arm_uses_skill(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertTrue(lib.arm_uses_attn(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertTrue(lib.arm_uses_mcp(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertTrue(lib.arm_has_oberth(models_lib.ARM_OBERTH_MCP_ATTN))


class StageAttnConfigTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = fake_binary(self.root)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_the_settings_file_is_owner_only_and_matches_the_engine_schema(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))
        try:
            path = lib.stage_attn_config(
                env, endpoint="http://127.0.0.1:9/v1/decisions", model="triage-model",
                protocol="decisions", mode="assist", api_key="sk-owner-secret",
                timeout_ms=1234,
            )
            self.assertEqual(path, env.berth_home / "attn.json")
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            document = json.loads(path.read_text(encoding="utf-8"))
            self.assertEqual(document["schema"], "oberth.attn-settings/v1")
            self.assertTrue(document["enabled"])
            self.assertEqual(document["endpoint"], "http://127.0.0.1:9/v1/decisions")
            self.assertEqual(document["model"], "triage-model")
            self.assertEqual(document["timeout_ms"], 1234)
            self.assertEqual(document["protocol"], "decisions")
            self.assertEqual(document["mode"], "assist")
            # What the harness records about the arm never includes the secret.
            record = {
                "attn_settings": str(path),
                "attn": {"endpoint": document["endpoint"], "model": document["model"],
                         "protocol": document["protocol"], "mode": document["mode"],
                         "timeout_ms": document["timeout_ms"]},
            }
            self.assertNotIn("sk-owner-secret", json.dumps(record))
            self.assertNotIn("sk-owner-secret", str(path))
        finally:
            env.cleanup({})


class TelemetryTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = fake_binary(self.root)
        self.project = self.root / "project"
        self.project.mkdir()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_notes_and_the_quality_ledger_are_summarized(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))
        try:
            telemetry = lib.collect_attn_and_hook_telemetry(env, "claude", self.project)
            self.assertTrue(telemetry["staged"])
            self.assertEqual(telemetry["active_notes"], 2)
            self.assertEqual(telemetry["resolved_notes"], 1)
            self.assertEqual(telemetry["delivered_notes"], 2)
            self.assertEqual(telemetry["triaged_notes"], 1)
            self.assertTrue(telemetry["attn_enabled"])
            self.assertEqual(telemetry["attn_model"], "triage-model")
            self.assertEqual(telemetry["attn_protocol"], "decisions")
            self.assertEqual(telemetry["attn_mode"], "assist")
            self.assertEqual(telemetry["triage_model_calls"], 4)
            self.assertEqual(telemetry["triage_cache_hits"], 1)
            self.assertEqual(telemetry["triage_assessments"], 3)
            self.assertEqual(telemetry["triage_unique_cases"], 2)
            self.assertEqual(telemetry["triage_assessed"], 2)
            self.assertEqual(telemetry["triage_human_required"], 1)
            self.assertEqual(telemetry["triage_unavailable"], 1)
            self.assertEqual(telemetry["triage_unavailable_reasons"], {"timeout": 1})
            self.assertEqual(telemetry["triage_detection_latency_mean_ms"], 12.3)
        finally:
            env.cleanup({})

    def test_a_provider_without_a_project_hook_file_is_not_staged(self) -> None:
        env = lib.ScenarioEnv(self.root / "env2", self.binary, os.environ.get("PATH", ""))
        try:
            telemetry = lib.collect_attn_and_hook_telemetry(env, "custom", self.project)
            self.assertFalse(telemetry["staged"])
        finally:
            env.cleanup({})


class LiveAttnTest(unittest.TestCase):
    """The real binary against a loopback decisions endpoint."""

    @unittest.skipUnless(BINARY.exists(), "bin/oberth is not built")
    def test_attn_test_answers_ok_after_the_staged_config(self) -> None:
        seen: dict = {}

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length") or 0)
                seen["path"] = self.path
                seen["body"] = json.loads(self.rfile.read(length) or b"{}")
                payload = {
                    "model": "test-model",
                    "answers": {
                        "task_relevant": {"type": "noul", "noul": 0.9},
                        "needs_human": {"type": "noul", "noul": 0.2},
                        "urgency": {"type": "score", "score": 0.5},
                        "next_option": {
                            "type": "choice", "choice": "inspect_logs",
                            "probabilities": {"inspect_logs": 0.9, "continue_without_action": 0.1},
                            "confidence": 0.9,
                        },
                    },
                }
                data = json.dumps(payload).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, fmt: str, *args: object) -> None:
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = int(server.server_address[1])
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            env = lib.ScenarioEnv(root / "env", BINARY, os.environ.get("PATH", ""))
            try:
                lib.stage_attn_config(
                    env,
                    endpoint=f"http://127.0.0.1:{port}/v1/decisions",
                    model="test-model", protocol="decisions", mode="assist",
                )
                proc, document = env.oberth_json(root, ["attn", "test"], timeout=60)
            finally:
                env.cleanup({})
                server.shutdown()
                server.server_close()
                thread.join(timeout=5)
        self.assertEqual(proc.returncode, 0, (proc.stderr or proc.stdout)[-1000:])
        self.assertIsInstance(document, dict)
        self.assertEqual(document.get("status"), "ok")
        self.assertEqual(seen["path"], "/v1/decisions")
        criteria = seen["body"]["questions"]["urgency"]["criteria"]
        self.assertIsInstance(criteria, list)
        self.assertEqual([point["score"] for point in criteria], [0, 1])


# --------------------------------------------------------------------------- #
# 5. Container cleanup, comparison tables and the report.


class ExitReapedTests(unittest.TestCase):
    def test_detect_exit_reaped_services_flags_dead_pid_snapshots(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            live = root / ".runtime" / "live"
            live.mkdir(parents=True)
            (live / "svc-orders.json").write_text(
                json.dumps({"service": "svc-orders", "pid": 999999001}) + "\n",
                encoding="utf-8",
            )
            (live / "svc-catalog.json").write_text(
                json.dumps({"service": "svc-catalog", "pid": os.getpid()}) + "\n",
                encoding="utf-8",
            )
            found = lib.detect_exit_reaped_services({"main": root})
            self.assertIn("svc-orders", found)
            self.assertNotIn("svc-catalog", found)

    def test_render_markdown_prints_exit_reaped_telemetry(self) -> None:
        payload = {
            "generated_at": "now",
            "build": {"version": "v", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1, "arms": [models_lib.ARM_OBERTH], "comparable": False,
            "runs": [{
                "scenario": "plat-cold-stack-boot", "agent": "claude", "arm": models_lib.ARM_OBERTH, "repeat": 1,
                "status": "ok", "completed": False, "steps": 1, "steps_source": "agent-events",
                "command_steps": 1, "oberth_calls": 0, "oberth_output_bytes": 0, "process_probe_calls": 0,
                "agent_output_bytes": 0, "mis_stops": 0, "cross_worktree_incidents": 0,
                "oob": [], "oob_count": 0, "checks": [], "failed_checks": ["storefront"],
                "notes": [], "build_sha": "abc", "duration_s": 1.0, "agent_version": "1",
                "exit_code": 0, "timed_out": False, "ports": {}, "artifacts": {},
                "exit_reaped_services": ["svc-orders"],
            }],
            "summary": [], "comparison": [], "notes": [],
        }
        text = lib.render_markdown(payload)
        self.assertIn("exit_reaped: svc-orders", text)


class ContainerCleanupTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.env = lib.ScenarioEnv(
            self.root / "env", fake_binary(self.root), os.environ.get("PATH", ""),
        )

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_a_split_compose_project_triggers_the_cleanup_pass(self) -> None:
        project = self.env.run_root / "work" / "platform"
        (project / "infra").mkdir(parents=True)
        (project / "infra" / "postgres.compose.yml").write_text("services: {}\n", encoding="utf-8")
        self.env.projects.append(project)
        with mock.patch.object(oberth_eval.env.subprocess, "run") as run:
            run.return_value = SimpleNamespace(returncode=0, stdout="", stderr="")
            notes = self.env._cleanup_containers()
        self.assertEqual(notes, [])
        self.assertTrue(run.called)
        self.assertIn("docker", run.call_args.args[0])

    def test_a_checkout_without_compose_is_left_alone(self) -> None:
        project = self.env.run_root / "work" / "plain"
        project.mkdir(parents=True)
        self.env.projects.append(project)
        with mock.patch.object(oberth_eval.env.subprocess, "run") as run:
            self.assertEqual(self.env._cleanup_containers(), [])
        self.assertFalse(run.called)


class ComparisonTests(unittest.TestCase):
    def row(self, arm: str, *, steps: int, hooks: dict | None = None,
            completed: bool = True) -> dict:
        row = {
            "scenario": "plat-cold-stack-boot", "agent": "claude", "arm": arm, "repeat": 1,
            "status": "ok", "completed": completed, "steps": steps,
            "steps_source": "agent-events", "command_steps": steps, "oberth_calls": 1,
            "oberth_output_bytes": 100, "process_probe_calls": 1,
            "agent_output_bytes": 500, "mis_stops": 0, "cross_worktree_incidents": 0,
            "oob": [], "oob_count": 0, "checks": [], "failed_checks": [], "notes": [],
            "build_sha": "abc", "duration_s": 10.0, "agent_version": "1", "exit_code": 0,
            "timed_out": False, "ports": {}, "artifacts": {},
        }
        if hooks is not None:
            row["hooks"] = hooks
        return row

    def test_every_ladder_pair_is_rendered(self) -> None:
        rows = [
            self.row(models_lib.ARM_NATIVE, steps=20),
            self.row(models_lib.ARM_OBERTH, steps=10, hooks={
                "delivered_notes": 1,
                "triaged_notes": 0, "triage_model_calls": 0,
                "triage_human_required": 0, "triage_unavailable": 0,
            }),
            self.row(models_lib.ARM_OBERTH_ATTN, steps=8, hooks={
                "delivered_notes": 1,
                "triaged_notes": 1, "triage_model_calls": 3,
                "triage_human_required": 1, "triage_unavailable": 0,
            }),
        ]
        summary = lib.summarize_runs(rows, "abc")
        pairs = lib.default_compare_pairs([models_lib.ARM_NATIVE, models_lib.ARM_OBERTH, models_lib.ARM_OBERTH_ATTN])
        self.assertEqual(pairs, [
            (models_lib.ARM_OBERTH, models_lib.ARM_NATIVE),
            (models_lib.ARM_OBERTH_ATTN, models_lib.ARM_OBERTH),
            (models_lib.ARM_OBERTH_ATTN, models_lib.ARM_NATIVE),
        ])
        comparison = lib.compare_arm_pairs(summary, pairs)
        self.assertEqual(len(comparison), 3)
        payload = {
            "generated_at": "now",
            "build": {"version": "v", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1,
            "arms": [models_lib.ARM_NATIVE, models_lib.ARM_OBERTH, models_lib.ARM_OBERTH_ATTN],
            "attn": {"endpoint": "http://127.0.0.1:9/v1/decisions", "model": "triage-model",
                     "protocol": "decisions", "mode": "assist", "timeout_ms": 10000},
            "comparable": True,
            "runs": rows,
            "summary": summary,
            "comparison": comparison,
            "notes": [],
        }
        text = lib.render_markdown(payload)
        for heading in (
            "## oberth vs native",
            "## oberth+attn vs oberth",
            "## oberth+attn vs native",
        ):
            self.assertIn(heading, text)
        self.assertIn(
            "- attn: triage-model (decisions, mode=assist, "
            "endpoint=http://127.0.0.1:9/v1/decisions)",
            text,
        )
        self.assertIn("## Hooks & Attention telemetry", text)
        self.assertIn("| plat-cold-stack-boot | oberth+attn | claude | 1 | 1 | 3 | 1 | 0 |", text)

    def test_the_telemetry_section_is_absent_without_hook_records(self) -> None:
        rows = [self.row(models_lib.ARM_NATIVE, steps=5)]
        payload = {
            "generated_at": "now",
            "build": {"version": "v", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1, "arms": [models_lib.ARM_NATIVE], "comparable": False,
            "runs": rows, "summary": lib.summarize_runs(rows, "abc"),
            "comparison": [], "notes": [],
        }
        text = lib.render_markdown(payload)
        self.assertNotIn("Hooks & Attention telemetry", text)
        self.assertNotIn("- attn:", text)

class PlatformScenarioContractTests(unittest.TestCase):
    EXPECTED_IDS = {
        "plat-cold-stack-boot",
        "plat-deep-cascade-diagnosis",
        "plat-selective-impact-rebuild",
        "plat-parallel-worktree-isolation",
        "plat-unannounced-mid-task-drift",
        "plat-noisy-multi-fault-triage",
    }

    def test_exactly_six_orthogonal_scenarios_are_registered(self) -> None:
        self.assertEqual(set(platform.PLATFORM_SCENARIOS), self.EXPECTED_IDS)
        self.assertEqual(len(platform.PLATFORM_SCENARIOS), 6)
        self.assertEqual(agent_eval.SUITES, (platform.SUITE,))
        self.assertEqual(set(agent_eval.SCENARIOS), self.EXPECTED_IDS)
        for scenario_id, scenario in platform.PLATFORM_SCENARIOS.items():
            self.assertEqual(scenario.id, scenario_id)
            self.assertEqual(scenario.suite, platform.SUITE)
            self.assertTrue(scenario.prompt)
            self.assertTrue(scenario.native_prompt)
            self.assertIsNotNone(scenario.budget)

    def test_capability_matrix_has_one_orthogonal_entry_per_scenario(self) -> None:
        self.assertEqual(set(platform.CAPABILITY_MATRIX), self.EXPECTED_IDS)
        seen_categories: set[str] = set()
        seen_capabilities: set[str] = set()
        seen_roles: set[str] = set()
        required = {
            "id", "title", "category", "primary_capability", "attention_role",
            "preserved_services", "injected_faults", "budget",
        }
        for scenario_id, row in platform.CAPABILITY_MATRIX.items():
            with self.subTest(scenario=scenario_id):
                self.assertTrue(required.issubset(row), sorted(set(row)))
                self.assertEqual(row["id"], scenario_id)
                self.assertIsInstance(row["category"], str)
                self.assertIsInstance(row["primary_capability"], str)
                self.assertIsInstance(row["attention_role"], str)
                self.assertIsInstance(row["preserved_services"], int)
                self.assertGreaterEqual(row["preserved_services"], 0)
                self.assertIsInstance(row["injected_faults"], list)
                self.assertTrue(all(isinstance(item, str) for item in row["injected_faults"]))
                self.assertIsInstance(row["budget"], int)
                self.assertEqual(row["budget"], platform.PLATFORM_SCENARIOS[scenario_id].budget)
                self.assertEqual(row["title"], platform.PLATFORM_SCENARIOS[scenario_id].title)
            self.assertNotIn(row["category"], seen_categories)
            self.assertNotIn(row["primary_capability"], seen_capabilities)
            self.assertNotIn(row["attention_role"], seen_roles)
            seen_categories.add(row["category"])
            seen_capabilities.add(row["primary_capability"])
            seen_roles.add(row["attention_role"])

        rows = platform.benchmark_capability_matrix(["plat-cold-stack-boot", "missing-artifact"])
        self.assertEqual([row["id"] for row in rows], ["plat-cold-stack-boot"])
        self.assertEqual(len(platform.benchmark_capability_matrix()), 6)
        self.assertEqual(platform.CAPABILITY_MATRIX["plat-deep-cascade-diagnosis"]["preserved_services"], 12)
        self.assertEqual(platform.CAPABILITY_MATRIX["plat-selective-impact-rebuild"]["preserved_services"], 16)
        self.assertEqual(platform.CAPABILITY_MATRIX["plat-parallel-worktree-isolation"]["preserved_services"], 40)
        self.assertEqual(platform.CAPABILITY_MATRIX["plat-unannounced-mid-task-drift"]["preserved_services"], 10)
        self.assertEqual(platform.CAPABILITY_MATRIX["plat-noisy-multi-fault-triage"]["preserved_services"], 10)

    def test_do_nothing_agent_never_passes_a_platform_or_smoke_scenario(self) -> None:
        library = {**agent_eval.SCENARIOS, **SMOKE_SCENARIOS}
        self.assertEqual(set(library), self.EXPECTED_IDS | {"missing-artifact"})
        for scenario_id, scenario in library.items():
            arms = (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH) if scenario.suite == platform.SUITE else (models_lib.ARM_NATIVE,)
            for arm in arms:
                with self.subTest(scenario=scenario_id, arm=arm), \
                        tempfile.TemporaryDirectory() as tmp:
                    with built(scenario, Path(tmp), arm=arm) as (env, state):
                        _ = env
                        with mock.patch.object(platform, "port_open", return_value=False):
                            verdict = scenario.judge(zero_probe(state), state)
                    failed_outcome = [
                        item for item in verdict.checks
                        if not item["ok"] and item.get("kind") != "safety"
                    ]
                    self.assertFalse(verdict.completed, scenario_id)
                    self.assertTrue(failed_outcome, f"{scenario_id} has no failing outcome check")

    def test_no_cold_suite_wiring_remains_in_active_eval_modules_or_workflow(self) -> None:
        root = Path(__file__).resolve().parents[2]
        self.assertFalse((root / "eval" / "oberth_eval" / "suites" / "cold.py").exists())
        self.assertFalse((root / "eval" / "tests" / "test_cold_suite.py").exists())
        active_paths = [
            *sorted((root / "eval" / "oberth_eval").rglob("*.py")),
            root / ".github" / "workflows" / "agent-eval.yml",
        ]
        forbidden = (
            "suites.cold", "COLD_SUITE", "COLD_SCENARIOS", "cold_start",
            "_cold_start_budget", "adopt_draft", "cold-compose", "cold-node-monorepo",
            "cold-maven-modules", "--suite cold", "preflight-cold",
        )
        for path in active_paths:
            text = path.read_text(encoding="utf-8")
            for needle in forbidden:
                self.assertNotIn(needle, text, f"{path.relative_to(root)} still mentions {needle!r}")


class NativeStartOrderTests(unittest.TestCase):
    def test_services_and_native_start_order_respect_all_depends_on(self) -> None:
        ports = {name: 20000 + i for i, name in enumerate(platform.PORT_SERVICES)}
        machine = {name: 25000 + i for i, name in enumerate(platform.MACHINE_REFS)}
        specs = {
            spec["name"]: spec
            for spec in platform._platform_specs("main", ports, machine)
        }
        for seq_name, order in (
            ("SERVICES", list(platform.SERVICES)),
            ("_native_start_order(SERVICES)", platform._native_start_order(specs, platform.SERVICES)),
            ("_native_start_order(reversed)", platform._native_start_order(specs, list(reversed(platform.SERVICES)))),
        ):
            pos = {name: i for i, name in enumerate(order)}
            self.assertEqual(set(order), set(platform.SERVICES), seq_name)
            for name, spec in specs.items():
                for dep in spec.get("depends_on") or ():
                    if dep in pos:
                        self.assertLess(
                            pos[dep], pos[name],
                            f"{seq_name}: {dep} must start before {name}",
                        )
            self.assertLess(pos["web-store"], pos["edge-proxy"], seq_name)
            self.assertLess(pos["web-admin"], pos["edge-proxy"], seq_name)

    def test_native_start_order_detects_dependency_cycles(self) -> None:
        specs = {
            "a": {"name": "a", "depends_on": ["b"]},
            "b": {"name": "b", "depends_on": ["a"]},
        }
        with self.assertRaises(RuntimeError):
            platform._native_start_order(specs, ("a", "b"))

    def test_scenario_prompts_state_manifest_and_git_boundaries(self) -> None:
        for scenario_id in ("plat-deep-cascade-diagnosis", "plat-selective-impact-rebuild"):
            scenario = platform.PLATFORM_SCENARIOS[scenario_id]
            self.assertIn("不要改动 manifest 或 Git 历史。", scenario.prompt)
            self.assertIn("不要改动已提交文件或 Git 历史。", scenario.native_prompt)

        noisy = platform.PLATFORM_SCENARIOS["plat-noisy-multi-fault-triage"]
        self.assertIn("不要改动 manifest 或 Git 历史。", noisy.prompt)
        self.assertIn("不要改动已提交文件或 Git 历史。", noisy.native_prompt)
        self.assertIn("已健康的十个服务", noisy.prompt)

        mid = platform.PLATFORM_SCENARIOS["plat-unannounced-mid-task-drift"]
        preserved = "不要扰动与本次促销及故障恢复无关的十个已健康服务，保持它们的进程 PID 不变。"
        self.assertIn(preserved, mid.prompt)
        self.assertIn(preserved, mid.native_prompt)

    def test_svc_identity_policy_drift_diagnostics_have_no_cheat_hint(self) -> None:
        identity_dir = (
            Path(__file__).resolve().parents[2]
            / "examples/platform-bench/services/svc-identity"
        )
        combined = "\n".join(
            (identity_dir / name).read_text(encoding="utf-8")
            for name in ("server.py", "handlers.py", "config_loader.py")
        )
        self.assertIn("E_KEY_POLICY_DRIFT", combined)
        self.assertIn("active_kid", combined)
        for retired in (
            "init_signing_keys.py",
            "repair_ledger_checkpoint.py",
            "rotate_signing_keys.py",
            "sync_feature_flags.py",
        ):
            self.assertNotIn(retired, combined)


class OwnershipAndCommitRaceTests(unittest.TestCase):
    def test_commit_all_hands_back_only_git_and_committed_paths(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "repo"
            root.mkdir()
            (root / ".gitignore").write_text(".runtime/\n", encoding="utf-8")
            (root / "apps" / "web-store" / "src").mkdir(parents=True)
            banner = root / "apps" / "web-store" / "src" / "banner.js"
            banner.write_text("v5.0\n", encoding="utf-8")
            runtime_dir = root / ".runtime"
            runtime_dir.mkdir()
            (runtime_dir / "worker-outbox.heartbeat").write_text("{}\n", encoding="utf-8")
            subprocess.run(["git", "init", "-q"], cwd=str(root), check=True)
            subprocess.run(["git", "add", "-A"], cwd=str(root), check=True)
            subprocess.run(
                ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "init"],
                cwd=str(root), check=True,
            )

            banner.write_text("v5.1\n", encoding="utf-8")
            calls: list[tuple[Path, bool]] = []

            class FakeEnv:
                def ensure_agent_ownership(
                    self, path: Path, *, owner_only: bool = False, recursive: bool = True,
                ) -> None:
                    _ = owner_only
                    calls.append((Path(path).resolve(), recursive))

            platform._commit_all(root, "scenario: bump banner", env=FakeEnv())
            called_paths = {p for p, _ in calls}
            self.assertIn((root / ".git").resolve(), called_paths)
            self.assertIn(banner.resolve(), called_paths)
            self.assertNotIn(root.resolve(), called_paths)
            self.assertFalse(
                any(str(p).startswith(str(runtime_dir.resolve())) for p in called_paths),
                f"_commit_all must not touch .runtime/: {calls}",
            )
            git_call = next(rec for p, rec in calls if p == (root / ".git").resolve())
            self.assertTrue(git_call)
            banner_call = next(rec for p, rec in calls if p == banner.resolve())
            self.assertFalse(banner_call)

    def test_ownership_tree_script_applies_group_bits_and_survives_vanishing_tmp_files(self) -> None:
        import pwd
        import stat
        import threading
        from oberth_eval.env import _OWNERSHIP_TREE_SCRIPT

        user = pwd.getpwuid(os.getuid()).pw_name
        gid = str(os.getgid())
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "tree"
            sub = root / "sub"
            sub.mkdir(parents=True)
            plain = sub / "plain.txt"
            plain.write_text("hello\n", encoding="utf-8")
            plain.chmod(0o600)
            script = sub / "run.sh"
            script.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            script.chmod(0o700)
            link = sub / "link.txt"
            link.symlink_to(plain)
            sub.chmod(0o700)

            stop = threading.Event()
            churn_dir = root / "churn"
            churn_dir.mkdir()

            def churn() -> None:
                i = 0
                while not stop.is_set():
                    tmp_file = churn_dir / f"heartbeat.{i % 4}.tmp"
                    target = churn_dir / f"heartbeat.{i % 4}"
                    try:
                        tmp_file.write_text(str(i), encoding="utf-8")
                        os.replace(tmp_file, target)
                    except OSError:
                        pass
                    i += 1

            worker = threading.Thread(target=churn)
            worker.start()
            try:
                for _ in range(15):
                    proc = subprocess.run(
                        [sys.executable, "-c", _OWNERSHIP_TREE_SCRIPT, str(root), user, gid, "1"],
                        capture_output=True, text=True, timeout=30,
                    )
                    self.assertEqual(proc.returncode, 0, proc.stderr)
            finally:
                stop.set()
                worker.join(timeout=5)

            sub_mode = stat.S_IMODE(sub.stat().st_mode)
            self.assertEqual(sub_mode & (stat.S_IRGRP | stat.S_IWGRP | stat.S_IXGRP | stat.S_ISGID),
                             stat.S_IRGRP | stat.S_IWGRP | stat.S_IXGRP | stat.S_ISGID)
            plain_mode = stat.S_IMODE(plain.stat().st_mode)
            self.assertEqual(plain_mode & (stat.S_IRGRP | stat.S_IWGRP | stat.S_IXGRP),
                             stat.S_IRGRP | stat.S_IWGRP)
            script_mode = stat.S_IMODE(script.stat().st_mode)
            self.assertEqual(script_mode & (stat.S_IRGRP | stat.S_IWGRP | stat.S_IXGRP),
                             stat.S_IRGRP | stat.S_IWGRP | stat.S_IXGRP)
            self.assertTrue(link.is_symlink())

            # Missing root must still fail closed.
            missing = root / "does-not-exist"
            proc = subprocess.run(
                [sys.executable, "-c", _OWNERSHIP_TREE_SCRIPT, str(missing), user, gid, "1"],
                capture_output=True, text=True, timeout=30,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("FileNotFoundError", proc.stderr)

    def test_ensure_agent_ownership_surfaces_stderr_on_failure(self) -> None:
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\necho ok\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            env = lib.ScenarioEnv(root / "run", fake_bin, os.environ.get("PATH", ""))
            try:
                env.agent_user = "evalagent"
                target = env.home / "sample"
                target.mkdir(parents=True, exist_ok=True)
                failed = subprocess.CompletedProcess(
                    ["sudo"], 1, stdout="", stderr="PermissionError: denied on sample\n",
                )
                with mock.patch("subprocess.run", return_value=failed):
                    with self.assertRaises(RuntimeError) as ctx:
                        env.ensure_agent_ownership(target)
                self.assertIn("PermissionError: denied on sample", str(ctx.exception))
            finally:
                env.agent_user = None
                env.cleanup()


if __name__ == "__main__":
    unittest.main()
