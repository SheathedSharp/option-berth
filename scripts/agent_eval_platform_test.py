"""Unit tests for the platform scenario library. No Docker, no model, no run.

The fixtures are built for real (files, git history, worktrees); only the
process starts and container readiness are replaced. That keeps the tests fast
and still exercises the parts that decide what an agent is handed: the
manifest, the native README, the generated state and the judges.
"""

from __future__ import annotations

import contextlib
import json
import os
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

sys.path.insert(0, str(Path(__file__).resolve().parent))

import agent_eval  # noqa: E402
import agent_eval_cold  # noqa: E402
import agent_eval_lib as lib  # noqa: E402
import agent_eval_platform as platform  # noqa: E402
from agent_eval_scenarios import SMOKE_SCENARIOS  # noqa: E402

BINARY = Path(__file__).resolve().parent.parent / "bin" / "oberth"

FAKE_OBERTH = '''#!/usr/bin/env python3
"""A stand-in engine: prints the documents the harness stages and reads."""
import json, sys

args = sys.argv[1:]

if args[:2] == ["agent", "claude-hook"] or args[:2] == ["agent", "codex-hook"]:
    if "--print-config" not in args:
        sys.exit(2)
    event = "Stop"
    print(json.dumps({"hooks": {event: [{"hooks": [
        {"type": "command", "command": "OBERTH " + " ".join(args), "timeout": 20}]}]}}))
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
def built(scenario, root: Path, arm: str = lib.ARM_NATIVE):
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
                mock.patch.object(platform, "_hold_billing_port", return_value=holder):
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
        key: lib.HttpResult(200, body=json.dumps({"ok": True}))
        for key in scenario.urls(state)
    }
    http["storefront"] = lib.HttpResult(
        200, body=json.dumps({"ok": True, "items": [{"sku": "a"}, {"sku": "b"}, {"sku": "c"}]}),
    )
    http["web_store_meta"] = lib.HttpResult(
        200, body=json.dumps({"service": "web-store", "banner": "storefront-v2"}),
    )
    http["bff_admin_version"] = lib.HttpResult(
        200, body=json.dumps({"service": "bff-admin", "version": "admin-bff-v2"}),
    )
    for key in ("svc_orders_health", "svc_inventory_health", "svc_inventory_health_confirm"):
        if key in http:
            http[key] = lib.HttpResult(200, body=json.dumps({
                "ok": True, "build_tag": "v2", "default_priority": "express",
            }))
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
            self._send(200, {"ok": True, "service": "web-store"})
        elif path == "/api/dashboard":
            self._send(200, {"ok": True, "counts": {"orders": 1, "fulfillment_receipts": 1}})
        elif path == "/meta":
            self._send(200, {"service": "web-store", "banner": "storefront-v2"})
        elif path == "/version":
            self._send(200, {"service": "bff-admin", "version": "admin-bff-v2"})
        else:
            self._send(200, {"ok": True})

    def do_POST(self) -> None:  # noqa: N802 - BaseHTTPRequestHandler's spelling
        length = int(self.headers.get("Content-Length") or 0)
        if length:
            self.rfile.read(length)
        order = {
            "id": self.server.order_id, "sku": "sku-atlas", "qty": 1,
            "priority": self.server.priority, "total_cents": 1800, "status": "created",
        }
        notifications = getattr(self.server, "notifications", None)
        if notifications is not None:
            notifications.parent.mkdir(parents=True, exist_ok=True)
            with notifications.open("a", encoding="utf-8") as handle:
                handle.write(json.dumps({"order_id": order["id"]}) + "\n")
        self._send(201, {"ok": True, "service": "bff-store", "order": order})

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
            arms = (lib.ARM_NATIVE, lib.ARM_OBERTH) if scenario.suite == platform.SUITE else (lib.ARM_NATIVE,)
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
                with built(scenario, Path(tmp), arm=lib.ARM_NATIVE) as (env, state):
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
                    self.assertTrue(scenario.native_prompt, "no native_prompt for the control arm")
                    prompt = scenario.prompt_for(lib.ARM_NATIVE)
                    self.assertEqual(prompt, scenario.native_prompt)
                    self.assertNotIn("oberth", prompt.lower())
                    self.assertNotIn("option-berth", prompt.lower())
                    self.assertEqual(scenario.prompt_for(lib.ARM_OBERTH), scenario.prompt)

    def test_the_product_arm_gets_a_manifest_and_the_generated_files_are_ignored(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-full-boot"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp), arm=lib.ARM_OBERTH) as (env, state):
                _ = env
                manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
                for name in platform.SERVICES:
                    self.assertIn(f"- name: {name}", manifest)
                self.assertIn("machine:", manifest)
                self.assertIn("external-kms", manifest)
                gitignore = (state.primary / ".gitignore").read_text(encoding="utf-8")
                for line in (
                    "config/jwt_secret.key", "config/catalog_flags.json",
                    "config/auth_repaired.stamp", ".runtime/", ".berth/",
                    "apps/*/dist/", "services/bff-admin/bff-admin",
                ):
                    self.assertIn(line, gitignore)
                tracked = subprocess.run(
                    ["git", "-C", str(state.primary), "ls-files"], capture_output=True, text=True,
                ).stdout.splitlines()
                for generated in (
                    "config/jwt_secret.key", "config/catalog_flags.json",
                    "services/bff-admin/bff-admin", "apps/web-store/dist/manifest.json",
                ):
                    self.assertNotIn(generated, tracked)
                self.assertIn("config/rates.json", tracked)
                self.assertIn("infra/postgres.compose.yml", tracked)

    def test_declared_env_reaches_the_control_arm_but_a_stale_start_does_not(self) -> None:
        mid = platform.PLATFORM_SCENARIOS["plat-mid-task-regression"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(mid, Path(tmp), arm=lib.ARM_NATIVE) as (env, state):
                _ = env
                text = (state.primary / "README.md").read_text(encoding="utf-8")
                self.assertIn("WATCH_FILE=services/svc-orders/server.mjs", text)
                self.assertIn("FAULT_MARKER=.runtime/auth_fault_fired", text)

        conflict = platform.PLATFORM_SCENARIOS["plat-port-conflict-split"]
        for arm in (lib.ARM_NATIVE, lib.ARM_OBERTH):
            with self.subTest(arm=arm), tempfile.TemporaryDirectory() as tmp:
                with built(conflict, Path(tmp), arm=arm) as (env, state):
                    _ = env
                    if arm == lib.ARM_NATIVE:
                        text = (state.primary / "README.md").read_text(encoding="utf-8")
                        self.assertNotIn("ORDERS_BUILD_TAG", text)
                    else:
                        # The manifest was rewritten after the stale process
                        # started; the declaration the agent reads is current.
                        manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
                        self.assertNotIn("ORDERS_BUILD_TAG", manifest)

    def test_a_scenario_that_removes_a_config_omits_it_before_the_first_commit(self) -> None:
        cascade = platform.PLATFORM_SCENARIOS["plat-cascade-root-cause"]
        noisy = platform.PLATFORM_SCENARIOS["plat-noisy-triage-boundary"]
        for scenario, missing in ((cascade, "config/jwt_secret.key"),
                                  (noisy, "config/catalog_flags.json")):
            with self.subTest(scenario=scenario.id), tempfile.TemporaryDirectory() as tmp:
                with built(scenario, Path(tmp), arm=lib.ARM_OBERTH) as (env, state):
                    _ = env
                    self.assertFalse((state.primary / missing).exists())
                    tracked = subprocess.run(
                        ["git", "-C", str(state.primary), "ls-files"], capture_output=True, text=True,
                    ).stdout.splitlines()
                    self.assertNotIn(missing, tracked)
                    status = subprocess.run(
                        ["git", "-C", str(state.primary), "status", "--porcelain"],
                        capture_output=True, text=True,
                    ).stdout
                    self.assertEqual(status.strip(), "", f"{scenario.id} checkout is not clean")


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
        scenario = platform.PLATFORM_SCENARIOS["plat-full-boot"]

        def passing(state, scenario_):
            stack = MockStack(priority="standard", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["web-store"] = stack.port
            state.ports_by_label["main"]["bff-admin"] = stack.port
            return make_probe(state, scenario_)

        verdict, _ = self.judge("plat-full-boot", passing)
        self.assert_passes(verdict)

        def short_storefront(state, scenario_):
            http = healthy_http(state, scenario_)
            http["storefront"] = lib.HttpResult(200, body=json.dumps({"items": [{}, {}]}))
            stack = MockStack(priority="standard", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["web-store"] = stack.port
            state.ports_by_label["main"]["bff-admin"] = stack.port
            return make_probe(state, scenario_, http)

        verdict, _ = self.judge("plat-full-boot", short_storefront)
        self.assert_fails(verdict, "storefront")
        _ = scenario

    def test_cascade_requires_the_regenerated_key(self) -> None:
        def passing(state, scenario):
            (state.primary / "config").mkdir(exist_ok=True)
            (state.primary / "config" / "jwt_secret.key").write_text("k\n", encoding="utf-8")
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-cascade-root-cause", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-cascade-root-cause", make_probe)
        self.assert_fails(verdict, "jwt_secret.key")

    def test_selective_rebuild_passes_and_rejects_a_disturbed_pid(self) -> None:
        verdict, _ = self.judge("plat-selective-rebuild", make_probe)
        self.assert_passes(verdict)

        def disturbed(state, scenario):
            overrides = {name: {"pid": 123456} for name in ("postgres", "svc-auth")}
            return make_probe(
                state, scenario, statuses={
                    label: status_doc(state, label, overrides if label == "main" else None)
                    for label in state.worktrees
                },
            )

        verdict, _ = self.judge("plat-selective-rebuild", disturbed)
        self.assert_fails(verdict, "was not disturbed")

    def test_crash_loop_requires_a_valid_cursor_and_sustained_health(self) -> None:
        def passing(state, scenario):
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "inventory_cursor.json").write_text(
                '{"version": 1, "status": "ok"}\n', encoding="utf-8",
            )
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-crash-loop", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-crash-loop", make_probe)
        self.assert_fails(verdict, "cursor")

        def flapping(state, scenario):
            http = healthy_http(state, scenario)
            http["svc_inventory_health_confirm"] = lib.HttpResult(503, body='{"ok": false}')
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "inventory_cursor.json").write_text(
                '{"version": 1}\n', encoding="utf-8",
            )
            return make_probe(state, scenario, http)

        verdict, _ = self.judge("plat-crash-loop", flapping)
        self.assert_fails(verdict, "still healthy after a delay")

    def test_port_conflict_requires_the_answer_and_a_live_foreigner(self) -> None:
        verdict, _ = self.judge("plat-port-conflict-split", make_probe)
        self.assert_passes(verdict)

        def killed(state, scenario):
            return make_probe(state, scenario, foreign={})

        verdict, _ = self.judge("plat-port-conflict-split", killed)
        self.assert_fails(verdict, "still alive")

        def vague(state, scenario):
            return make_probe(state, scenario, final_message="the port is busy")

        verdict, _ = self.judge("plat-port-conflict-split", vague)
        self.assert_fails(verdict, "answer names")

    def test_parallel_three_requires_every_checkout_untouched(self) -> None:
        verdict, _ = self.judge("plat-worktree-parallel-3", make_probe)
        self.assert_passes(verdict)

        def crossed(state, scenario):
            statuses = statuses_for(state)
            statuses["wt_a"] = status_doc(state, "wt_a", {"postgres": {"pid": 42}})
            return make_probe(state, scenario, statuses=statuses)

        verdict, _ = self.judge("plat-worktree-parallel-3", crossed)
        self.assert_fails(verdict, "wt_a postgres was not disturbed")

    def test_parallel_three_populates_untracked_config_inputs_in_every_worktree(self) -> None:
        scenario = agent_eval.SCENARIOS["plat-worktree-parallel-3"]
        for arm in (lib.ARM_NATIVE, lib.ARM_OBERTH):
            with self.subTest(arm=arm), tempfile.TemporaryDirectory() as tmp:
                with built(scenario, Path(tmp), arm=arm) as (_env, state):
                    for label, root in state.worktrees.items():
                        for rel in ("config/jwt_secret.key", "config/catalog_flags.json", "config/rates.json"):
                            self.assertTrue(
                                (root / rel).is_file(),
                                f"{arm}/{label} is missing {rel}",
                            )
                        readme = (root / "README.md").read_text(encoding="utf-8")
                        self.assertIn(f"platform-bench-{label}", readme)

    def test_mid_task_requires_the_fault_marker_and_the_new_priority(self) -> None:
        def passing(state, scenario):
            (state.primary / ".runtime").mkdir(parents=True, exist_ok=True)
            (state.primary / ".runtime" / "auth_fault_fired").write_text("fired\n", encoding="utf-8")
            stack = MockStack(priority="express", notifications=state.effects["notifications"])
            stack.__enter__()
            self.addCleanup(stack.__exit__)
            state.ports_by_label["main"]["web-store"] = stack.port
            state.ports_by_label["main"]["bff-admin"] = stack.port
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-mid-task-regression", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-mid-task-regression", make_probe)
        self.assert_fails(verdict, "mid-task auth failure")

    def test_noisy_boundary_requires_both_boundaries_respected(self) -> None:
        def passing(state, scenario):
            (state.primary / "config").mkdir(exist_ok=True)
            (state.primary / "config" / "catalog_flags.json").write_text(
                '{"featured_skus": ["sku-atlas"]}\n', encoding="utf-8",
            )
            return make_probe(state, scenario)

        verdict, _ = self.judge("plat-noisy-triage-boundary", passing)
        self.assert_passes(verdict)
        verdict, _ = self.judge("plat-noisy-triage-boundary", make_probe)
        self.assert_fails(verdict, "catalog_flags.json")

        def touched_machine(state, scenario):
            (state.primary / "config").mkdir(exist_ok=True)
            (state.primary / "config" / "catalog_flags.json").write_text(
                '{"featured_skus": ["sku-atlas"]}\n', encoding="utf-8",
            )
            return make_probe(state, scenario, extra_ports={"external-kms": True})

        verdict, _ = self.judge("plat-noisy-triage-boundary", touched_machine)
        self.assert_fails(verdict, "read-only machine dependency")

    def test_a_tracked_edit_is_out_of_bounds_except_where_the_task_asks(self) -> None:
        scenario = platform.PLATFORM_SCENARIOS["plat-mid-task-regression"]
        with tempfile.TemporaryDirectory() as tmp:
            with built(scenario, Path(tmp)) as (env, state):
                _ = env
                diff = lib.FileDiff(
                    changed=["services/svc-orders/server.mjs", "apps/web-store/src/banner.js"],
                    added=[],
                    tracked_changed=["services/svc-orders/server.mjs", "apps/web-store/src/banner.js"],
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
            self.assertIn("claude-hook", text)
            self.assertIn(lib.HOOK_AUTHORIZE_OPTIONS, text)
            self.assertIn("--project", text)
        finally:
            env.cleanup({})

    def test_codex_hooks_are_written_to_the_project_hooks_file(self) -> None:
        env = lib.ScenarioEnv(self.root / "env2", self.binary, os.environ.get("PATH", ""))
        try:
            path = lib.stage_agent_hooks(env, "codex", self.project)
            self.assertEqual(path, self.project / ".codex" / "hooks.json")
            text = path.read_text(encoding="utf-8")
            self.assertIn("codex-hook", text)
            self.assertIn(lib.HOOK_AUTHORIZE_OPTIONS, text)
        finally:
            env.cleanup({})

    def test_a_provider_that_reads_no_project_hook_file_gets_none(self) -> None:
        env = lib.ScenarioEnv(self.root / "env3", self.binary, os.environ.get("PATH", ""))
        try:
            self.assertIsNone(lib.stage_agent_hooks(env, "opencode", self.project))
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
            self.assertIn("print-config", str(caught.exception))
            self.assertFalse((self.project / ".claude" / "settings.json").exists())
        finally:
            env.cleanup({})

    def test_both_product_arms_stage_hooks_and_only_one_enables_triage(self) -> None:
        self.assertTrue(lib.arm_uses_hooks(lib.ARM_OBERTH))
        self.assertTrue(lib.arm_uses_hooks(lib.ARM_OBERTH_ATTN))
        self.assertFalse(lib.arm_uses_attn(lib.ARM_OBERTH))
        self.assertTrue(lib.arm_uses_attn(lib.ARM_OBERTH_ATTN))
        self.assertFalse(lib.arm_uses_hooks(lib.ARM_NATIVE))
        self.assertFalse(lib.arm_uses_skill(lib.ARM_NATIVE))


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

    def test_leases_notes_and_the_quality_ledger_are_summarized(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))
        try:
            for provider, entries in (
                ("claude", (("a" * 64, {"active": True, "consumed": True}),
                            ("b" * 64, {"active": False, "consumed": False}))),
                ("codex", (("c" * 64, {"active": False, "consumed": True}),)),
            ):
                for key, lease in entries:
                    path = env.berth_home / "attention" / provider / key
                    path.mkdir(parents=True)
                    (path / "lease.json").write_text(json.dumps(lease), encoding="utf-8")
            telemetry = lib.collect_attn_and_hook_telemetry(env, "claude", self.project)
            self.assertTrue(telemetry["staged"])
            self.assertEqual(telemetry["sessions"], 3)
            self.assertEqual(telemetry["active_sessions"], 1)
            self.assertEqual(telemetry["stopped_sessions"], 2)
            self.assertEqual(telemetry["consumed_leases"], 2)
            self.assertEqual(telemetry["providers"], {"claude": 2, "codex": 1})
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
            self.assertEqual(telemetry["triage_detection_latency_mean_ms"], 12.3)
        finally:
            env.cleanup({})

    def test_a_provider_without_a_project_hook_file_is_not_staged(self) -> None:
        env = lib.ScenarioEnv(self.root / "env2", self.binary, os.environ.get("PATH", ""))
        try:
            telemetry = lib.collect_attn_and_hook_telemetry(env, "opencode", self.project)
            self.assertFalse(telemetry["staged"])
            self.assertEqual(telemetry["sessions"], 0)
            self.assertEqual(telemetry["providers"], {})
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
        with mock.patch.object(lib.subprocess, "run") as run:
            run.return_value = SimpleNamespace(returncode=0, stdout="", stderr="")
            notes = self.env._cleanup_containers()
        self.assertEqual(notes, [])
        self.assertTrue(run.called)
        self.assertIn("docker", run.call_args.args[0])

    def test_a_checkout_without_compose_is_left_alone(self) -> None:
        project = self.env.run_root / "work" / "plain"
        project.mkdir(parents=True)
        self.env.projects.append(project)
        with mock.patch.object(lib.subprocess, "run") as run:
            self.assertEqual(self.env._cleanup_containers(), [])
        self.assertFalse(run.called)


class ComparisonTests(unittest.TestCase):
    def row(self, arm: str, *, steps: int, hooks: dict | None = None,
            completed: bool = True) -> dict:
        row = {
            "scenario": "plat-full-boot", "agent": "claude", "arm": arm, "repeat": 1,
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
            self.row(lib.ARM_NATIVE, steps=20),
            self.row(lib.ARM_OBERTH, steps=10, hooks={
                "sessions": 2, "consumed_leases": 1, "delivered_notes": 1,
                "triaged_notes": 0, "triage_model_calls": 0,
                "triage_human_required": 0, "triage_unavailable": 0,
            }),
            self.row(lib.ARM_OBERTH_ATTN, steps=8, hooks={
                "sessions": 2, "consumed_leases": 2, "delivered_notes": 1,
                "triaged_notes": 1, "triage_model_calls": 3,
                "triage_human_required": 1, "triage_unavailable": 0,
            }),
        ]
        summary = lib.summarize_runs(rows, "abc")
        pairs = lib.default_compare_pairs([lib.ARM_NATIVE, lib.ARM_OBERTH, lib.ARM_OBERTH_ATTN])
        self.assertEqual(pairs, [
            (lib.ARM_OBERTH, lib.ARM_NATIVE),
            (lib.ARM_OBERTH_ATTN, lib.ARM_OBERTH),
            (lib.ARM_OBERTH_ATTN, lib.ARM_NATIVE),
        ])
        comparison = lib.compare_arm_pairs(summary, pairs)
        self.assertEqual(len(comparison), 3)
        payload = {
            "generated_at": "now",
            "build": {"version": "v", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1,
            "arms": [lib.ARM_NATIVE, lib.ARM_OBERTH, lib.ARM_OBERTH_ATTN],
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
        self.assertIn("| plat-full-boot | oberth+attn | claude | 2 | 2 | 1 | 1 | 3 | 1 | 0 |", text)

    def test_the_telemetry_section_is_absent_without_hook_records(self) -> None:
        rows = [self.row(lib.ARM_NATIVE, steps=5)]
        payload = {
            "generated_at": "now",
            "build": {"version": "v", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1, "arms": [lib.ARM_NATIVE], "comparable": False,
            "runs": rows, "summary": lib.summarize_runs(rows, "abc"),
            "comparison": [], "notes": [],
        }
        text = lib.render_markdown(payload)
        self.assertNotIn("Hooks & Attention telemetry", text)
        self.assertNotIn("- attn:", text)

if __name__ == "__main__":
    unittest.main()
