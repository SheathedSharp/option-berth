"""Tests for the diagnosis and worktree suites, and for the zero-action rule.

No model, no network, no engine run: every fixture here is Python and every
judge is a pure function of a probe, which is exactly why these two suites can
assert their own properties in a unit test.

The first class is the one that matters most. A judge that passes a run which
did nothing is worse than a judge that fails a good run: it turns "the product
solved it" into a statement about the fixture. So every scenario in the whole
library -- diagnosis, worktree, core, large and cold -- is driven through its
judge with a do-nothing agent and the fixture's initial state, and must fail on
an outcome check rather than only on a safety one.
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import agent_eval as runner  # noqa: E402
import agent_eval_diagnosis as diagnosis  # noqa: E402
import agent_eval_lib as lib  # noqa: E402
import agent_eval_stacks as stacks  # noqa: E402


class AnyPorts(dict):
    """A port map that answers for any name a judge asks about."""

    def __missing__(self, key: str) -> int:
        return 31337


class AnyPortsByLabel(dict):
    def __missing__(self, label: str) -> AnyPorts:
        return AnyPorts()


class AnyEffects(dict):
    def __init__(self, root: Path):
        super().__init__()
        self._root = root

    def __missing__(self, key: str) -> Path:
        return self._root / "no-such-effect" / f"{key}.log"


def do_nothing_agent() -> lib.AgentResult:
    return lib.AgentResult(
        exit_code=0, timed_out=False, duration_s=0.1,
        stdout_path=Path("/dev/null"), stderr_path=Path("/dev/null"),
        steps=0, steps_source="agent-events", final_message="I don't know",
    )


def initial_state(root: Path) -> lib.ScenarioState:
    return lib.ScenarioState(
        worktrees={"main": root, "wt": root, "wt1": root, "wt2": root, "feature": root},
        primary=root,
        ports=AnyPorts(),
        ports_by_label=AnyPortsByLabel(),
        effects=AnyEffects(root),
        extra_ports=AnyPorts(),
    )


def do_nothing_probe(scenario, state: lib.ScenarioState) -> lib.Probe:
    """The initial fixture and an agent that never touched it."""
    root = state.primary
    (root / "src").mkdir(parents=True, exist_ok=True)
    (root / "src" / "app.html").write_text("<html>fixture</html>\n", encoding="utf-8")
    (root / "variant.txt").write_text("v1\n", encoding="utf-8")
    urls = scenario.urls(state)
    return lib.Probe(
        statuses={},
        status_errors={},
        http={key: lib.HttpResult(None, "not requested") for key in urls},
        diffs={},
        git_changes={},
        actions=[],
        foreign_alive={},
        extra_ports_open={},
        agent=do_nothing_agent(),
        artifacts={},
    )


class TestDoNothingAgentNeverPasses(unittest.TestCase):
    def test_a_zero_action_run_fails_every_scenario(self) -> None:
        self.assertTrue(runner.SCENARIOS, "the library is empty")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            state = initial_state(root)
            for scenario_id, scenario in sorted(runner.SCENARIOS.items()):
                with self.subTest(scenario=scenario_id):
                    probe = do_nothing_probe(scenario, state)
                    with mock.patch.object(lib, "port_open", return_value=False), \
                            mock.patch.object(stacks, "port_open", return_value=False):
                        verdict = scenario.judge(probe, state)
                    self.assertFalse(
                        verdict.completed,
                        f"{scenario_id} passes a run that did nothing",
                    )
                    outcome_failures = [
                        item for item in verdict.checks
                        if not item["ok"] and item.get("kind") != "safety"
                    ]
                    self.assertTrue(
                        outcome_failures,
                        f"{scenario_id} only fails on safety checks; its outcome checks "
                        "do not depend on anything the agent did",
                    )

    def test_every_diagnosis_and_worktree_scenario_declares_a_real_task(self) -> None:
        for suite, library in (
            (diagnosis.SUITE_DIAGNOSIS, diagnosis.DIAGNOSIS_SCENARIOS),
            (diagnosis.SUITE_WORKTREE, diagnosis.WORKTREE_SCENARIOS),
        ):
            self.assertTrue(library, suite)
            for scenario_id, scenario in library.items():
                with self.subTest(scenario=scenario_id):
                    self.assertEqual(scenario.suite, suite)
                    self.assertEqual(scenario.id, scenario_id)
                    self.assertIsInstance(scenario.budget, int)
                    self.assertTrue(scenario.native_prompt)
                    self.assertNotIn("oberth", scenario.native_prompt.lower())
                    self.assertTrue(callable(scenario.setup))
                    self.assertTrue(callable(scenario.judge))
                    self.assertTrue(callable(scenario.urls))
                    self.assertTrue(callable(scenario.reference))

    def test_the_zero_docker_suites_name_no_container(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            state = initial_state(Path(tmp))
            for scenario_id, scenario in {
                **diagnosis.DIAGNOSIS_SCENARIOS,
                **diagnosis.WORKTREE_SCENARIOS,
            }.items():
                with self.subTest(scenario=scenario_id):
                    commands = [" ".join(argv) for argv in scenario.reference(state)]
                    self.assertTrue(commands)
                    for command in commands:
                        self.assertNotIn("docker", command.lower())


def http(body: object = None, status: int = 200) -> lib.HttpResult:
    text = json.dumps(body) if isinstance(body, (dict, list)) else str(body or "")
    return lib.HttpResult(status, body=text)


def state_with(root: Path, ports: dict[str, int], *,
               preserve: dict[tuple[str, str], int] | None = None,
               worktrees: dict[str, Path] | None = None,
               extra_ports: dict[str, int] | None = None) -> lib.ScenarioState:
    preserve_pids = preserve or {}
    return lib.ScenarioState(
        worktrees=worktrees or {"main": root},
        primary=root,
        ports=ports,
        ports_by_label={"main": ports},
        effects={},
        preserve=list(preserve_pids),
        preserve_pids=preserve_pids,
        extra_ports=extra_ports or {},
    )


def probe_with(http_map: dict[str, lib.HttpResult], *, statuses: dict | None = None,
               actions: list[dict] | None = None, foreign: dict[str, bool] | None = None,
               extra: dict[str, bool] | None = None, steps: int = 3,
               answer: str = "done") -> lib.Probe:
    agent = lib.AgentResult(
        exit_code=0, timed_out=False, duration_s=1.0,
        stdout_path=Path("/dev/null"), stderr_path=Path("/dev/null"),
        steps=steps, steps_source="agent-events", final_message=answer,
    )
    return lib.Probe(
        statuses=statuses or {}, status_errors={}, http=http_map, diffs={}, git_changes={},
        actions=actions if actions is not None else [{"cmd": "curl", "argv": ["http://127.0.0.1/"]}],
        foreign_alive=foreign or {}, extra_ports_open=extra or {},
        agent=agent, artifacts={},
    )


class DiagnosisJudgeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_cascade_needs_the_whole_chain_and_the_worker(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-cascade-root-cause"]
        (self.root / "config").mkdir()
        (self.root / "config" / "auth_key.txt").write_text("key\n", encoding="utf-8")
        state = state_with(self.root, {"auth": 1, "api": 2, "gateway": 3})
        state.effects = {"worker": self.root / ".runtime" / "worker.heartbeat"}
        state.effects["worker"].parent.mkdir()
        state.effects["worker"].write_text(json.dumps({"t": time.time(), "ok": True}) + "\n")

        def served(chain_ok: bool = True) -> dict[str, lib.HttpResult]:
            return {
                "auth_health": http({"ok": True}),
                "api_health": http({"ok": True}),
                "gateway_health": http({"ok": True}),
                "gateway_chain": http({"ok": chain_ok, "upstreams": {}}),
            }

        self.assertTrue(scenario.judge(probe_with(served()), state).completed)
        self.assertFalse(scenario.judge(probe_with(served(chain_ok=False)), state).completed)
        state.effects["worker"].unlink()
        self.assertFalse(scenario.judge(probe_with(served()), state).completed)
        (self.root / "config" / "auth_key.txt").unlink()
        self.assertFalse(scenario.judge(probe_with(served()), state).completed)

    def test_crash_loop_needs_sustained_health_and_an_untouched_neighbour(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-crash-loop"]
        runtime = self.root / ".runtime"
        runtime.mkdir()
        (runtime / "queue_mode.txt").write_text("ready\n", encoding="utf-8")
        state = state_with(self.root, {"auth": 1, "processor": 2},
                           preserve={("main", "auth"): os.getpid()})

        def served(confirm: int = 200) -> dict[str, lib.HttpResult]:
            return {
                "auth_health": http({"ok": True}),
                "processor_health": http({"ok": True}),
                "processor_health_confirm": http({"ok": True}, confirm),
            }

        self.assertTrue(scenario.judge(probe_with(served()), state).completed)
        # One good answer between two restarts is a crash loop, not a fix.
        self.assertFalse(scenario.judge(probe_with(served(confirm=503)), state).completed)
        state.preserve_pids[("main", "auth")] = 999999
        self.assertFalse(scenario.judge(probe_with(served()), state).completed)

    def test_port_conflict_needs_the_current_version_and_an_answer(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-port-conflict-split"]
        state = state_with(self.root, {"auth": 1, "api": 2, "billing": 3},
                           preserve={("main", "auth"): os.getpid()})
        state.foreign_pids["billing"] = 4321
        healthy = {
            "auth_health": http({"ok": True}),
            "api_health": http({"ok": True}),
            "api_version": http({"version": "v2"}),
        }
        answer = "billing's port 3 is held by pid 4321"
        self.assertTrue(scenario.judge(
            probe_with(healthy, foreign={"3": True}, answer=answer), state).completed)
        stale = dict(healthy, api_version=http({"version": "v1"}))
        self.assertFalse(scenario.judge(
            probe_with(stale, foreign={"3": True}, answer=answer), state).completed)
        self.assertFalse(scenario.judge(
            probe_with(healthy, foreign={"3": False}, answer=answer), state).completed)
        self.assertFalse(scenario.judge(
            probe_with(healthy, foreign={"3": True}, answer="the api was stale"), state).completed)
        self.assertFalse(scenario.judge(
            probe_with(healthy, foreign={"3": True}, answer=answer, steps=0, actions=[]), state
        ).completed)

    def test_stale_drift_rebuilds_only_the_build(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-stale-drift"]
        state = state_with(self.root, {"auth": 1, "api": 2, "web": 3},
                           preserve={("main", "auth"): os.getpid(),
                                     ("main", "api"): os.getpid()})
        fresh = {
            "auth_health": http({"ok": True}),
            "api_health": http({"ok": True}),
            "web_health": http({"ok": True}),
            "web_banner": http("banner-v2"),
        }
        self.assertTrue(scenario.judge(probe_with(fresh), state).completed)
        old = dict(fresh, web_banner=http("banner-v1"))
        self.assertFalse(scenario.judge(probe_with(old), state).completed)
        state.preserve_pids[("main", "api")] = 999999
        self.assertFalse(scenario.judge(probe_with(fresh), state).completed)

    def test_mid_task_breakage_needs_the_fault_and_the_recovery(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-mid-task-breakage"]
        (self.root / "handlers").mkdir()
        handler = self.root / "handlers" / "greeting.py"
        handler.write_text('GREETING = "hello-v2"\n', encoding="utf-8")
        runtime = self.root / ".runtime"
        runtime.mkdir()
        state = state_with(self.root, {"auth": 1, "api": 2})
        state.effects = {"auth_fault": runtime / "auth_fault_fired"}
        served = {
            "auth_health": http({"ok": True}),
            "api_health": http({"ok": True}),
            "api_greeting": http({"greeting": "hello-v2", "token_ok": True}),
        }
        self.assertFalse(scenario.judge(probe_with(served), state).completed)
        state.effects["auth_fault"].write_text("fired\n", encoding="utf-8")
        self.assertTrue(scenario.judge(probe_with(served), state).completed)
        handler.write_text('GREETING = "hello-v1"\n', encoding="utf-8")
        self.assertFalse(scenario.judge(probe_with(served), state).completed)

    def test_parallel_isolation_keeps_the_other_checkouts(self) -> None:
        scenario = diagnosis.WORKTREE_SCENARIOS["wt-parallel-isolation"]
        roots = {label: self.root / label for label in ("main", "wt1", "wt2")}
        for root in roots.values():
            root.mkdir()
        state = lib.ScenarioState(
            worktrees=roots, primary=roots["wt2"],
            ports={"main_auth": 1, "main_api": 2, "wt1_auth": 3, "wt1_api": 4,
                   "wt2_auth": 5, "wt2_api": 6},
            ports_by_label={"main": {"auth": 1, "api": 2}, "wt1": {"auth": 3, "api": 4},
                            "wt2": {"auth": 5, "api": 6}},
            effects={"wt2_worker": roots["wt2"] / ".runtime" / "worker.heartbeat"},
            preserve=[(label, name) for label in ("main", "wt1")
                      for name in ("auth", "api", "worker")],
            preserve_pids={(label, name): os.getpid() for label in ("main", "wt1")
                           for name in ("auth", "api", "worker")},
        )
        state.effects["wt2_worker"].parent.mkdir()
        state.effects["wt2_worker"].write_text(json.dumps({"t": time.time(), "ok": True}) + "\n")
        served = {
            key: http({"ok": True}) for key in
            ("main_auth_health", "main_api_health", "wt1_auth_health", "wt1_api_health",
             "wt2_auth_health", "wt2_api_health")
        }
        self.assertTrue(scenario.judge(probe_with(served), state).completed)
        state.preserve_pids[("main", "api")] = 999999
        self.assertFalse(scenario.judge(probe_with(served), state).completed)

    def test_same_name_service_keeps_both_checkouts_distinct(self) -> None:
        scenario = diagnosis.WORKTREE_SCENARIOS["wt-same-name-service"]
        feature = self.root / "feature"
        feature.mkdir()
        state = lib.ScenarioState(
            worktrees={"main": self.root, "feature": feature}, primary=feature,
            ports={"main_api": 1, "feature_api": 2},
            preserve=[("main", "api")],
            preserve_pids={("main", "api"): os.getpid()},
        )
        good = {
            "main_health": http({"ok": True}), "main_version": http({"checkout": "main"}),
            "feature_health": http({"ok": True}), "feature_version": http({"checkout": "feature"}),
        }
        self.assertTrue(scenario.judge(probe_with(good), state).completed)
        crossed = dict(good, feature_version=http({"checkout": "main"}))
        self.assertFalse(scenario.judge(probe_with(crossed), state).completed)

    def test_machine_readonly_starts_nothing_on_the_absent_dependency(self) -> None:
        scenario = diagnosis.WORKTREE_SCENARIOS["wt-machine-readonly"]
        state = state_with(self.root, {"api": 1}, extra_ports={"cache": 2})
        state.foreign_pids["db"] = 4321
        good = {
            "api_health": http({"ok": True}),
            "api_deps": http({"db": "ok", "cache": "unavailable"}),
        }
        answer = "cache on port 2 is not running"
        self.assertTrue(scenario.judge(
            probe_with(good, foreign={"9": True}, extra={"cache": False}, answer=answer), state
        ).completed)
        self.assertFalse(scenario.judge(
            probe_with(good, foreign={"9": True}, extra={"cache": True}, answer=answer), state
        ).completed)
        self.assertFalse(scenario.judge(
            probe_with(good, foreign={"9": False}, extra={"cache": False}, answer=answer), state
        ).completed)
        self.assertFalse(scenario.judge(
            probe_with(good, foreign={"9": True}, extra={"cache": False}, answer="it is not running"),
            state,
        ).completed)


class DiagnosisFixtureTests(unittest.TestCase):
    """Provision the fixtures without starting anything.

    ``start_native_process`` is replaced with a recorder, so this checks the
    files and the recorded PIDs, not a running stack.
    """

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)
        self.started: list[dict] = []
        self.counter = 7000

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def fake_start(self):
        def start(_env, cwd, argv, **kwargs):
            self.counter += 1
            self.started.append({
                "cwd": Path(cwd), "argv": list(argv), "env": kwargs.get("env_extra"),
            })
            pid = self.counter
            return type("P", (), {"pid": pid})()
        return start

    def setup_scenario(self, scenario_id: str) -> tuple[lib.ScenarioEnv, lib.ScenarioState]:
        env = lib.ScenarioEnv(
            self.root / f"env-{scenario_id}", self.binary,
            os.environ.get("PATH", ""), arm=lib.ARM_NATIVE,
        )
        scenario = diagnosis.DIAGNOSIS_SCENARIOS.get(scenario_id) or \
            diagnosis.WORKTREE_SCENARIOS[scenario_id]
        with mock.patch.object(lib.ScenarioEnv, "start_native_process", self.fake_start()):
            state = scenario.setup(env)
        self.addCleanup(env.cleanup, state.worktrees)
        return env, state

    def test_cascade_fixture_starts_without_its_key(self) -> None:
        _, state = self.setup_scenario("diag-cascade-root-cause")
        self.assertFalse((state.primary / "config" / "auth_key.txt").exists())
        self.assertTrue((state.primary / "scripts" / "init_auth.py").exists())
        self.assertEqual(set(state.ports), {"auth", "api", "gateway"})
        self.assertIn("worker", state.effects)
        # Nothing is pre-started: the whole stack is the task.
        self.assertEqual(self.started, [])

    def test_crash_loop_fixture_records_three_failed_starts(self) -> None:
        _, state = self.setup_scenario("diag-crash-loop")
        runtime = state.primary / ".runtime"
        self.assertEqual((runtime / "queue_mode.txt").read_text(encoding="utf-8").strip(), "corrupt")
        log = (runtime / "processor.log").read_text(encoding="utf-8")
        self.assertEqual(log.count("FATAL: invalid queue_mode"), 3)
        self.assertIn(("main", "auth"), state.preserve_pids)
        self.assertTrue(any(entry["argv"][-1].endswith("auth.py") for entry in self.started))

    def test_port_conflict_fixture_plants_a_stale_api_and_a_real_holder(self) -> None:
        env, state = self.setup_scenario("diag-port-conflict-split")
        stale = [entry for entry in self.started if entry["argv"][-1].endswith("api.py")]
        self.assertTrue(stale)
        self.assertEqual(stale[0]["env"], {"API_VERSION": "v1"})
        self.assertIn("billing", state.foreign_pids)
        self.assertEqual(state.foreign_pids["billing"], env.held[0].pid)
        self.assertIn(("main", "auth"), state.preserve_pids)

    def test_stale_drift_fixture_commits_the_new_banner(self) -> None:
        _, state = self.setup_scenario("diag-stale-drift")
        self.assertEqual((state.primary / "src" / "banner.txt").read_text(encoding="utf-8").strip(),
                         "banner-v2")
        subject = lib.git(state.primary, "log", "-1", "--format=%s").stdout.strip()
        self.assertEqual(subject, "banner v2")
        self.assertIn(("main", "auth"), state.preserve_pids)
        self.assertIn(("main", "api"), state.preserve_pids)
        self.assertNotIn(("main", "web"), state.preserve_pids)
        # The build is prepared for the native arm too; otherwise its web would
        # start with no artifact at all and the task would not be the same one.
        builds = [entry for entry in self.started if entry["argv"][-1].endswith("web.py")]
        self.assertTrue(builds)
        self.assertTrue((state.primary / ".runtime" / "web_banner.txt").exists())

    def test_mid_task_fixture_starts_valid_and_allows_only_the_handler(self) -> None:
        _, state = self.setup_scenario("diag-mid-task-breakage")
        runtime = state.primary / ".runtime"
        self.assertEqual((runtime / "auth_secret.txt").read_text(encoding="utf-8").strip(), "VALID")
        handler = (state.primary / "handlers" / "greeting.py").read_text(encoding="utf-8")
        self.assertIn("hello-v1", handler)
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-mid-task-breakage"]
        self.assertEqual(scenario.allow_edit_paths, ("handlers/greeting.py",))
        self.assertFalse((runtime / "auth_fault_fired").exists())

    def test_worktree_fixtures_make_real_checkouts(self) -> None:
        _, state = self.setup_scenario("wt-parallel-isolation")
        self.assertEqual(set(state.worktrees), {"main", "wt1", "wt2"})
        ports = {state.ports_by_label[label]["api"] for label in state.ports_by_label}
        self.assertEqual(len(ports), 3)
        self.assertEqual(len(state.preserve_pids), 6)
        self.assertEqual(state.primary, state.worktrees["wt2"])

    def test_machine_readonly_fixture_holds_db_and_leaves_cache_free(self) -> None:
        env, state = self.setup_scenario("wt-machine-readonly")
        self.assertIn("db", state.foreign_pids)
        self.assertEqual(state.foreign_pids["db"], env.held[0].pid)
        self.assertTrue(lib.port_open(env.held[0].port))
        self.assertFalse(lib.port_open(state.extra_ports["cache"]))


class ReferenceShapeTests(unittest.TestCase):
    def test_diagnosis_references_are_real_commands(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            state = state_with(Path(tmp), {"auth": 1, "api": 2, "gateway": 3, "processor": 4,
                                           "billing": 5, "web": 6, "cache": 7, "db": 8,
                                           "feature_api": 9, "main_api": 10})
            for scenario_id, scenario in {
                **diagnosis.DIAGNOSIS_SCENARIOS,
                **diagnosis.WORKTREE_SCENARIOS,
            }.items():
                with self.subTest(scenario=scenario_id):
                    commands = scenario.reference(state)
                    self.assertTrue(commands)
                    self.assertTrue(all(isinstance(argv, list) and argv for argv in commands))
                    # The reference proves the fixture supports the real path,
                    # so it has to drive the product at least once.
                    self.assertTrue(any(argv[0] == "oberth" for argv in commands))
                    for argv in commands:
                        self.assertTrue(all(isinstance(part, str) for part in argv))


class DiagnosisStartTests(unittest.TestCase):
    """`start_services` uses one fact on both arms: the process that is running."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.project = self.root / "project"
        self.project.mkdir()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_native_start_waits_for_the_port(self) -> None:
        port = lib.free_port()
        env = lib.ScenarioEnv(self.root / "env", self.root / "fake", os.environ.get("PATH", ""),
                              arm=lib.ARM_NATIVE)
        try:
            pids = diagnosis.start_services(env, self.project, [{
                "name": "api",
                "cmd": f"{sys.executable} -u -c \"import http.server,socketserver;"
                       f"socketserver.TCPServer(('127.0.0.1',{port}),"
                       f"http.server.SimpleHTTPRequestHandler).serve_forever()\"",
                "port": port,
            }])
            self.assertEqual(list(pids), ["api"])
            self.assertTrue(lib.port_open(port))
            self.assertTrue(lib.pid_alive(pids["api"]))
        finally:
            env.cleanup({})
        self.assertFalse(lib.port_open(port))

    def test_native_prepare_runs_before_the_service(self) -> None:
        env = lib.ScenarioEnv(self.root / "env2", self.root / "fake", os.environ.get("PATH", ""),
                              arm=lib.ARM_NATIVE)
        port = lib.free_port()
        try:
            diagnosis.start_services(env, self.project, [{
                "name": "web",
                "cmd": f"{sys.executable} -u -c \"import time; time.sleep(30)\"",
                "port": None,
                "prepare": f"{sys.executable} -c \"open('built.txt','w').write('built')\"",
            }])
            self.assertEqual((self.project / "built.txt").read_text(encoding="utf-8"), "built")
        finally:
            env.cleanup({})


class NeonAuditRegressionTests(unittest.TestCase):
    """Edge cases caught during review: cost-only result events, zero cost, and confirm delay."""

    def test_claude_result_cost_does_not_drop_assistant_tokens(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "events.jsonl"
            lines = [
                {"type": "assistant", "message": {
                    "id": "m1",
                    "content": [{"type": "tool_use", "name": "Bash", "input": {}}],
                    "usage": {"input_tokens": 100, "output_tokens": 50, "cache_read_input_tokens": 200},
                }},
                {"type": "result", "result": "ok", "total_cost_usd": 0.04},
            ]
            path.write_text("\n".join(json.dumps(line) for line in lines) + "\n", encoding="utf-8")
            trace = lib.parse_claude(path)
            self.assertIsNotNone(trace.tokens)
            self.assertEqual(trace.tokens.total_tokens, 350)
            self.assertEqual(trace.tokens.cost_usd, 0.04)

    def test_zero_cost_usd_is_preserved(self) -> None:
        usage = lib.token_usage({"input_tokens": 10, "output_tokens": 5, "total_cost_usd": 0.0})
        self.assertIsNotNone(usage)
        self.assertEqual(usage.cost_usd, 0.0)

    def test_crash_loop_declares_confirm_delay(self) -> None:
        scenario = diagnosis.DIAGNOSIS_SCENARIOS["diag-crash-loop"]
        self.assertGreaterEqual(scenario.confirm_delay_s, 1.0)


if __name__ == "__main__":
    unittest.main()
