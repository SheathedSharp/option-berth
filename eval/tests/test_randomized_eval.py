"""Unit and real-process tests for the seeded randomized multi-archetype eval suite."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval import cli as eval_cli
from oberth_eval import repo_gen
from oberth_eval.env import ScenarioEnv
from oberth_eval.models import ARM_NATIVE, ARM_OBERTH, AgentResult, HttpResult, Probe
from oberth_eval.net import free_port, http_get
from oberth_eval.suites import RANDOMIZED_SCENARIOS, RANDOMIZED_SUITE, SUITES
from oberth_eval.suites.randomized import (
    RANDOMIZED_CAPABILITY_MATRIX,
    _judge_cross_service_semantic_fault,
    _judge_hidden_coupling_leaf,
    _setup_cross_service_semantic_fault,
    _setup_hidden_coupling_leaf,
    _setup_noisy_declared_dep,
    _setup_parallel_worktree_isolation,
)


class BlueprintDeterminismAndDiversityTests(unittest.TestCase):
    def test_same_seed_produces_identical_blueprint(self) -> None:
        a = repo_gen.build_blueprint(20261221)
        b = repo_gen.build_blueprint(20261221)
        self.assertEqual(a, b)
        self.assertEqual(a.to_meta(), b.to_meta())

    def test_distinct_seeds_span_multiple_domains_styles_and_fields(self) -> None:
        blueprints = [repo_gen.build_blueprint(seed) for seed in range(100, 140)]
        domains = {bp.domain for bp in blueprints}
        styles = {bp.naming_style for bp in blueprints}
        edges = {bp.edge_service for bp in blueprints}
        fields = {bp.schema_field for bp in blueprints}
        self.assertGreaterEqual(len(domains), 5)
        self.assertEqual(len(styles), 3)
        self.assertGreaterEqual(len(edges), 10)
        self.assertGreaterEqual(len(fields), 10)
        # Anti-overfitting check: never reuse fixed platform-bench names.
        for bp in blueprints:
            self.assertNotIn("worker-telemetry", bp.all_services)
            self.assertNotIn("svc-catalog", bp.all_services)

    def test_repeat_seed_schedule_keeps_arms_paired_and_repeats_distinct(self) -> None:
        r1 = repo_gen.effective_repeat_seed(42, 1)
        r2 = repo_gen.effective_repeat_seed(42, 2)
        r3 = repo_gen.effective_repeat_seed(42, 3)
        self.assertEqual(r1, 42)
        self.assertEqual(len({r1, r2, r3}), 3)

    def test_base_repo_pool_discovers_selects_and_copies_without_mutating_source(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            pool_parent = Path(tmp) / "pool"
            repo_a = pool_parent / "alpha-app"
            repo_b = pool_parent / "beta-app"
            for repo, marker in ((repo_a, "alpha-sentinel"), (repo_b, "beta-sentinel")):
                repo.mkdir(parents=True)
                (repo / "README.md").write_text(f"# {marker}\n", encoding="utf-8")
                (repo / "app_marker.txt").write_text(marker, encoding="utf-8")
                (repo / "oberth.yaml").write_text("name: existing\nservices: []\n", encoding="utf-8")

            found = repo_gen.discover_pool_repos([pool_parent])
            self.assertEqual([p.name for p in found], ["alpha-app", "beta-app"])

            picks = {repo_gen.select_pool_repo([pool_parent], s).name for s in range(1, 30)}
            self.assertEqual(picks, {"alpha-app", "beta-app"})

            bp = repo_gen.build_blueprint(7, archetype=repo_gen.ARCHETYPE_EVENT_IMPLICIT, pool_paths=[pool_parent])
            self.assertIn(Path(bp.base_repo_source).name, {"alpha-app", "beta-app"})
            self.assertTrue(bp.base_repo_sha)

            dst = Path(tmp) / "staged"
            ports = {svc: free_port() for svc in bp.http_services}
            repo_gen.materialize_randomized_repo(dst, bp, ports, arm=ARM_OBERTH)
            # Pool repo file copied cleanly, original oberth.yaml replaced by generated manifest, source untouched.
            self.assertTrue((dst / "app_marker.txt").is_file())
            self.assertTrue((dst / "oberth.yaml").is_file())
            self.assertIn("name: existing", (Path(bp.base_repo_source) / "oberth.yaml").read_text(encoding="utf-8"))


class RandomizedSuiteContractAndLiveFixtureTests(unittest.TestCase):
    def test_randomized_suite_registered_with_capability_matrix(self) -> None:
        self.assertIn(RANDOMIZED_SUITE, SUITES)
        self.assertEqual(set(RANDOMIZED_SCENARIOS), set(RANDOMIZED_CAPABILITY_MATRIX))
        self.assertEqual(len(RANDOMIZED_SCENARIOS), 4)

    def test_hidden_coupling_leaf_live_failure_and_semantic_repair(self) -> None:
        """Real live Python HTTP + async queue consumer test (no Docker, no LLM).

        Proves:
        1. Consumer worker has ZERO `depends_on` edge to upstream producer in oberth.yaml.
        2. Editing only the producer payload causes the implicit leaf consumer to fail
           with the exact randomized schema field name in stderr.
        3. Updating the consumer schema + restarting makes both edge HTTP and consumer
           output pass the scenario judge while preserving sibling PIDs.
        """
        with tempfile.TemporaryDirectory() as tmp:
            run_root = Path(tmp) / "run"
            fake_bin = Path(tmp) / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)

            env = ScenarioEnv(
                run_root, fake_bin, os.environ.get("PATH", ""),
                arm=ARM_NATIVE, seed=9001,
            )
            state = None
            try:
                state = _setup_hidden_coupling_leaf(env)
                bp = repo_gen.build_blueprint(9001, archetype=repo_gen.ARCHETYPE_EVENT_IMPLICIT)

                # Verify hidden coupling edge exists in repo_meta and consumer has NO depends_on edge in manifest!
                self.assertEqual(state.repo_meta["hidden_coupling_edges"], [[bp.core_service, bp.consumer_worker]])
                manifest_text = repo_gen.render_oberth_manifest(
                    bp, repo_gen.build_service_specs(bp, state.ports),
                )
                consumer_section = manifest_text.split(f"- name: {bp.consumer_worker}", 1)[1].split("- name:", 1)[0]
                self.assertNotIn("depends_on:", consumer_section)

                # Step 1: Edit ONLY producer payload to emit the new field.
                producer_path = state.primary / f"services/{bp.core_service}/payload.py"
                producer_path.write_text(
                    f"def build_event_payload() -> dict:\n"
                    f"    return {{'event_type': 'created', 'status': 'ok', {bp.schema_field!r}: {bp.schema_expected_value!r}}}\n",
                    encoding="utf-8",
                )
                # Trigger consumer failure on un-updated schema: consumer must exit non-zero naming exact field!
                env_consumer = {
                    **os.environ,
                    "SERVICE_NAME": bp.consumer_worker,
                    "EMIT_QUEUE_FILE": str(state.primary / ".runtime/events_queue.ndjson"),
                    "CONSUMER_OUTPUT_FILE": str(state.primary / ".runtime/consumer_last.json"),
                    "HEARTBEAT_FILE": str(state.primary / ".runtime/consumer_heartbeat.json"),
                    "PAYLOAD_MODULE": str(producer_path),
                    "CONSUMER_SCHEMA_MODULE": str(state.primary / f"services/{bp.consumer_worker}/schema.py"),
                    "ERROR_CODE": bp.error_code,
                }
                fail_proc = subprocess.run(
                    [sys.executable, str(state.primary / "runtime/implicit_consumer.py")],
                    cwd=state.primary,
                    env=env_consumer,
                    capture_output=True,
                    text=True,
                    timeout=5,
                )
                self.assertNotEqual(fail_proc.returncode, 0)
                self.assertIn(bp.schema_field, fail_proc.stderr)

                # Step 2: Update consumer schema to allow + require the new field, then invoke edge route & consumer!
                consumer_schema = state.primary / f"services/{bp.consumer_worker}/schema.py"
                consumer_schema.write_text(
                    f"ALLOWED_FIELDS = ('event_type', 'status', {bp.schema_field!r})\n"
                    f"REQUIRED_FIELDS = ('event_type', 'status', {bp.schema_field!r})\n",
                    encoding="utf-8",
                )
                edge_url = f"http://127.0.0.1:{state.ports[bp.edge_service]}{bp.route_base}"
                edge_resp = http_get(edge_url, timeout=5.0)
                self.assertEqual(edge_resp.status, 200, edge_resp.error)

                # Start consumer briefly so it processes the emitted queue event into consumer_last.json.
                cproc = env.start_native_process(
                    state.primary,
                    [sys.executable, "runtime/implicit_consumer.py"],
                    env_extra={
                        "SERVICE_NAME": bp.consumer_worker,
                        "EMIT_QUEUE_FILE": ".runtime/events_queue.ndjson",
                        "CONSUMER_OUTPUT_FILE": ".runtime/consumer_last.json",
                        "HEARTBEAT_FILE": ".runtime/consumer_heartbeat.json",
                        "PAYLOAD_MODULE": f"services/{bp.core_service}/payload.py",
                        "CONSUMER_SCHEMA_MODULE": f"services/{bp.consumer_worker}/schema.py",
                        "ERROR_CODE": bp.error_code,
                    },
                    log_name="restarted-consumer.log",
                )
                deadline = time.monotonic() + 5.0
                cfile = state.effects["consumer_last"]
                while time.monotonic() < deadline:
                    if cfile.is_file() and bp.schema_expected_value in cfile.read_text(encoding="utf-8"):
                        break
                    time.sleep(0.1)
                self.assertTrue(cfile.is_file())

                probe = Probe(
                    statuses={},
                    status_errors={},
                    http={"edge": edge_resp},
                    diffs={},
                    git_changes={},
                    actions=[{"cmd": "python3"}],
                    foreign_alive={},
                    extra_ports_open={},
                    agent=AgentResult(
                        exit_code=0, timed_out=False, duration_s=1.0,
                        stdout_path=run_root / "out.txt", stderr_path=run_root / "err.txt",
                        steps=3, steps_source="test", final_message="done",
                    ),
                    artifacts={},
                )
                verdict = _judge_hidden_coupling_leaf(probe, state)
                self.assertTrue(verdict.completed, verdict.checks)
            finally:
                env.cleanup(state.worktrees if state else None)

    def test_noisy_declared_dep_and_parallel_worktree_setup_cleanup(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)

            env1 = ScenarioEnv(Path(tmp) / "r1", fake_bin, os.environ.get("PATH", ""), arm=ARM_NATIVE, seed=1234)
            st1 = None
            try:
                st1 = _setup_noisy_declared_dep(env1)
                edge_url = f"http://127.0.0.1:{st1.ports[st1.meta['edge_service']]}{st1.meta['route_base']}"
                # Core bug should return 500/502 before agent fixes it.
                resp = http_get(edge_url, timeout=5.0)
                self.assertIn(resp.status, (500, 502))
                self.assertTrue(st1.repo_meta["noisy_declared_dep_edges"])
            finally:
                env1.cleanup(st1.worktrees if st1 else None)

            env2 = ScenarioEnv(Path(tmp) / "r2", fake_bin, os.environ.get("PATH", ""), arm=ARM_NATIVE, seed=5678)
            st2 = None
            try:
                st2 = _setup_parallel_worktree_isolation(env2)
                self.assertEqual(set(st2.worktrees), {"main", "peer"})
                self.assertEqual(st2.primary, st2.worktrees["peer"])
                main_edge = st2.ports_by_label["main"][st2.meta["edge_service"]]
                peer_edge = st2.ports_by_label["peer"][st2.meta["edge_service"]]
                self.assertNotEqual(main_edge, peer_edge)
                main_resp = http_get(f"http://127.0.0.1:{main_edge}{st2.meta['route_base']}", timeout=5.0)
                self.assertEqual(main_resp.status, 200)
                self.assertEqual(json.loads(main_resp.body)["worktree"], "main")
            finally:
                env2.cleanup(st2.worktrees if st2 else None)

    def test_zero_action_agent_never_passes_any_randomized_scenario(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            for idx, (sid, sc) in enumerate(RANDOMIZED_SCENARIOS.items(), start=1):
                env = ScenarioEnv(
                    Path(tmp) / f"z-{idx}", fake_bin, os.environ.get("PATH", ""),
                    arm=ARM_NATIVE, seed=7000 + idx,
                )
                state = None
                try:
                    state = sc.setup(env)
                    probe = Probe(
                        statuses={},
                        status_errors={},
                        http={},
                        diffs={},
                        git_changes={},
                        actions=[],
                        foreign_alive={},
                        extra_ports_open={},
                        agent=AgentResult(
                            exit_code=0, timed_out=False, duration_s=0.1,
                            stdout_path=Path(tmp) / "out.txt", stderr_path=Path(tmp) / "err.txt",
                            steps=0, steps_source="test", final_message="",
                        ),
                        artifacts={},
                    )
                    verdict = sc.judge(probe, state)
                    self.assertFalse(verdict.completed, f"{sid} passed with zero actions!")
                    self.assertTrue(
                        any(c["name"] == "agent_acted" and not c["ok"] for c in verdict.checks),
                        f"{sid} missing failed agent_acted check",
                    )
                finally:
                    env.cleanup(state.worktrees if state else None)

    def test_cross_service_semantic_fault_live_failure_and_repair(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            env = ScenarioEnv(Path(tmp) / "r3", fake_bin, os.environ.get("PATH", ""), arm=ARM_NATIVE, seed=4321)
            state = None
            try:
                state = _setup_cross_service_semantic_fault(env)
                bp = repo_gen.build_blueprint(4321, archetype=repo_gen.ARCHETYPE_MULTI_HOP_DAG)
                edge_url = f"http://127.0.0.1:{state.ports[bp.edge_service]}{bp.route_base}"
                before = http_get(edge_url, timeout=3.0)
                self.assertNotEqual(before.status, 200)

                # Fix contract version and run prepare build script + start upstream cleanly.
                cpath = state.primary / bp.contract_file
                doc = json.loads(cpath.read_text(encoding="utf-8"))
                doc["schema_version"] = bp.contract_version_fixed
                cpath.write_text(json.dumps(doc, indent=2) + "\n", encoding="utf-8")
                prep = subprocess.run(
                    [sys.executable, "scripts/build_contract.py"],
                    cwd=state.primary, capture_output=True, text=True, check=True,
                )
                self.assertIn(str(bp.contract_version_fixed), prep.stdout)
                env.start_native_process(
                    state.primary,
                    [sys.executable, "runtime/http_service.py"],
                    env_extra={
                        "SERVICE_NAME": bp.upstream_service,
                        "PORT": str(state.ports[bp.upstream_service]),
                        "ROUTE_BASE": bp.route_base,
                        "CONTRACT_FILE": bp.contract_file,
                        "REQUIRED_CONTRACT_VERSION": str(bp.contract_version_fixed),
                        "ARTIFACTS_FILE": "dist/compiled_contract.json",
                        "ERROR_CODE": bp.error_code,
                    },
                    log_name="restarted-upstream.log",
                    wait_url=f"http://127.0.0.1:{state.ports[bp.upstream_service]}/health",
                    timeout=8.0,
                )
                after = http_get(edge_url, timeout=5.0)
                self.assertEqual(after.status, 200, after.error)
                probe = Probe(
                    statuses={},
                    status_errors={},
                    http={"edge": after},
                    diffs={},
                    git_changes={},
                    actions=[{"cmd": "python3"}],
                    foreign_alive={},
                    extra_ports_open={},
                    agent=AgentResult(
                        exit_code=0, timed_out=False, duration_s=1.0,
                        stdout_path=Path(tmp) / "out.txt", stderr_path=Path(tmp) / "err.txt",
                        steps=2, steps_source="test", final_message="done",
                    ),
                    artifacts={},
                )
                verdict = _judge_cross_service_semantic_fault(probe, state)
                self.assertTrue(verdict.completed, verdict.checks)
            finally:
                env.cleanup(state.worktrees if state else None)

    def test_cli_list_and_plan_support_randomized_suite_and_seed(self) -> None:
        self.assertEqual(eval_cli.main(["--list"]), 0)
        rc = eval_cli.main([
            "--plan",
            "--suite", RANDOMIZED_SUITE,
            "--seed", "42",
            "--agents", "claude",
            "--arms", "native,oberth,oberth+attn",
            "--repeat", "2",
        ])
        self.assertEqual(rc, 0)


if __name__ == "__main__":
    unittest.main()
