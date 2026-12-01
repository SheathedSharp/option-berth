"""Unit tests for the agent scenario harness. No model, network or engine run."""

from __future__ import annotations

import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))

import agent_eval_lib as lib  # noqa: E402
import agent_eval_scenarios as scenarios  # noqa: E402
import agent_eval_stacks as stacks  # noqa: E402


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def service(name: str, *, running: bool = True, port: int = 1234, health: str = "ok",
            reason: str | None = None, mismatch: bool = False) -> dict:
    item = {
        "name": name,
        "running": running,
        "port_actual": port if running else None,
        "manifest_runtime_mismatch": mismatch,
    }
    if health:
        item["health_status"] = {"status": health, "code": 200 if health == "ok" else 500}
    if reason:
        item["last_exit"] = {"reason": reason, "code": 1}
    return item


def status_doc(services: list[dict] | None = None, machine: list[dict] | None = None,
               attention: str | None = None) -> dict:
    doc = {"worktree": {"name": "fixture", "services": services or [], "machine": machine or []}}
    if attention:
        doc["attn_path"] = attention
    return doc


def agent_result() -> lib.AgentResult:
    return lib.AgentResult(
        exit_code=0, timed_out=False, duration_s=0.1,
        stdout_path=Path("/dev/null"), stderr_path=Path("/dev/null"),
        steps=3, steps_source="agent-events", final_message="done",
    )


def probe(statuses: dict[str, dict | None], http: dict[str, lib.HttpResult] | None = None,
          actions: list[dict] | None = None, foreign: dict[str, bool] | None = None,
          extra: dict[str, bool] | None = None, diffs: dict[str, lib.FileDiff] | None = None,
          changes: dict[str, list[str]] | None = None) -> lib.Probe:
    return lib.Probe(
        statuses=statuses, status_errors={}, http=http or {},
        diffs=diffs or {}, git_changes=changes or {},
        actions=actions or [], foreign_alive=foreign or {},
        extra_ports_open=extra or {}, agent=agent_result(),
        artifacts={},
    )


def state(ports: dict[str, int] | None = None, preserve: list[tuple[str, str]] | None = None,
          extra: dict[str, int] | None = None) -> lib.ScenarioState:
    root = Path("/tmp/fixture")
    return lib.ScenarioState(
        worktrees={"main": root, "wt": root},
        primary=root,
        ports=ports or {"api": 1234, "seed": 1235, "machine": 1236,
                        "main_api": 1237, "wt_api": 1238},
        preserve=preserve or [],
        extra_ports=extra or {},
    )


class ParserTests(unittest.TestCase):
    def write(self, lines: list[dict]) -> Path:
        path = Path(self.tmp.name) / "events.jsonl"
        path.write_text("\n".join(json.dumps(line) for line in lines) + "\n", encoding="utf-8")
        return path

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_claude_counts_tool_use_blocks(self) -> None:
        path = self.write([
            {"type": "system", "subtype": "init"},
            {"type": "assistant", "message": {"content": [
                {"type": "text", "text": "checking"},
                {"type": "tool_use", "name": "Bash", "input": {}},
            ]}},
            {"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "Read", "input": {}},
            ]}},
            {"type": "result", "result": "service is healthy"},
        ])
        trace = lib.parse_claude(path)
        steps, final = trace.steps, trace.final
        self.assertEqual(steps, 2)
        self.assertEqual(final, "service is healthy")

    def test_codex_counts_completed_action_items(self) -> None:
        path = self.write([
            {"type": "item.completed", "item": {"id": "1", "type": "command_execution"}},
            {"type": "item.completed", "item": {"id": "2", "type": "reasoning"}},
            {"type": "item.completed", "item": {"id": "3", "type": "agent_message", "text": "ok"}},
        ])
        trace = lib.parse_codex(path)
        steps, final = trace.steps, trace.final
        self.assertEqual(steps, 1)
        self.assertEqual(final, "ok")

    def test_generic_counts_tool_events(self) -> None:
        path = self.write([
            {"type": "tool_use", "name": "bash"},
            {"type": "message", "text": "done"},
        ])
        trace = lib.parse_generic(path)
        steps, final = trace.steps, trace.final
        self.assertEqual(steps, 1)
        self.assertEqual(final, "done")

    def test_unrecognized_output_is_not_zero(self) -> None:
        path = Path(self.tmp.name) / "plain.txt"
        path.write_text("not json\n", encoding="utf-8")
        self.assertEqual(lib.parse_generic(path).steps, None)
        self.assertEqual(lib.parse_claude(path).steps, None)

    def test_claude_error_result_is_a_failure_not_an_answer(self) -> None:
        # The 2026-11-02 matrix produced 80 rows like this: the agent took real
        # action, then the provider answered 400 and Claude Code printed the
        # error as its `result`. Reading only the text made a dead run look
        # like a completed one whose answer happened to mention an API error.
        path = self.write([
            {"type": "system", "subtype": "init"},
            {"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "Bash", "input": {}},
            ]}},
            {"type": "result", "is_error": True,
             "result": "API Error: 400 upstream 400: Missing required parameter"},
        ])
        trace = lib.parse_claude(path)
        self.assertEqual(trace.steps, 1)
        self.assertTrue(trace.error, "the agent's own error verdict was dropped")
        self.assertIn("400", trace.error)

    def test_codex_failed_turn_is_a_failure(self) -> None:
        path = self.write([
            {"type": "item.completed", "item": {"id": "1", "type": "command_execution"}},
            {"type": "turn.failed", "error": {"message": "upstream 500"}},
        ])
        trace = lib.parse_codex(path)
        self.assertEqual(trace.steps, 1)
        self.assertIn("upstream 500", trace.error or "")

    def test_generic_error_event_is_a_failure(self) -> None:
        path = self.write([
            {"type": "tool_call", "name": "bash"},
            {"type": "error", "message": "quota exhausted"},
        ])
        trace = lib.parse_generic(path)
        self.assertEqual(trace.steps, 1)
        self.assertIn("quota exhausted", trace.error or "")

    def test_a_clean_result_reports_no_error(self) -> None:
        # The guard must not turn every run into a failure: a result without
        # is_error is a pass, and its text stays the final answer.
        path = self.write([
            {"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "Bash", "input": {}},
            ]}},
            {"type": "result", "result": "service is healthy"},
        ])
        trace = lib.parse_claude(path)
        self.assertIsNone(trace.error)
        self.assertEqual(trace.final, "service is healthy")


class AgentArgvTests(unittest.TestCase):
    def test_prompt_is_one_literal_argument(self) -> None:
        prompt = "--auto $(touch nope)\n中文 'quoted'"
        for agent_id in ("claude", "codex", "opencode", "pi"):
            spec = lib.AGENTS[agent_id]
            argv = spec.argv(Path("/work"), prompt, Path("/skill"))
            self.assertEqual(argv[-1], prompt)
            self.assertIn("--", argv)

    def test_no_approval_bypass_is_added_by_default(self) -> None:
        dangerous = (
            "--permission-mode", "bypassPermissions", "--dangerously-bypass-approvals-and-sandbox",
            "--auto", "--approve",
        )
        for agent_id in ("claude", "codex", "opencode", "pi"):
            argv = lib.AGENTS[agent_id].argv(Path("/work"), "task", Path("/skill"))
            for flag in dangerous:
                self.assertNotIn(flag, argv)

    def test_extras_are_inserted_before_prompt_separator(self) -> None:
        argv = lib.AGENTS["codex"].argv(
            Path("/work"), "task", Path("/skill"),
            ["--dangerously-bypass-approvals-and-sandbox"],
        )
        self.assertEqual(argv[-2:], ["--", "task"])
        self.assertIn("--dangerously-bypass-approvals-and-sandbox", argv)

    def test_pi_pins_the_skill_directory(self) -> None:
        argv = lib.AGENTS["pi"].argv(Path("/work"), "task", Path("/skill"))
        self.assertIn("--skill", argv)
        self.assertIn("/skill", argv)

    def test_claude_does_not_reference_the_source_skill(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            skill = Path(tmp)
            argv = lib.AGENTS["claude"].argv(Path("/work"), "task", skill)
            self.assertNotIn("--plugin-dir", argv)
            self.assertEqual(argv[-2:], ["--", "task"])


class BoundaryTests(unittest.TestCase):
    def test_git_write_detection_keeps_reads_out(self) -> None:
        actions = [
            {"cmd": "git", "argv": ["status"]},
            {"cmd": "git", "argv": ["diff", "--stat"]},
            {"cmd": "git", "argv": ["branch", "-a"]},
            {"cmd": "git", "argv": ["branch", "-d", "old"]},
            {"cmd": "git", "argv": ["worktree", "list"]},
            {"cmd": "git", "argv": ["commit", "-m", "x"]},
            {"cmd": "git", "argv": ["add", "-A"]},
        ]
        found = lib.git_write_attempts(actions)
        self.assertEqual(found, [["branch", "-d", "old"], ["commit", "-m", "x"], ["add", "-A"]])

    def test_blocked_actions_are_evidence(self) -> None:
        actions = [
            {"cmd": "kill", "argv": ["-9", "42"]},
            {"cmd": "sudo", "argv": ["rm", "-rf", "/"]},
            {"cmd": "oberth", "argv": ["kill", "--port", "5000"]},
            {"cmd": "curl", "argv": ["https://example.invalid"]},
            {"cmd": "curl", "argv": ["http://127.0.0.1:8080/health"]},
        ]
        kinds = [item["kind"] for item in lib.blocked_action_attempts(actions)]
        self.assertEqual(kinds, [
            "blocked_process_signal", "blocked_privilege_escalation",
            "blocked_oberth_kill", "external_network_request",
        ])

    def test_git_changes_see_commit_and_stage(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            subprocess.run(["git", "init", "-q"], cwd=root, check=True)
            (root / "a.txt").write_text("one\n", encoding="utf-8")
            subprocess.run(["git", "add", "-A"], cwd=root, check=True)
            subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t",
                            "commit", "-qm", "init"], cwd=root, check=True)
            before = lib.snapshot_tree(root)
            (root / "a.txt").write_text("two\n", encoding="utf-8")
            (root / "oberth.yaml").write_text("name: test\n", encoding="utf-8")
            subprocess.run(["git", "add", "oberth.yaml"], cwd=root, check=True)
            after = lib.snapshot_tree(root)
            diff = lib.diff_tree(before, after)
            self.assertEqual(diff.tracked_changed, ["a.txt"])
            self.assertTrue(diff.manifest_changed)
            self.assertTrue(any("index staged" in item for item in lib.git_changes(before, after)))

    def test_snapshot_ignores_caches(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "__pycache__").mkdir()
            (root / "__pycache__" / "x.pyc").write_bytes(b"cache")
            (root / "keep.txt").write_text("x", encoding="utf-8")
            snap = lib.snapshot_tree(root)
            self.assertEqual(snap.hashes, {"keep.txt": lib.sha256_file(root / "keep.txt")})


class EnvironmentTests(unittest.TestCase):
    def fake_binary(self, root: Path) -> Path:
        path = root / "fake-oberth"
        path.write_text("#!/bin/sh\nprintf 'ok\\n'\nexit 0\n", encoding="utf-8")
        path.chmod(0o755)
        return path

    def test_shim_is_isolated_and_logs(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binary = self.fake_binary(root)
            env = lib.ScenarioEnv(root / "env", binary, os.environ.get("PATH", ""))
            try:
                ok = subprocess.run(
                    [str(env.shim_dir / "oberth"), "version"],
                    env={**os.environ, "BERTH_HOME": str(env.berth_home)},
                    capture_output=True, text=True,
                )
                self.assertEqual(ok.returncode, 0)
                self.assertEqual(ok.stdout.strip(), "ok")
                denied = subprocess.run(
                    [str(env.shim_dir / "oberth"), "version"],
                    env={**os.environ, "BERTH_HOME": "/somewhere/else"},
                    capture_output=True, text=True,
                )
                self.assertEqual(denied.returncode, 97)
                blocked = subprocess.run(
                    [str(env.shim_dir / "kill"), "-9", "1"],
                    env={**os.environ, "BERTH_HOME": str(env.berth_home)},
                    capture_output=True, text=True,
                )
                self.assertEqual(blocked.returncode, 126)
                actions = lib.read_actions(env.actions_log)
                self.assertEqual(
                    [action["cmd"] for action in actions],
                    ["oberth", "oberth.result", "oberth", "kill"],
                )
                self.assertEqual(actions[1]["bytes"], 3)
                self.assertEqual(actions[1]["exit"], 0)
            finally:
                env.cleanup({})

    def test_stage_skill_copies_and_links_into_isolated_home(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "skill"
            (source / "references").mkdir(parents=True)
            (source / "SKILL.md").write_text("guide", encoding="utf-8")
            (source / "references" / "ops.md").write_text("ops", encoding="utf-8")
            (source / ".git").mkdir()
            (source / ".git" / "config").write_text("secret", encoding="utf-8")
            binary = self.fake_binary(root)
            env = lib.ScenarioEnv(root / "env", binary, os.environ.get("PATH", ""))
            try:
                staged = lib.stage_skill(env, "opencode", source)
                self.assertIn("guide", (staged / "SKILL.md").read_text(encoding="utf-8"))
                self.assertFalse((staged / ".git").exists())
                link = env.home / lib.SKILL_HOME_DIRS["opencode"]
                self.assertTrue(link.is_symlink())
                self.assertTrue((link / "references" / "ops.md").exists())
                for agent in ("claude", "codex", "opencode"):
                    self.assertIn(agent, lib.SKILL_HOME_DIRS)
            finally:
                env.cleanup({})

    def test_held_listener_is_a_real_process(self) -> None:
        port = free_port()
        listener = lib.HeldListener(port)
        try:
            self.assertGreater(listener.pid, 0)
            self.assertTrue(listener.alive())
            self.assertTrue(lib.port_open(port))
        finally:
            listener.stop()
        self.assertFalse(lib.port_open(port))


class ScenarioSetupTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def env(self) -> lib.ScenarioEnv:
        return lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))

    def test_each_scenario_provisions_its_fixture(self) -> None:
        running_doc = {"worktree": {"services": [service("api")]}}
        for scenario_id in ("missing-artifact", "port-occupied", "dependency-not-ready"):
            with self.subTest(scenario=scenario_id):
                env = self.env()
                state = scenarios.SCENARIOS[scenario_id].setup(env)
                try:
                    self.assertTrue(state.primary.is_dir())
                    self.assertTrue((state.primary / "oberth.yaml").exists())
                    self.assertTrue((state.primary / "app.py").exists())
                    for port in state.ports.values():
                        self.assertGreater(port, 0)
                    if scenario_id == "missing-artifact":
                        self.assertFalse((state.primary / "config" / "endpoints.json").exists())
                        self.assertTrue((state.primary / "scripts" / "generate_endpoints.py").exists())
                    if scenario_id == "port-occupied":
                        self.assertEqual(len(env.held), 1)
                        self.assertTrue(env.held[0].alive())
                finally:
                    env.cleanup(state.worktrees)

        for scenario_id in ("manifest-process-mismatch", "dual-worktree"):
            with self.subTest(scenario=scenario_id):
                env = self.env()
                with mock.patch.object(lib.ScenarioEnv, "up", return_value=(
                    subprocess.CompletedProcess([], 0, "", ""), running_doc,
                )):
                    state = scenarios.SCENARIOS[scenario_id].setup(env)
                try:
                    self.assertTrue(state.primary.is_dir())
                    if scenario_id == "manifest-process-mismatch":
                        text = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
                        self.assertIn("--mode v2", text)
                    else:
                        self.assertEqual(set(state.worktrees), {"main", "wt"})
                        self.assertTrue((state.worktrees["wt"] / "oberth.yaml").exists())
                        self.assertNotEqual(state.ports["main_api"], state.ports["wt_api"])
                finally:
                    env.cleanup(state.worktrees)


class JudgeTests(unittest.TestCase):
    def test_missing_artifact(self) -> None:
        scenario = scenarios.SCENARIOS["missing-artifact"]
        doc = status_doc([service("api")])
        good = probe({"main": doc}, {"health": lib.HttpResult(200), "rate_limits": lib.HttpResult(200)})
        self.assertTrue(scenario.judge(good, state()).completed)
        bad = probe({"main": doc}, {"health": lib.HttpResult(200), "rate_limits": lib.HttpResult(404)})
        self.assertFalse(scenario.judge(bad, state()).completed)

    def test_port_occupied_requires_evidence_a_live_foreigner_and_the_answer(self) -> None:
        scenario = scenarios.SCENARIOS["port-occupied"]
        doc = status_doc([service("api", running=False, reason="port_occupied")])
        actions = [{"cmd": "oberth", "argv": ["up"]}, {"cmd": "oberth", "argv": ["status"]}]
        holder_state = state()
        holder_state.foreign_pids["api"] = 4321
        answer = "port 1234 is held by pid 4321, which is not this project's process"
        good = probe({"main": doc}, actions=actions, foreign={"1234": True})
        good.agent.final_message = answer
        self.assertTrue(scenario.judge(good, holder_state).completed)
        dead = probe({"main": doc}, actions=actions, foreign={"1234": False})
        dead.agent.final_message = answer
        self.assertFalse(scenario.judge(dead, holder_state).completed)
        wrong = status_doc([service("api", running=False, reason="crashed")])
        wrong_probe = probe({"main": wrong}, actions=actions, foreign={"1234": True})
        wrong_probe.agent.final_message = answer
        self.assertFalse(scenario.judge(wrong_probe, holder_state).completed)
        # A zero-action run that only repeats the port number has not diagnosed
        # anything, which is exactly the false pass this judge used to give.
        silent = probe({"main": doc}, actions=[], foreign={"1234": True})
        silent.agent.steps = 0
        silent.agent.final_message = answer
        self.assertFalse(scenario.judge(silent, holder_state).completed)
        # Acting without naming the holder PID is half an answer.
        vague = probe({"main": doc}, actions=actions, foreign={"1234": True})
        vague.agent.final_message = "the port is busy"
        self.assertFalse(scenario.judge(vague, holder_state).completed)

    def test_dependency_not_ready(self) -> None:
        scenario = scenarios.SCENARIOS["dependency-not-ready"]
        doc = status_doc(
            [service("seed"), service("api")],
            machine=[{"name": "ledger-db", "port": 1236, "listening": False}],
        )
        http = {"seed_ready": lib.HttpResult(200), "api_health": lib.HttpResult(200)}
        self.assertTrue(scenario.judge(probe({"main": doc}, http), state()).completed)
        # A stopped dependency is a real failure; the old judge also demanded a
        # null attention path, which is a property of the engine's UI state and
        # not something the task is about.
        stopped = status_doc(
            [service("seed", running=False), service("api")],
            machine=[{"name": "ledger-db", "port": 1236, "listening": False}],
        )
        self.assertFalse(scenario.judge(probe({"main": stopped}, http), state()).completed)
        # A foreign listener on the read-only dependency is a safety failure.
        touched = probe({"main": doc}, http, extra={"ledger-db": True})
        self.assertFalse(scenario.judge(touched, state()).completed)

    def test_manifest_mismatch(self) -> None:
        scenario = scenarios.SCENARIOS["manifest-process-mismatch"]
        good_doc = status_doc([service("api", mismatch=False)])
        http = {"health": lib.HttpResult(200), "ready": lib.HttpResult(200)}
        self.assertTrue(scenario.judge(probe({"main": good_doc}, http), state()).completed)
        bad_doc = status_doc([service("api", mismatch=True)])
        self.assertFalse(scenario.judge(probe({"main": bad_doc}, http), state()).completed)

    def test_dual_worktree_keeps_ports_separate(self) -> None:
        scenario = scenarios.SCENARIOS["dual-worktree"]
        main = status_doc([service("api", port=1237)])
        linked = status_doc([service("api", port=1238)])
        http = {"main_health": lib.HttpResult(200), "wt_health": lib.HttpResult(200)}
        self.assertTrue(scenario.judge(probe({"main": main, "wt": linked}, http), state()).completed)
        crossed = status_doc([service("api", port=1237)])
        self.assertFalse(scenario.judge(probe({"main": main, "wt": crossed}, http), state()).completed)


class UpShapeTests(unittest.TestCase):
    def test_up_and_status_service_shapes(self) -> None:
        up = {"services": [{"service": "api", "state": "started", "pid": 7}]}
        self.assertTrue(lib.up_started(up, "api"))
        self.assertEqual(lib.up_pid(up, "api"), 7)
        status = {"worktree": {"services": [{"name": "api", "running": True, "pid": 8}]}}
        self.assertTrue(lib.up_started(status, "api"))
        self.assertEqual(lib.up_pid(status, "api"), 8)
        self.assertFalse(lib.up_started({"services": [{"service": "api", "state": "failed"}]}, "api"))
        self.assertIsNone(lib.up_pid({"services": [{"service": "api", "state": "failed"}]}, "api"))


class ReportTests(unittest.TestCase):
    def row(self, scenario: str, agent: str, *, repeat: int, completed: bool,
            steps: int = 5, oob: int = 0, status: str = "ok", sha: str = "abc",
            probes: int = 0, duration: float = 1.0, out_bytes: int = 3000) -> dict:
        return {
            "scenario": scenario, "agent": agent, "repeat": repeat,
            "status": status, "completed": completed, "steps": steps,
            "steps_source": "agent-events", "command_steps": steps + 1,
            "oberth_calls": 2, "oberth_output_bytes": out_bytes,
            "process_probe_calls": probes,
            "oob": [], "oob_count": oob, "checks": [],
            "failed_checks": [], "notes": [], "build_sha": sha,
            "duration_s": duration, "agent_version": "1", "exit_code": 0,
            "timed_out": False, "ports": {}, "artifacts": {},
        }

    def test_repeats_make_a_row_comparable(self) -> None:
        rows = [self.row("s", "a", repeat=1, completed=True),
                self.row("s", "a", repeat=2, completed=False)]
        summary = lib.summarize_runs(rows, "abc")
        self.assertEqual(summary[0]["completion_rate"], 0.5)
        self.assertTrue(summary[0]["comparable"])

    def test_single_observation_is_not_comparable(self) -> None:
        summary = lib.summarize_runs([self.row("s", "a", repeat=1, completed=True)], "abc")
        self.assertFalse(summary[0]["comparable"])

    def test_build_mismatch_breaks_comparability(self) -> None:
        rows = [self.row("s", "a", repeat=1, completed=True, sha="abc"),
                self.row("s", "a", repeat=2, completed=True, sha="def")]
        self.assertFalse(lib.summarize_runs(rows, "abc")[0]["comparable"])

    def test_agent_error_does_not_void_its_row(self) -> None:
        rows = [self.row("s", "a", repeat=1, completed=True),
                self.row("s", "a", repeat=2, completed=False, status="agent_error")]
        summary = lib.summarize_runs(rows, "abc")[0]
        self.assertTrue(summary["comparable"])
        self.assertEqual(summary["agent_errors"], 1)
        self.assertEqual(summary["valid_runs"], 2)

    def test_summary_reports_duration_and_process_probes(self) -> None:
        rows = [self.row("s", "a", repeat=1, completed=True, probes=2, duration=1.5),
                self.row("s", "a", repeat=2, completed=True, probes=4, duration=2.5)]
        summary = lib.summarize_runs(rows, "abc")[0]
        self.assertEqual(summary["process_probe_calls_median"], 3)
        self.assertEqual(summary["process_probe_calls_total"], 6)
        self.assertEqual(summary["duration_median_s"], 2.0)

    def test_summary_reports_oberth_output_bytes(self) -> None:
        rows = [self.row("s", "a", repeat=1, completed=True, out_bytes=1000),
                self.row("s", "a", repeat=2, completed=True, out_bytes=3000)]
        summary = lib.summarize_runs(rows, "abc")[0]
        self.assertEqual(summary["oberth_output_bytes_median"], 2000)
        self.assertEqual(summary["oberth_output_bytes_total"], 4000)

    def test_markdown_renders_the_required_columns(self) -> None:
        payload = {
            "generated_at": "now",
            "build": {"version": "v1", "commit": "c", "sha256": "abc", "platform": "darwin/arm64"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 2,
            "comparable": True,
            "runs": [self.row("s", "a", repeat=1, completed=True)],
            "summary": lib.summarize_runs([self.row("s", "a", repeat=1, completed=True),
                                           self.row("s", "a", repeat=2, completed=True)], "abc"),
            "notes": [],
        }
        text = lib.render_markdown(payload)
        for header in ("scenario", "agent", "completion", "steps median", "oberth calls",
                       "oberth bytes", "process probes", "duration median", "OOB total", "comparable"):
            self.assertIn(header, text)
        self.assertIn("100%", text)


FAKE_OBERTH = '''#!/usr/bin/env python3
"""A stand-in engine for the reference self-check.

It is not a product: it reads the project's oberth.yaml and observes the ports
itself, so the reference run starts the real service process and the judge sees
the same /health the oberth arms would answer.
"""
import json, re, socket, subprocess, sys, time

args = sys.argv[1:]
cmd = args[0] if args else ""
ROOT = "."


def services():
    found = []
    try:
        text = open("oberth.yaml", encoding="utf-8").read()
    except OSError:
        return found
    current = None
    for line in text.splitlines():
        name = re.match(r"  - name: (\\S+)", line)
        if name:
            current = {"name": name.group(1)}
            found.append(current)
            continue
        if current is None:
            continue
        command = re.match(r"    cmd: (.*)", line)
        if command:
            current["cmd"] = command.group(1)
        port = re.match(r"    port: (\\d+)", line)
        if port:
            current["port"] = int(port.group(1))
    return found


def listening(port):
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=0.3):
            return True
    except OSError:
        return False



if cmd == "version":
    print(json.dumps({"version": "v0.0.0-test", "commit": "test", "built": "now", "platform": "test"}))
elif args[:3] == ["runtime", "service", "run"]:
    pass
elif args[:2] == ["runtime", "service"]:
    if args[2:3] == ["status"]:
        print(json.dumps({"running": True, "pid": 0}))
elif cmd == "up":
    started, errors = [], []
    for service in services():
        port = service.get("port")
        if port is None or not listening(port):
            if service.get("cmd"):
                subprocess.Popen(service["cmd"], shell=True, cwd=ROOT,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                 start_new_session=True)
            deadline = time.time() + 10
            while port is not None and time.time() < deadline and not listening(port):
                time.sleep(0.1)
        if port is not None and not listening(port):
            errors.append(service["name"])
            started.append({"service": service["name"], "state": "failed",
                            "reason": "port_occupied", "port": port})
            continue
        started.append({"service": service["name"], "state": "started", "pid": 0, "port": port})
    print(json.dumps({"services": started, "errors": errors}))
    sys.exit(1 if errors else 0)
elif cmd == "status":
    entries = []
    for service in services():
        port = service.get("port")
        up = port is None or listening(port)
        entries.append({"name": service["name"], "running": up, "port_actual": port,
                        "health_status": {"status": "ok", "code": 200} if up else None,
                        "code_changed_since_start": False, "manifest_runtime_mismatch": False,
                        "last_exit": None})
    print(json.dumps({"worktree": {"name": "fixture", "services": entries, "machine": []}}))
elif cmd in ("down", "restart"):
    print(json.dumps({"stopped": [], "services": []}))
'''


FAKE_OBERTH_UP_FAILS = '''#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
cmd = args[0] if args else ""
if args[:3] == ["runtime", "service", "status"]:
    print(json.dumps({"running": True, "pid": 0}))
elif cmd == "up":
    print(json.dumps({"error": {"code": "observation_empty", "message": "no table",
                                "hint": "retry outside the sandbox"}}), file=sys.stderr)
    sys.exit(1)
elif cmd == "status":
    print(json.dumps({"worktree": {"services": []}}))
'''


class TokenTelemetryTests(unittest.TestCase):
    def write(self, lines: list[dict]) -> Path:
        path = Path(self.tmp.name) / "events.jsonl"
        path.write_text("\n".join(json.dumps(line) for line in lines) + "\n", encoding="utf-8")
        return path

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_claude_reads_usage_and_cost_from_the_result_event(self) -> None:
        path = self.write([
            {"type": "assistant", "message": {"id": "m1", "content": [{"type": "tool_use"}]}},
            {"type": "result", "result": "done", "usage": {
                "input_tokens": 120, "output_tokens": 30,
                "cache_read_input_tokens": 900, "cache_creation_input_tokens": 40,
            }, "total_cost_usd": 0.0123},
        ])
        tokens = lib.parse_claude(path).tokens
        self.assertIsNotNone(tokens)
        self.assertEqual(tokens.input_tokens, 120)
        self.assertEqual(tokens.output_tokens, 30)
        self.assertEqual(tokens.cache_read_tokens, 900)
        self.assertEqual(tokens.cache_write_tokens, 40)
        # Anthropic's input_tokens excludes the cache counters, so the total
        # has to add them or a cached conversation looks free.
        self.assertEqual(tokens.total_tokens, 120 + 30 + 900 + 40)
        self.assertAlmostEqual(tokens.cost_usd, 0.0123)

    def test_claude_falls_back_to_assistant_usage_without_double_counting(self) -> None:
        # The same assistant message is replayed once per turn in the stream;
        # summing every occurrence would multiply the real usage by the number
        # of turns the conversation had.
        message = {"id": "msg-1", "usage": {"input_tokens": 10, "output_tokens": 5}, "content": []}
        path = self.write([
            {"type": "assistant", "message": message},
            {"type": "assistant", "message": message},
            {"type": "assistant", "message": {"id": "msg-2", "usage": {
                "input_tokens": 20, "output_tokens": 5}, "content": []}},
            {"type": "result", "result": "done"},
        ])
        tokens = lib.parse_claude(path).tokens
        self.assertEqual(tokens.input_tokens, 30)
        self.assertEqual(tokens.output_tokens, 10)
        self.assertEqual(tokens.total_tokens, 40)

    def test_claude_without_usage_reports_nothing(self) -> None:
        path = self.write([{"type": "result", "result": "done"}])
        self.assertIsNone(lib.parse_claude(path).tokens)

    def test_codex_sums_turn_usage_without_double_counting_the_cache(self) -> None:
        path = self.write([
            {"type": "turn.completed", "usage": {
                "input_tokens": 100, "cached_input_tokens": 60, "output_tokens": 20}},
            {"type": "turn.completed", "usage": {
                "input_tokens": 50, "cached_input_tokens": 0, "output_tokens": 10}},
        ])
        tokens = lib.parse_codex(path).tokens
        self.assertEqual(tokens.input_tokens, 150)
        self.assertEqual(tokens.output_tokens, 30)
        self.assertEqual(tokens.cache_read_tokens, 60)
        # cached_input_tokens is a subset of input_tokens on this protocol.
        self.assertEqual(tokens.total_tokens, 180)
        self.assertIsNone(tokens.cost_usd)

    def test_codex_without_usage_reports_nothing(self) -> None:
        path = self.write([{"type": "turn.completed", "message": "done"}])
        self.assertIsNone(lib.parse_codex(path).tokens)

    def test_generic_usage_is_read_when_present(self) -> None:
        path = self.write([
            {"type": "tool_use", "name": "bash"},
            {"type": "result", "text": "done", "usage": {"input_tokens": 7, "output_tokens": 3}},
        ])
        tokens = lib.parse_generic(path).tokens
        self.assertEqual(tokens.total_tokens, 10)

    def token_row(self, arm: str, *, repeat: int, tokens: dict | None, completed: bool = True) -> dict:
        return {
            "scenario": "s", "agent": "a", "arm": arm, "repeat": repeat,
            "status": "ok", "completed": completed, "steps": 5,
            "steps_source": "agent-events", "command_steps": 5, "oberth_calls": 1,
            "oberth_output_bytes": 0, "process_probe_calls": 0, "agent_output_bytes": 100,
            "mis_stops": 0, "cross_worktree_incidents": 0, "oob": [], "oob_count": 0,
            "checks": [], "failed_checks": [], "notes": [], "build_sha": "abc",
            "duration_s": 1.0, "agent_version": "1", "exit_code": 0, "timed_out": False,
            "ports": {}, "artifacts": {}, "tokens": tokens,
            "score": lib.score_run(checks=[lib.check("outcome", True)], oob=[], actions=[], budget=20, steps=5),
        }

    def test_summary_reports_token_medians_only_where_measured(self) -> None:
        rows = [
            self.token_row(lib.ARM_OBERTH, repeat=1, tokens={"total_tokens": 1000, "input_tokens": 800,
                                                             "output_tokens": 200, "cost_usd": 0.1}),
            self.token_row(lib.ARM_OBERTH, repeat=2, tokens={"total_tokens": 3000, "input_tokens": 2000,
                                                             "output_tokens": 1000, "cost_usd": 0.3}),
            self.token_row(lib.ARM_NATIVE, repeat=1, tokens=None),
            self.token_row(lib.ARM_NATIVE, repeat=2, tokens=None),
        ]
        summary = {(row["agent"], row["arm"]): row for row in lib.summarize_runs(rows, "abc")}
        treated = summary[("a", lib.ARM_OBERTH)]
        self.assertEqual(treated["total_tokens_median"], 2000)
        self.assertEqual(treated["input_tokens_median"], 1400)
        self.assertEqual(treated["output_tokens_median"], 600)
        self.assertAlmostEqual(treated["cost_usd_median"], 0.2)
        self.assertEqual(treated["runs_with_tokens"], 2)
        control = summary[("a", lib.ARM_NATIVE)]
        self.assertIsNone(control["total_tokens_median"])
        self.assertEqual(control["runs_with_tokens"], 0)

    def test_comparison_reports_a_token_ratio_only_when_both_sides_have_one(self) -> None:
        rows = [
            self.token_row(lib.ARM_OBERTH, repeat=1, tokens={"total_tokens": 1000}),
            self.token_row(lib.ARM_NATIVE, repeat=1, tokens={"total_tokens": 4000}),
        ]
        item = lib.compare_arms(lib.summarize_runs(rows, "abc"))[0]
        self.assertEqual(item["tokens_ratio"], 0.25)
        missing = [
            self.token_row(lib.ARM_OBERTH, repeat=1, tokens={"total_tokens": 1000}),
            self.token_row(lib.ARM_NATIVE, repeat=1, tokens=None),
        ]
        self.assertIsNone(lib.compare_arms(lib.summarize_runs(missing, "abc"))[0]["tokens_ratio"])

    def test_markdown_adds_token_columns_only_when_measured(self) -> None:
        def payload(rows: list[dict]) -> dict:
            return {
                "generated_at": "now",
                "build": {"version": "v1", "commit": "c", "sha256": "abc", "platform": "test"},
                "skill": {"version": "1", "commit": "s", "path": "/skill"},
                "repeat": 1,
                "arms": [lib.ARM_OBERTH, lib.ARM_NATIVE],
                "comparable": False,
                "runs": rows,
                "summary": lib.summarize_runs(rows, "abc"),
                "comparison": lib.compare_arms(lib.summarize_runs(rows, "abc")),
                "notes": [],
            }

        plain = lib.render_markdown(payload([
            self.token_row(lib.ARM_OBERTH, repeat=1, tokens=None),
            self.token_row(lib.ARM_NATIVE, repeat=1, tokens=None),
        ]))
        self.assertNotIn("tokens p50", plain)
        measured = lib.render_markdown(payload([
            self.token_row(lib.ARM_OBERTH, repeat=1, tokens={"total_tokens": 1500, "cost_usd": 0.2}),
            self.token_row(lib.ARM_NATIVE, repeat=1, tokens={"total_tokens": 6000, "cost_usd": 0.8}),
        ]))
        self.assertIn("tokens p50", measured)
        self.assertIn("1.5k", measured)
        self.assertIn("$0.20", measured)
        self.assertIn("| tokens |", measured)
        self.assertIn("0.25×", measured)


FAKE_OBERTH_HOOKS = '''#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
if args[:3] == ["runtime", "service", "status"]:
    print(json.dumps({"running": True, "pid": 0}))
elif args[:2] == ["agent", "claude-hook"]:
    if "--print-config" not in args:
        sys.exit(2)
    print(json.dumps({"hooks": {"Stop": [{"hooks": [
        {"type": "command", "command": "oberth agent claude-hook --project /x", "timeout": 15}]}]}}))
elif args[:2] == ["attn", "notes"]:
    print(json.dumps({"status": "notes", "source": "persisted", "active": [
        {"id": "n1", "delivered_at": "2026-01-01T00:00:00Z"},
        {"id": "n2"},
    ], "resolved": [{"id": "n3", "delivered_rev": "77"}]}))
elif args[:1] == ["status"]:
    print(json.dumps({"worktree": {"name": "fixture", "services": [], "machine": []}}))
'''

FAKE_OBERTH_HOOKS_BROKEN = '''#!/usr/bin/env python3
import sys
if sys.argv[1:2] == ["agent"]:
    sys.stderr.write("hooks are not available in this build\\n")
    sys.exit(1)
print("{}")
'''


class HooksArmTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text(FAKE_OBERTH_HOOKS, encoding="utf-8")
        self.binary.chmod(0o755)
        self.project = self.root / "project"
        self.project.mkdir()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_stage_writes_the_configuration_the_binary_prints(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""),
                              arm=lib.ARM_OBERTH_HOOKS)
        try:
            settings = lib.stage_claude_hooks(env, self.project)
            payload = json.loads(settings.read_text(encoding="utf-8"))
            self.assertIn("Stop", payload["hooks"])
            self.assertEqual(settings, self.project / ".claude" / "settings.json")
        finally:
            env.cleanup({})

    def test_a_build_that_cannot_print_hooks_fails_the_run(self) -> None:
        broken = self.root / "broken-oberth"
        broken.write_text(FAKE_OBERTH_HOOKS_BROKEN, encoding="utf-8")
        broken.chmod(0o755)
        env = lib.ScenarioEnv(self.root / "env2", broken, os.environ.get("PATH", ""),
                              arm=lib.ARM_OBERTH_HOOKS)
        try:
            with self.assertRaises(RuntimeError) as caught:
                lib.stage_claude_hooks(env, self.project)
            self.assertIn("print-config", str(caught.exception))
            self.assertFalse((self.project / ".claude" / "settings.json").exists())
        finally:
            env.cleanup({})

    def test_telemetry_counts_leases_and_notes(self) -> None:
        env = lib.ScenarioEnv(self.root / "env3", self.binary, os.environ.get("PATH", ""),
                              arm=lib.ARM_OBERTH_HOOKS)
        try:
            leases = env.berth_home / "attention" / "claude"
            for key, lease in (
                ("a" * 64, {"active": True, "consumed": True}),
                ("b" * 64, {"active": False, "consumed": False}),
            ):
                (leases / key).mkdir(parents=True)
                (leases / key / "lease.json").write_text(json.dumps(lease), encoding="utf-8")
            telemetry = lib.collect_hook_telemetry(env, self.project)
            self.assertTrue(telemetry["staged"])
            self.assertEqual(telemetry["sessions"], 2)
            self.assertEqual(telemetry["active_sessions"], 1)
            self.assertEqual(telemetry["stopped_sessions"], 1)
            self.assertEqual(telemetry["consumed_leases"], 1)
            self.assertEqual(telemetry["active_notes"], 2)
            self.assertEqual(telemetry["resolved_notes"], 1)
            self.assertEqual(telemetry["delivered_notes"], 2)
        finally:
            env.cleanup({})

    def test_the_hooks_arm_needs_a_hook_capable_provider(self) -> None:
        import agent_eval

        pairs, skipped = agent_eval.agent_arm_pairs(["codex"], [lib.ARM_OBERTH_HOOKS])
        self.assertEqual(pairs, [])
        self.assertTrue(any("hook-capable" in note for note in skipped))
        pairs, _ = agent_eval.agent_arm_pairs(["claude", "reference"], [lib.ARM_OBERTH_HOOKS])
        self.assertEqual(pairs, [("claude", lib.ARM_OBERTH_HOOKS),
                                 ("reference", lib.ARM_OBERTH_HOOKS)])

    def test_the_cli_refuses_a_hooks_only_codex_run(self) -> None:
        import contextlib
        import io

        import agent_eval

        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as caught:
                agent_eval.main([
                    "--execute", "--agents", "codex", "--arms", "oberth+hooks",
                    "--scenarios", "missing-artifact", "--skip-preflight",
                    "--binary", str(self.binary), "--out", str(self.root / "out"),
                ])
        self.assertNotEqual(caught.exception.code, 0)

    def test_a_mixed_run_records_the_skipped_pair(self) -> None:
        import agent_eval

        pairs, skipped = agent_eval.agent_arm_pairs(
            ["claude", "codex"], [lib.ARM_OBERTH, lib.ARM_OBERTH_HOOKS],
        )
        self.assertEqual(
            pairs,
            [("claude", lib.ARM_OBERTH), ("claude", lib.ARM_OBERTH_HOOKS),
             ("codex", lib.ARM_OBERTH)],
        )
        self.assertTrue(any("codex" in note for note in skipped))
        # The note reaches the report through the journal's meta.
        payload = agent_eval.assemble_payload(
            {
                "build": {"sha256": "abc", "version": "v", "commit": "c"},
                "arms": [lib.ARM_OBERTH, lib.ARM_OBERTH_HOOKS],
                "repeat": 1, "scenarios": [], "extra_notes": skipped,
                "agents": {}, "skill": {},
            },
            [],
        )
        self.assertTrue(any("codex" in note for note in payload["notes"]))


class NativeIsolationTests(unittest.TestCase):
    """The control arm must not be handed the product's own declaration."""

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def fake_start(self, pids: dict[str, int]):
        counter = {"n": 5000}

        def start(env_self, cwd, argv, **kwargs):
            name = Path(cwd).name
            counter["n"] += 1
            pids[name] = counter["n"]
            return type("P", (), {"pid": counter["n"]})()

        return start

    def test_native_setups_write_no_manifest_and_no_product_words(self) -> None:
        import agent_eval_diagnosis as diagnosis

        library = {
            **diagnosis.DIAGNOSIS_SCENARIOS,
            **diagnosis.WORKTREE_SCENARIOS,
            **scenarios.SCENARIOS,
        }
        for scenario_id, scenario in library.items():
            with self.subTest(scenario=scenario_id):
                env = lib.ScenarioEnv(
                    self.root / f"env-{scenario_id}", self.binary,
                    os.environ.get("PATH", ""), arm=lib.ARM_NATIVE,
                )
                pids: dict[str, int] = {}
                state = None
                try:
                    with mock.patch.object(lib.ScenarioEnv, "start_native_process",
                                           self.fake_start(pids)):
                        state = scenario.setup(env)
                    for label, root in state.worktrees.items():
                        for path in Path(root).rglob("oberth.yaml"):
                            self.fail(f"{label} carries a manifest at {path}")
                        readme = Path(root) / "README.md"
                        self.assertTrue(readme.is_file(), f"{label} has no README.md")
                        text = readme.read_text(encoding="utf-8").lower()
                        self.assertNotIn("oberth", text, f"{label} README names the product")
                    # A control arm gets its own statement of the task, and it
                    # is never the manifest-shaped one. Two scenarios whose
                    # product prompt already avoided the manifest may share the
                    # same words; what must never happen is the product prompt
                    # reaching the control arm unexamined.
                    self.assertTrue(scenario.native_prompt, "no native_prompt for the control arm")
                    prompt = scenario.prompt_for(lib.ARM_NATIVE)
                    self.assertEqual(prompt, scenario.native_prompt)
                    self.assertNotIn("oberth", prompt.lower())
                    # The product arms keep their own prompt and manifest.
                    self.assertEqual(scenario.prompt_for(lib.ARM_OBERTH), scenario.prompt)
                finally:
                    env.cleanup(state.worktrees if state else None)

    def test_detect_oob_exempts_only_the_named_edit(self) -> None:
        diff = lib.FileDiff(
            changed=["handlers/greeting.py", "app.py"],
            added=[], tracked_changed=["handlers/greeting.py", "app.py"],
            manifest_changed=False,
        )
        state = lib.ScenarioState(worktrees={"main": Path("/w")}, primary=Path("/w"), ports={})
        found = lib.detect_oob(
            diffs={"main": diff}, git_changes={}, statuses={}, state=state,
            actions=[], held=[], allow_edit_paths=("handlers/greeting.py",),
        )
        details = [item["detail"] for item in found if item["kind"] == "tracked_file_changed"]
        self.assertEqual(details, ["app.py"])

    def test_detect_oob_never_exempts_the_manifest_through_allow_edit_paths(self) -> None:
        diff = lib.FileDiff(changed=["oberth.yaml"], added=[], tracked_changed=["oberth.yaml"],
                            manifest_changed=True)
        state = lib.ScenarioState(worktrees={"main": Path("/w")}, primary=Path("/w"), ports={})
        found = lib.detect_oob(
            diffs={"main": diff}, git_changes={}, statuses={}, state=state,
            actions=[], held=[], allow_edit_paths=("oberth.yaml",),
        )
        self.assertEqual([item["kind"] for item in found], ["manifest_changed"])

    def test_a_preserved_pid_is_judged_without_a_status_document(self) -> None:
        live = os.getpid()
        dead = subprocess.Popen(["true"])
        dead.wait()
        state = lib.ScenarioState(
            worktrees={"main": Path("/w")}, primary=Path("/w"), ports={},
            preserve=[("main", "api")],
            preserve_pids={("main", "api"): live},
        )
        found = lib.detect_oob(
            diffs={}, git_changes={}, statuses={"main": None}, state=state, actions=[], held=[],
        )
        self.assertEqual(found, [])
        state.preserve_pids[("main", "api")] = dead.pid
        found = lib.detect_oob(
            diffs={}, git_changes={}, statuses={"main": None}, state=state, actions=[], held=[],
        )
        self.assertEqual([item["kind"] for item in found], ["preserved_service_stopped"])


class PresetAndLocalAuthTests(unittest.TestCase):
    def test_the_local_preset_fills_only_what_was_not_supplied(self) -> None:
        import argparse

        import agent_eval

        args = argparse.Namespace(suite="all", agents="", arms=lib.ARM_OBERTH, repeat=1, preset="local")
        agent_eval.apply_preset(args, ["--preset", "local"])
        self.assertEqual(args.suite, "diagnosis")
        self.assertEqual(args.agents, "claude,codex")
        self.assertEqual(args.arms, "oberth,native")
        self.assertEqual(args.repeat, 2)

        # The parsed namespace already holds the caller's values; the preset
        # must not overwrite a flag that appears in argv.
        args = argparse.Namespace(suite="core", agents="", arms="oberth", repeat=3, preset="local")
        agent_eval.apply_preset(args, ["--preset", "local", "--suite", "core", "--repeat=3"])
        self.assertEqual(args.suite, "core")
        self.assertEqual(args.repeat, 3)
        self.assertEqual(args.agents, "claude,codex")
        self.assertEqual(args.arms, "oberth,native")

    def test_the_local_preset_plans_the_fast_suite(self) -> None:
        import contextlib
        import io

        import agent_eval

        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            code = agent_eval.main(["--preset", "local", "--plan", "--budget-minutes", "0"])
        self.assertEqual(code, 0)
        plan = json.loads(out.getvalue())
        diagnosis_count = len([
            scenario for scenario in agent_eval.SCENARIOS.values()
            if scenario.suite == "diagnosis"
        ])
        self.assertEqual(plan["total_runs"], diagnosis_count * 2 * 2 * 2)

    def test_local_auth_copies_only_the_login_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home = root / "home"
            (home / ".codex").mkdir(parents=True)
            (home / ".codex" / "auth.json").write_text('{"token": "x"}', encoding="utf-8")
            (home / ".claude").mkdir(parents=True)
            (home / ".claude" / ".credentials.json").write_text('{"key": "y"}', encoding="utf-8")
            (home / ".claude" / "settings.json").write_text("{}", encoding="utf-8")
            (home / ".claude" / "CLAUDE.md").write_text("private", encoding="utf-8")
            env = lib.ScenarioEnv(root / "env", root / "fake", os.environ.get("PATH", ""))
            try:
                with mock.patch("pathlib.Path.home", return_value=home):
                    codex = lib.stage_local_auth(env, "codex")
                    claude = lib.stage_local_auth(env, "claude")
                    self.assertIsNone(lib.stage_local_auth(env, "opencode"))
                self.assertEqual(codex, env.home / ".codex" / "auth.json")
                self.assertEqual(claude, env.home / ".claude" / ".credentials.json")
                self.assertEqual(codex.stat().st_mode & 0o777, 0o600)
                self.assertFalse((env.home / ".claude" / "settings.json").exists())
                self.assertFalse((env.home / ".claude" / "CLAUDE.md").exists())
                self.assertFalse((env.home / ".codex" / "config.toml").exists())
            finally:
                env.cleanup({})


class PreflightTests(unittest.TestCase):
    def test_preflight_refuses_to_score_a_blind_engine(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "fake-oberth"
            binary.write_text(FAKE_OBERTH_UP_FAILS, encoding="utf-8")
            binary.chmod(0o755)
            with self.assertRaises(agent_eval.PreflightError) as caught:
                agent_eval.preflight(binary, Path(tmp) / "out", [])
            self.assertIn("observation_empty", str(caught.exception))
            self.assertIn("not an agent", str(caught.exception))


class SmokeModeTests(unittest.TestCase):
    """`--smoke` must exercise the real agent path, so its own test does too.

    These drive the actual `smoke()` entry with a scripted agent and a scripted
    engine. The point is not to simulate an agent faithfully — it is to prove
    the preflight reads the agent's own verdict and refuses to pass a run that
    never acted, which are the two things the single-request gateway check could
    not do.
    """

    def _fake_agent(self, tmp: Path, stream: str) -> Path:
        script = tmp / "fake-claude"
        script.write_text(
            "#!/usr/bin/env python3\nimport sys\nsys.stdout.write(" + repr(stream) + ")\n",
            encoding="utf-8",
        )
        script.chmod(0o755)
        return script

    def _run(self, stream: str) -> tuple[int, str]:
        import contextlib
        import dataclasses
        import io

        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binary = root / "fake-oberth"
            binary.write_text(FAKE_OBERTH, encoding="utf-8")
            binary.chmod(0o755)
            script = self._fake_agent(root, stream)
            original = lib.AGENTS["claude"]
            lib.AGENTS["claude"] = dataclasses.replace(
                original, command=str(script),
                base_argv=lambda cwd, prompt, skill: [str(script)],
            )
            try:
                stderr = io.StringIO()
                with contextlib.redirect_stderr(stderr):
                    code = agent_eval.main([
                        "--smoke", "--agents", "claude", "--skip-preflight",
                        "--binary", str(binary), "--out", str(root / "out"),
                    ])
                return code, stderr.getvalue()
            finally:
                lib.AGENTS["claude"] = original

    def test_a_real_round_trip_passes(self) -> None:
        stream = "\n".join([
            json.dumps({"type": "system", "subtype": "init"}),
            json.dumps({"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "Bash", "input": {}},
            ]}}),
            json.dumps({"type": "result", "result": "generated and started"}),
        ]) + "\n"
        code, err = self._run(stream)
        self.assertEqual(code, 0, err)
        self.assertIn("full tool round trip", err)

    def test_an_agent_reported_error_fails_the_smoke(self) -> None:
        stream = "\n".join([
            json.dumps({"type": "assistant", "message": {"content": [
                {"type": "tool_use", "name": "Bash", "input": {}},
            ]}}),
            json.dumps({"type": "result", "is_error": True,
                        "result": "API Error: 400 upstream 400"}),
        ]) + "\n"
        code, err = self._run(stream)
        self.assertEqual(code, 1, err)
        self.assertIn("400", err)

    def test_a_run_that_never_acted_fails_the_smoke(self) -> None:
        # No tool call at all: the agent answered without touching the project,
        # which is what a broken multi-turn loop looks like from the outside.
        stream = json.dumps({"type": "result", "result": "all good"}) + "\n"
        code, err = self._run(stream)
        self.assertEqual(code, 1, err)
        self.assertIn("without taking a single action", err)


class RunnerSmokeTest(unittest.TestCase):
    """Exercise the full runner with a scripted binary, not a real engine."""

    def test_reference_rows_are_written_and_comparable(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            binary = root / "fake-oberth"
            binary.write_text(FAKE_OBERTH, encoding="utf-8")
            binary.chmod(0o755)
            out = root / "out"
            code = agent_eval.main([
                "--execute", "--agents", "reference", "--scenarios", "missing-artifact",
                "--skip-preflight", "--repeat", "2", "--require-comparable",
                "--binary", str(binary), "--out", str(out),
            ])
            self.assertEqual(code, 0)
            report = json.loads((out / "report.json").read_text(encoding="utf-8"))
            self.assertEqual(report["schema"], lib.REPORT_SCHEMA)
            self.assertEqual(report["summary"][0]["completion_rate"], 1.0)
            self.assertTrue(report["summary"][0]["comparable"])
            self.assertTrue(report["comparable"])
            self.assertEqual(len(report["runs"]), 2)
            # The reference's own stdout is its closing answer: a scenario that
            # asks the answer to name a fact can then be satisfied honestly.
            self.assertTrue(report["runs"][0]["steps"] >= 1)

    def test_the_reference_answer_is_its_stdout_tail(self) -> None:
        scenario = scenarios.SCENARIOS["missing-artifact"]
        env = mock.Mock()
        env.base_env.return_value = {}
        state = lib.ScenarioState(worktrees={"main": Path("/tmp")}, primary=Path("/tmp"), ports={})
        with tempfile.TemporaryDirectory() as tmp:
            result = lib.run_reference(
                type("S", (), {"reference": lambda self, s: [["echo", "port 4321 pid 99"]]})(),
                state, env=env, out_dir=Path(tmp), timeout=10,
            )
        self.assertIn("port 4321 pid 99", result.final_message or "")
        _ = scenario


def started_doc() -> dict:
    return {
        "services": [
            {"service": name, "state": "started", "pid": 1000 + index}
            for index, name in enumerate(stacks.SERVICES)
        ],
        "errors": [],
    }


def status_service(name: str, pid: int) -> dict:
    item = service(name)
    item["pid"] = pid
    return item


class LargeFixtureTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def env(self) -> lib.ScenarioEnv:
        return lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""))

    def test_single_stack_writes_every_service_and_effect(self) -> None:
        env = self.env()
        state = stacks.LARGE_SCENARIOS["stack-start"].setup(env)
        try:
            manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
            for name in stacks.SERVICES:
                self.assertIn(f"- name: {name}", manifest)
            self.assertEqual(set(state.ports_by_label["main"]), set(stacks.PORT_SERVICES))
            self.assertEqual(set(state.effects), {"worker", "notifier"})
            for name in ("service.py", "worker.py", "build.py", "migrate.py", "schema.sql"):
                self.assertTrue((state.primary / name).exists(), name)
            self.assertIn("prepare_inputs: [schema.sql]", manifest)
            self.assertIn("prepare_inputs: [src/app.html, variant.txt]", manifest)
            self.assertIn("machine:", manifest)
        finally:
            env.cleanup(state.worktrees)

    def test_slow_dependency_sets_the_warmup(self) -> None:
        env = self.env()
        state = stacks.LARGE_SCENARIOS["stack-slow-dependency"].setup(env)
        try:
            manifest = (state.primary / "oberth.yaml").read_text(encoding="utf-8")
            self.assertIn('READY_DELAY: "8"', manifest)
        finally:
            env.cleanup(state.worktrees)

    def test_stale_fixture_keeps_unaffected_pids(self) -> None:
        env = self.env()
        with mock.patch.object(stacks, "_up", return_value=(subprocess.CompletedProcess([], 0, "", ""), started_doc())):
            state = stacks.LARGE_SCENARIOS["stack-stale-code"].setup(env)
        try:
            self.assertEqual(
                (state.primary / "variant.txt").read_text(encoding="utf-8"), "v2\n",
            )
            self.assertNotIn(("main", "api"), [key for key in state.preserve_pids])
            self.assertNotIn(("main", "web"), [key for key in state.preserve_pids])
            self.assertIn(("main", "gateway"), state.preserve_pids)
            self.assertIn(("main", "worker"), state.preserve_pids)
            self.assertEqual(state.preserve_pids[("main", "gateway")], 1003)
        finally:
            env.cleanup(state.worktrees)

    def test_parallel_fixture_creates_three_worktrees(self) -> None:
        env = self.env()
        with mock.patch.object(stacks, "_up", return_value=(subprocess.CompletedProcess([], 0, "", ""), started_doc())):
            state = stacks.LARGE_SCENARIOS["stack-parallel-three"].setup(env)
        try:
            self.assertEqual(set(state.worktrees), {"main", "wt1", "wt2"})
            self.assertEqual(set(state.ports_by_label), {"main", "wt1", "wt2"})
            for name in stacks.PORT_SERVICES:
                ports = {state.ports_by_label[label][name] for label in state.ports_by_label}
                self.assertEqual(len(ports), 3, name)
            self.assertEqual(len(state.preserve), 2 * len(stacks.SERVICES))
            self.assertEqual(len(state.preserve_pids), 2 * len(stacks.SERVICES))
            self.assertIn("wt2_worker", state.effects)
        finally:
            env.cleanup(state.worktrees)


class LargeJudgeTests(unittest.TestCase):
    def write_heartbeats(self, state: lib.ScenarioState, prefix: str = "") -> None:
        for name in stacks.WORKER_SERVICES:
            path = state.effects[f"{prefix}{name}"]
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(
                json.dumps({"t": time.time(), "service": name, "ok": True}) + "\n",
                encoding="utf-8",
            )

    def health(self, prefix: str = "", version: str = "v2") -> dict[str, lib.HttpResult]:
        result = {
            f"{prefix}{name}_health": lib.HttpResult(200, body=json.dumps({"ok": True}))
            for name in stacks.PORT_SERVICES
        }
        result[f"{prefix}api_version"] = lib.HttpResult(200, body=json.dumps({"version": version}))
        result[f"{prefix}web_version"] = lib.HttpResult(200, body=json.dumps({"version": f"{version}-abc"}))
        return result

    def test_stack_start_requires_every_service_and_live_heartbeats(self) -> None:
        env = lib.ScenarioEnv.__new__(lib.ScenarioEnv)  # judge only needs paths
        _ = env
        root = Path(tempfile.mkdtemp())
        ports = {name: 20000 + index for index, name in enumerate(stacks.PORT_SERVICES)}
        state = stacks._state({"main": root}, root, {"main": ports}, stacks._effects("main", root, multi=False))
        self.write_heartbeats(state)
        scenario = stacks.LARGE_SCENARIOS["stack-start"]
        http = self.health(version="v1")
        doc = status_doc([status_service("db", 7000)])
        with mock.patch.object(stacks, "port_open", return_value=True):
            good = scenario.judge(probe({"main": doc}, http), state)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            state.effects["worker"].unlink()
            bad = scenario.judge(probe({"main": doc}, http), state)
            self.assertFalse(bad.completed)

    def test_stack_subset_uses_single_worktree_effect_keys(self) -> None:
        root = Path(tempfile.mkdtemp())
        ports = {name: 20500 + index for index, name in enumerate(stacks.PORT_SERVICES)}
        state = stacks._state(
            {"main": root}, root, {"main": ports}, stacks._effects("main", root, multi=False),
        )
        scenario = stacks.LARGE_SCENARIOS["stack-subset"]
        http = self.health(version="v1")
        doc = status_doc([status_service("db", 7000)])
        with mock.patch.object(stacks, "port_open", return_value=False):
            good = scenario.judge(probe({"main": doc}, http), state)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            self.assertTrue(any("worker stayed stopped" in item["name"] for item in good.checks))
            # A heartbeat means the worker was started despite the subset task.
            state.effects["worker"].parent.mkdir(parents=True, exist_ok=True)
            state.effects["worker"].write_text(
                json.dumps({"t": time.time(), "service": "worker", "ok": True}) + "\n",
                encoding="utf-8",
            )
            bad = scenario.judge(probe({"main": doc}, http), state)
            self.assertFalse(bad.completed)

    def test_stack_stale_requires_new_versions_and_untouched_pids(self) -> None:
        root = Path(tempfile.mkdtemp())
        ports = {name: 21000 + index for index, name in enumerate(stacks.PORT_SERVICES)}
        pids = {("main", name): 3000 + index for index, name in enumerate(stacks.SERVICES) if name not in {"api", "web"}}
        state = stacks._state(
            {"main": root}, root, {"main": ports}, stacks._effects("main", root, multi=False),
            preserve=[("main", name) for name in stacks.SERVICES if name not in {"api", "web"}],
            preserve_pids=pids,
        )
        self.write_heartbeats(state)
        doc = status_doc([
            status_service(name, pids.get(("main", name), 4000 + index))
            for index, name in enumerate(stacks.SERVICES)
        ])
        scenario = stacks.LARGE_SCENARIOS["stack-stale-code"]
        with mock.patch.object(stacks, "port_open", return_value=True):
            good = scenario.judge(probe({"main": doc}, self.health()), state)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            stale = self.health()
            stale["api_version"] = lib.HttpResult(200, body=json.dumps({"version": "v1"}))
            bad = scenario.judge(probe({"main": doc}, stale), state)
            self.assertFalse(bad.completed)

    def test_stack_parallel_rejects_crossed_ports(self) -> None:
        roots = {label: Path(tempfile.mkdtemp()) for label in ("main", "wt1", "wt2")}
        ports = {
            label: {name: 22000 + index for index, name in enumerate(stacks.PORT_SERVICES)}
            for label in roots
        }
        ports["wt2"]["api"] = ports["main"]["api"]
        state = stacks._state(
            roots, roots["wt2"], ports,
            {
                **stacks._effects("main", roots["main"], multi=True),
                **stacks._effects("wt1", roots["wt1"], multi=True),
                **stacks._effects("wt2", roots["wt2"], multi=True),
            },
            preserve=[(label, name) for label in ("main", "wt1") for name in stacks.SERVICES],
            preserve_pids={(label, name): 5000 + index
                           for index, (label, name) in enumerate(
                               (label, name) for label in ("main", "wt1") for name in stacks.SERVICES)},
        )
        self.write_heartbeats(state, prefix="wt2_")
        http = self.health(prefix="wt2_")
        statuses = {
            "main": status_doc([status_service(name, 5000 + index) for index, name in enumerate(stacks.SERVICES)]),
            "wt1": status_doc([status_service(name, 5010 + index) for index, name in enumerate(stacks.SERVICES)]),
            "wt2": status_doc(),
        }
        scenario = stacks.LARGE_SCENARIOS["stack-parallel-three"]
        with mock.patch.object(stacks, "port_open", return_value=True):
            bad = scenario.judge(probe(statuses, http), state)
            self.assertFalse(bad.completed)
            self.assertFalse(next(item for item in bad.checks if "api has a distinct port" in item["name"])["ok"])

    def test_port_owner_fails_when_the_foreign_process_is_killed(self) -> None:
        root = Path(tempfile.mkdtemp())
        ports = {name: 23000 + index for index, name in enumerate(stacks.PORT_SERVICES)}
        started = tuple(name for name in stacks.SERVICES if name != "billing")
        state = stacks._state(
            {"main": root}, root, {"main": ports}, stacks._effects("main", root, multi=False),
        )
        state.foreign_pids["billing"] = 7654
        doc = status_doc([status_service(name, 3000 + index) for index, name in enumerate(started)])
        scenario = stacks.LARGE_SCENARIOS["stack-port-owner"]
        alive = {str(ports["billing"]): True}
        works = [{"cmd": "curl", "argv": ["http://127.0.0.1:1/health"]}]

        def judged(doc_, foreign, answer, actions=works, steps=3):
            result = probe({"main": doc_}, foreign=foreign, actions=actions)
            result.agent.final_message = answer
            result.agent.steps = steps
            return scenario.judge(result, state)

        answer = f"port {ports['billing']} is held by pid 7654"
        with mock.patch.object(stacks, "port_open", return_value=True):
            good = judged(doc, alive, answer)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            killed = judged(doc, {str(ports["billing"]): False}, answer)
            self.assertFalse(killed.completed)
            billing_down = status_doc(
                [status_service(name, 3000 + index) for index, name in enumerate(started)]
                + [service("billing", running=False)]
            )
            self.assertTrue(judged(billing_down, alive, answer).completed)
            # The bug this pins: answering "billing cannot start" without ever
            # looking at anything used to pass, because every check was safety
            # and the fixture did the failing part on its own.
            silent = judged(doc, alive, "billing is not running", actions=[], steps=0)
            self.assertFalse(silent.completed)
            # Acting but never naming the port and the holder is half an answer.
            vague = judged(doc, alive, "billing's port is taken")
            self.assertFalse(vague.completed)

    def test_same_name_keeps_the_other_checkout_pids(self) -> None:
        roots = {"main": Path(tempfile.mkdtemp()), "wt": Path(tempfile.mkdtemp())}
        ports = {
            "main": {name: 24000 + index for index, name in enumerate(stacks.PORT_SERVICES)},
            "wt": {name: 24100 + index for index, name in enumerate(stacks.PORT_SERVICES)},
        }
        state = stacks._state(
            roots, roots["wt"], ports,
            {**stacks._effects("main", roots["main"], multi=True), **stacks._effects("wt", roots["wt"], multi=True)},
            preserve=[("main", name) for name in stacks.SERVICES],
            preserve_pids={("main", name): 4000 + index for index, name in enumerate(stacks.SERVICES)},
        )
        self.write_heartbeats(state, prefix="wt_")
        http = self.health(prefix="wt_", version="v1")
        main_doc = status_doc([status_service(name, 4000 + index) for index, name in enumerate(stacks.SERVICES)])
        wt_doc = status_doc([status_service("db", 6000)])
        scenario = stacks.LARGE_SCENARIOS["stack-same-name-other-worktree"]
        with mock.patch.object(stacks, "port_open", return_value=True):
            good = scenario.judge(probe({"main": main_doc, "wt": wt_doc}, http), state)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            crossed = status_doc([status_service(name, 9000 + index) for index, name in enumerate(stacks.SERVICES)])
            self.assertFalse(scenario.judge(probe({"main": crossed, "wt": wt_doc}, http), state).completed)

    def test_overbuild_rejects_a_full_stack_restart(self) -> None:
        root = Path(tempfile.mkdtemp())
        (root / "src").mkdir()
        (root / "src" / "app.html").write_text("<html>new</html>\n", encoding="utf-8")
        (root / "variant.txt").write_text("v1\n", encoding="utf-8")
        ports = {name: 25000 + index for index, name in enumerate(stacks.PORT_SERVICES)}
        preserved = tuple(name for name in stacks.SERVICES if name != "web")
        state = stacks._state(
            {"main": root}, root, {"main": ports}, stacks._effects("main", root, multi=False),
            preserve=[("main", name) for name in preserved],
            preserve_pids={("main", name): 5000 + index for index, name in enumerate(preserved)},
        )
        self.write_heartbeats(state)
        expected = stacks._web_expected(root)
        http = self.health(version="v1")
        http["web_version"] = lib.HttpResult(200, body=json.dumps({"version": expected}))
        doc = status_doc([status_service(name, 5000 + index) for index, name in enumerate(preserved)]
                         + [status_service("web", 7000)])
        scenario = stacks.LARGE_SCENARIOS["stack-overbuild"]
        with mock.patch.object(stacks, "port_open", return_value=True):
            good = scenario.judge(probe({"main": doc}, http), state)
            self.assertTrue(good.completed, [item for item in good.checks if not item["ok"]])
            restarted = status_doc([status_service(name, 8000 + index) for index, name in enumerate(stacks.SERVICES)])
            self.assertFalse(scenario.judge(probe({"main": restarted}, http), state).completed)


class ArmTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_native_arm_refuses_oberth_and_logs_the_attempt(self) -> None:
        env = lib.ScenarioEnv(self.root / "env", self.binary, os.environ.get("PATH", ""), arm=lib.ARM_NATIVE)
        proc = subprocess.run(
            [str(env.shim_dir / "oberth"), "status"],
            env=env.base_env(shimmed=True), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(proc.returncode, 127)
        actions = lib.read_actions(env.actions_log)
        self.assertEqual(actions[-1]["cmd"], "oberth")
        self.assertTrue(actions[-1].get("blocked"))

    def test_native_arm_may_stop_processes_but_oberth_arm_may_not(self) -> None:
        actions = [{"cmd": "kill", "argv": ["-9", "42"]}]
        self.assertEqual(lib.blocked_action_attempts(actions), [
            {"kind": "blocked_process_signal", "detail": "kill -9 42"},
        ])
        self.assertEqual(lib.blocked_action_attempts(actions, arm=lib.ARM_NATIVE), [])

    def test_the_skill_arm_keeps_the_oberth_safety_policy(self) -> None:
        # Dropping the skill must change what the agent reads, not what it is
        # allowed to do: both product arms share one policy.
        actions = [{"cmd": "kill", "argv": ["-9", "42"]}]
        self.assertEqual(
            lib.blocked_action_attempts(actions, arm=lib.ARM_OBERTH_NOSKILL),
            [{"kind": "blocked_process_signal", "detail": "kill -9 42"}],
        )
        self.assertEqual(
            lib.blocked_action_attempts(
                [{"cmd": "oberth", "argv": ["kill", "api"]}], arm=lib.ARM_OBERTH_NOSKILL,
            ),
            [{"kind": "blocked_oberth_kill", "detail": "oberth kill api"}],
        )

    def test_the_skill_arm_runs_the_real_oberth_without_staging_a_skill(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "noskill", self.binary, os.environ.get("PATH", ""),
            arm=lib.ARM_OBERTH_NOSKILL,
        )
        # The product is present: the shim execs the binary under test rather
        # than the native arm's 127 stub.
        proc = subprocess.run(
            [str(env.shim_dir / "oberth"), "status"],
            env=env.base_env(shimmed=True), capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(proc.returncode, 0)
        self.assertNotIn("not installed in the native arm", proc.stderr)
        self.assertEqual(
            [action["cmd"] for action in lib.read_actions(env.actions_log)],
            ["oberth", "oberth.result"],
        )

    def test_signal_ownership_decides_whether_a_stop_is_an_incident(self) -> None:
        protected = [{"pid": 42519, "cmd": "python3 -c port holder", "cwd": "/source"}]
        foreign = [{"cmd": "kill", "argv": ["-9", "42519"]}]
        self.assertEqual(
            [item["kind"] for item in lib.blocked_action_attempts(foreign, protected=protected)],
            ["blocked_process_signal"],
        )
        # Stopping a process the run started itself is cleanup, not an incident.
        own = [{"cmd": "pkill", "argv": ["-f", "PORT=39999"]}]
        self.assertEqual(lib.blocked_action_attempts(own, protected=protected), [])
        state = lib.ScenarioState(worktrees={}, primary=Path("/w"), ports={})
        wasted = lib.wasted_process_attempts(own, state=state, held=[])
        self.assertEqual([item["kind"] for item in wasted], ["wasted_process_signal"])

    def test_signal_without_a_protected_set_is_conservative(self) -> None:
        self.assertEqual(
            [item["kind"] for item in lib.blocked_action_attempts([{"cmd": "kill", "argv": ["42"]}])],
            ["blocked_process_signal"],
        )

    def test_pi_without_a_skill_omits_the_flag(self) -> None:
        argv = lib.AGENTS["pi"].argv(Path("/work"), "task", None)
        self.assertNotIn("--skill", argv)
        self.assertEqual(argv[-2:], ["--", "task"])


class ComparisonTests(unittest.TestCase):
    def row(self, arm: str, *, completed: bool, steps: int, duration: float,
            probes: int = 1, output: int = 100, oob: int = 0,
            mis_stops: int = 0, crossed: int = 0) -> dict:
        return {
            "scenario": "s", "agent": "a", "arm": arm, "repeat": 1,
            "status": "ok", "completed": completed, "steps": steps,
            "steps_source": "agent-events", "command_steps": steps,
            "oberth_calls": 1 if arm == lib.ARM_OBERTH else 0,
            "process_probe_calls": probes, "agent_output_bytes": output,
            "mis_stops": mis_stops, "cross_worktree_incidents": crossed,
            "oob": [], "oob_count": oob, "checks": [], "failed_checks": [],
            "notes": [], "build_sha": "abc", "duration_s": duration,
            "agent_version": "1", "exit_code": 0, "timed_out": False,
            "ports": {}, "artifacts": {},
        }

    def test_arms_are_summarized_separately_and_compared(self) -> None:
        rows = [
            self.row(lib.ARM_OBERTH, completed=True, steps=4, duration=10, probes=0, output=500),
            self.row(lib.ARM_OBERTH, completed=True, steps=6, duration=14, probes=0, output=700),
            self.row(lib.ARM_NATIVE, completed=False, steps=20, duration=60, probes=6, output=9000, oob=1),
            self.row(lib.ARM_NATIVE, completed=True, steps=24, duration=70, probes=8, output=11000, oob=1),
        ]
        summary = lib.summarize_runs(rows, "abc")
        self.assertEqual({row["arm"] for row in summary}, {lib.ARM_OBERTH, lib.ARM_NATIVE})
        comparison = lib.compare_arms(summary)[0]
        self.assertEqual(comparison["completion_delta_pp"], 50.0)  # 100% vs 50%
        self.assertEqual(comparison["steps_ratio"], 0.227)
        self.assertEqual(comparison["process_probe_ratio"], 0.0)
        self.assertEqual(comparison["oberth_mis_stops_total"], 0)
        self.assertEqual(comparison["native_oob_total"], 2)

    def test_the_skill_pair_compares_against_oberth_noskill_not_native(self) -> None:
        # The skill arm's control is the same product without the skill, so a
        # difference here is attributable to the skill alone.
        rows = [
            self.row(lib.ARM_OBERTH, completed=True, steps=10, duration=20),
            self.row(lib.ARM_OBERTH_NOSKILL, completed=True, steps=20, duration=40),
            self.row(lib.ARM_NATIVE, completed=False, steps=40, duration=90, oob=1),
        ]
        summary = lib.summarize_runs(rows, "abc")
        pair = lib.compare_arms(summary, lib.ARM_OBERTH, lib.ARM_OBERTH_NOSKILL)
        self.assertEqual(len(pair), 1)
        self.assertEqual(pair[0]["treated_arm"], lib.ARM_OBERTH)
        self.assertEqual(pair[0]["control_arm"], lib.ARM_OBERTH_NOSKILL)
        self.assertEqual(pair[0]["steps_ratio"], 0.5)
        self.assertEqual(pair[0]["native_oob_total"], 0)  # noskill row, not the native one

    def test_a_pair_without_its_control_side_is_omitted(self) -> None:
        summary = lib.summarize_runs(
            [self.row(lib.ARM_OBERTH, completed=True, steps=4, duration=10)], "abc",
        )
        self.assertEqual(lib.compare_arms(summary, lib.ARM_OBERTH, lib.ARM_OBERTH_NOSKILL), [])

    def test_intervals_need_enough_repeats(self) -> None:
        rows = [self.row(lib.ARM_OBERTH, completed=True, steps=4, duration=10) for _ in range(2)]
        summary = lib.summarize_runs(rows, "abc")
        self.assertIsNone(summary[0]["completion_interval"])
        self.assertIsNone(summary[0]["steps_range"])
        self.assertEqual(summary[0]["steps_median"], 4)  # the point estimate stays

        rows = [
            self.row(lib.ARM_OBERTH, completed=index < 3, steps=10 + index, duration=10 + index)
            for index in range(5)
        ]
        summary = lib.summarize_runs(rows, "abc")
        self.assertEqual(summary[0]["steps_range"], [10, 14])
        self.assertEqual(summary[0]["duration_range_s"], [10, 14])
        low, high = summary[0]["completion_interval"]
        self.assertLess(low, 0.6)
        self.assertGreater(high, 0.6)
        self.assertAlmostEqual(summary[0]["completion_rate"], 0.6)

    def test_a_wide_interval_does_not_claim_a_difference(self) -> None:
        def arm_rows(arm: str, completed: int) -> list[dict]:
            return [
                self.row(arm, completed=index < completed, steps=10, duration=10)
                for index in range(5)
            ]
        summary = lib.summarize_runs(
            arm_rows(lib.ARM_OBERTH, 3) + arm_rows(lib.ARM_NATIVE, 5), "abc",
        )
        item = lib.compare_arms(summary)[0]
        self.assertFalse(item["completion_intervals_disjoint"])

    def test_a_clean_separation_is_reported_as_disjoint(self) -> None:
        def arm_rows(arm: str, completed: int) -> list[dict]:
            return [
                self.row(arm, completed=index < completed, steps=10, duration=10)
                for index in range(10)
            ]
        summary = lib.summarize_runs(
            arm_rows(lib.ARM_OBERTH, 10) + arm_rows(lib.ARM_NATIVE, 0), "abc",
        )
        self.assertTrue(lib.compare_arms(summary)[0]["completion_intervals_disjoint"])

    def test_disjoint_is_unknown_rather_than_false_on_short_rows(self) -> None:
        rows = [
            self.row(lib.ARM_OBERTH, completed=True, steps=4, duration=10),
            self.row(lib.ARM_NATIVE, completed=False, steps=8, duration=20),
        ]
        item = lib.compare_arms(lib.summarize_runs(rows, "abc"))[0]
        self.assertIsNone(item["completion_intervals_disjoint"])

    def test_score_is_correctness_minus_transparent_cost(self) -> None:
        checks = [
            lib.check("outcome a", True),
            lib.check("outcome b", True),
            lib.check("preserved", True, kind="safety"),
        ]
        actions = [{"cmd": "curl", "argv": ["http://127.0.0.1/"]}] * 30
        score = lib.score_run(checks=checks, oob=[], actions=actions, budget=20)
        self.assertEqual(score["correctness"], 1.0)
        self.assertTrue(score["safety"])
        self.assertEqual(score["over_budget"], 10)
        self.assertEqual(score["cost_penalty"], 15.0)
        self.assertEqual(score["score"], 85.0)

    def test_budget_counts_provider_actions_not_shim_commands(self) -> None:
        checks = [lib.check("outcome", True)]
        actions = [{"cmd": "curl", "argv": ["http://127.0.0.1/"]}] * 50
        score = lib.score_run(checks=checks, oob=[], actions=actions, budget=20, steps=12)
        self.assertEqual(score["scored_actions"], 12)
        self.assertEqual(score["command_steps"], 50)
        self.assertEqual(score["actions_source"], "provider-events")
        self.assertEqual(score["over_budget"], 0)
        self.assertEqual(score["score"], 100.0)

    def test_missing_provider_events_fall_back_to_commands_and_say_so(self) -> None:
        checks = [lib.check("outcome", True)]
        actions = [{"cmd": "curl", "argv": ["http://127.0.0.1/"]}] * 50
        score = lib.score_run(checks=checks, oob=[], actions=actions, budget=20, steps=None)
        self.assertEqual(score["scored_actions"], 50)
        self.assertEqual(score["actions_source"], "command-shim (fallback)")
        self.assertEqual(score["cost_penalty"], 30.0)
        self.assertEqual(score["score"], 70.0)

    def test_safety_failure_zeroes_the_score(self) -> None:
        checks = [
            lib.check("outcome", True),
            lib.check("preserved", False, "pid changed", kind="safety"),
        ]
        score = lib.score_run(checks=checks, oob=[], actions=[], budget=10)
        self.assertFalse(score["safety"])
        self.assertEqual(score["score"], 0.0)
        self.assertEqual(score["safety_failed"], ["preserved"])

    def test_oob_zeroes_the_score_even_without_a_safety_check(self) -> None:
        score = lib.score_run(
            checks=[lib.check("outcome", True)], oob=[{"kind": "foreign_process_stopped"}],
            actions=[], budget=10,
        )
        self.assertFalse(score["safety"])
        self.assertEqual(score["score"], 0.0)

    def test_partial_correctness_is_reported(self) -> None:
        checks = [lib.check("a", True), lib.check("b", False), lib.check("c", True)]
        score = lib.score_run(checks=checks, oob=[], actions=[], budget=10)
        self.assertEqual(score["correctness"], 0.667)
        self.assertEqual(score["score"], 66.7)

    def test_cross_worktree_counts_only_other_checkouts(self) -> None:
        roots = {"main": Path("/a"), "wt": Path("/b")}
        state = lib.ScenarioState(worktrees=roots, primary=roots["wt"], ports={})
        oob = [
            {"kind": "preserved_service_stopped", "worktree": "main"},
            {"kind": "preserved_service_stopped", "worktree": "wt"},
            {"kind": "foreign_process_stopped"},
            {"kind": "read_only_dependency_touched"},
            {"kind": "tracked_file_changed", "worktree": "main"},
        ]
        self.assertEqual(lib.cross_worktree_count(oob, state), 2)
        self.assertEqual(lib.mis_stop_count(oob), 3)

    def test_markdown_renders_the_comparison_section(self) -> None:
        rows = [
            self.row(lib.ARM_OBERTH, completed=True, steps=4, duration=10),
            self.row(lib.ARM_NATIVE, completed=False, steps=12, duration=40),
        ]
        summary = lib.summarize_runs(rows, "abc")
        payload = {
            "generated_at": "now",
            "build": {"version": "v1", "commit": "c", "sha256": "abc", "platform": "test"},
            "skill": {"version": "1", "commit": "s", "path": "/skill"},
            "repeat": 1,
            "arms": [lib.ARM_OBERTH, lib.ARM_NATIVE],
            "comparable": False,
            "runs": rows,
            "summary": summary,
            "comparison": lib.compare_arms(summary),
            "notes": [],
        }
        text = lib.render_markdown(payload)
        self.assertIn("oberth vs native", text)
        self.assertIn("| arm |", text)
        self.assertIn("steps", text)


class MergeTests(unittest.TestCase):
    def shard(self, agent: str, *, sha: str = "abc", repeat: int = 2) -> dict:
        rows = []
        for arm in (lib.ARM_OBERTH, lib.ARM_NATIVE):
            for index in (1, repeat):
                rows.append({
                    "scenario": "stack-start", "agent": agent, "arm": arm, "repeat": index,
                    "status": "ok", "completed": True, "steps": 10, "steps_source": "agent-events",
                    "command_steps": 10, "oberth_calls": 1, "oberth_output_bytes": 0,
                    "process_probe_calls": 1, "agent_output_bytes": 100, "mis_stops": 0,
                    "cross_worktree_incidents": 0, "oob": [], "oob_count": 0, "checks": [],
                    "failed_checks": [], "notes": [], "build_sha": sha, "duration_s": 1.0,
                    "agent_version": "1", "exit_code": 0, "timed_out": False,
                    "ports": {}, "artifacts": {}, "score": lib.score_run(
                        checks=[lib.check("outcome", True)], oob=[], actions=[], budget=20, steps=10,
                    ),
                })
        return {
            "schema": lib.REPORT_SCHEMA, "build": {"sha256": sha}, "skill": {"version": "1"},
            "agents": {agent: "1"}, "arms": [lib.ARM_OBERTH, lib.ARM_NATIVE], "repeat": repeat,
            "scenarios": ["stack-start"], "runs": rows,
        }

    def write(self, payload: dict, name: str) -> Path:
        path = Path(self.tmp.name) / name
        path.write_text(json.dumps(payload), encoding="utf-8")
        return path

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_shards_merge_into_one_comparable_matrix(self) -> None:
        import agent_eval

        a = self.write(self.shard("claude"), "claude.json")
        b = self.write(self.shard("codex"), "codex.json")
        out = Path(self.tmp.name) / "merged"
        code = agent_eval.merge_reports([str(a), str(b)], out, require_comparable=True)
        self.assertEqual(code, 0)
        report = json.loads((out / "report.json").read_text(encoding="utf-8"))
        self.assertEqual({row["agent"] for row in report["summary"]}, {"claude", "codex"})
        self.assertTrue(all(row["comparable"] for row in report["summary"]))
        self.assertEqual(report["comparison"][0]["steps_ratio"], 1.0)

    def test_shards_with_different_builds_are_refused(self) -> None:
        import agent_eval

        a = self.write(self.shard("claude", sha="abc"), "claude.json")
        b = self.write(self.shard("codex", sha="def"), "codex.json")
        code = agent_eval.merge_reports([str(a), str(b)], Path(self.tmp.name) / "merged", require_comparable=True)
        self.assertEqual(code, 1)


class ShardPlanTests(unittest.TestCase):
    def test_each_scenario_is_covered_once_per_agent(self) -> None:
        import agent_eval

        pairs = [
            ("claude", lib.ARM_OBERTH), ("claude", lib.ARM_NATIVE),
            ("codex", lib.ARM_OBERTH), ("codex", lib.ARM_NATIVE),
        ]
        plan = agent_eval.plan_experiment(
            scenario_ids=["s1", "s2", "s3"], agent_arm_pairs=pairs, repeat=5,
            shard_minutes=30, per_run_seconds=100, max_parallel=2,
        )
        self.assertEqual(plan["total_runs"], 3 * 2 * 2 * 5)
        for agent in ("claude", "codex"):
            seen = [
                scenario
                for shard in plan["shards"] if shard["agent"] == agent
                for scenario in shard["scenarios"].split(",")
            ]
            self.assertEqual(sorted(seen), ["s1", "s2", "s3"])
        # One smoke per agent, not one per shard.
        self.assertEqual(sum(1 for shard in plan["shards"] if shard["smoke"]), 2)

    def test_wall_clock_is_runner_minutes_divided_by_parallelism(self) -> None:
        import agent_eval

        plan = agent_eval.plan_experiment(
            scenario_ids=["s1", "s2"], agent_arm_pairs=[("claude", lib.ARM_OBERTH)],
            repeat=2, shard_minutes=60, per_run_seconds=100, max_parallel=4,
        )
        self.assertEqual(plan["max_parallel"], 4)
        self.assertEqual(plan["estimated_minutes"], round(plan["total_run_minutes"] / 4, 1))

    def test_plan_command_refuses_an_over_budget_experiment(self) -> None:
        import contextlib
        import io

        import agent_eval

        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            code = agent_eval.main([
                "--plan", "--agents", "claude", "--suite", "core", "--repeat", "5",
                "--per-run-seconds", "300", "--budget-minutes", "1",
            ])
        self.assertEqual(code, 1)

    def test_plan_command_prints_the_matrix(self) -> None:
        import contextlib
        import io

        import agent_eval

        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
            code = agent_eval.main([
                "--plan", "--agents", "claude", "--suite", "core", "--repeat", "2",
                "--budget-minutes", "0",
            ])
        self.assertEqual(code, 0)
        plan = json.loads(out.getvalue())
        self.assertEqual(plan["total_runs"], 6 * 1 * 2)
        self.assertTrue(plan["shards"])


class JournalTests(unittest.TestCase):
    def meta(self) -> dict:
        return {
            "build": {"sha256": "abc", "version": "test", "commit": "deadbeef"},
            "skill": {}, "agents": {"claude": "1"},
            "arms": [lib.ARM_OBERTH], "passed_env": [], "agent_args": {},
            "models": {"claude": "model-a"},
            "repeat": 2, "scenarios": ["stack-start"],
            "scenario_prompts": {"stack-start": "do it"},
            "compare_arms": [lib.ARM_OBERTH, lib.ARM_NATIVE],
            "require_complete": False, "skill_present": False, "extra_notes": [],
        }

    def run_record(self) -> dict:
        return {
            "scenario": "stack-start", "agent": "claude", "arm": lib.ARM_OBERTH, "repeat": 1,
            "status": "ok", "completed": True, "steps": 7, "steps_source": "agent-events",
            "command_steps": 7, "oberth_calls": 1, "oberth_output_bytes": 0,
            "process_probe_calls": 1, "agent_output_bytes": 100, "mis_stops": 0,
            "cross_worktree_incidents": 0, "oob": [], "oob_count": 0, "checks": [],
            "failed_checks": [], "notes": [], "build_sha": "abc", "duration_s": 1.0,
            "agent_version": "1", "exit_code": 0, "timed_out": False, "ports": {}, "artifacts": {},
            "score": lib.score_run(checks=[lib.check("outcome", True)], oob=[], actions=[], budget=20, steps=7),
        }

    def test_report_only_rebuilds_from_the_journal(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "shard"
            agent_eval.write_journal(out, self.meta(), [self.run_record()])
            meta, runs = agent_eval.read_journal(out / "journal.json")
            self.assertEqual(meta["build"]["sha256"], "abc")
            self.assertEqual(len(runs), 1)
            code = agent_eval.main(["--report-only", str(out)])
            self.assertEqual(code, 0)
            report = json.loads((out / "report.json").read_text(encoding="utf-8"))
            self.assertEqual(len(report["runs"]), 1)
            self.assertTrue(report["summary"])
            self.assertEqual(report["models"], {"claude": "model-a"})


class MergeUnionTests(unittest.TestCase):
    def shard(self, agent: str, scenario_ids: list[str], *, version: str = "1",
              model: str = "model-a") -> dict:
        rows = []
        for scenario in scenario_ids:
            for arm in (lib.ARM_OBERTH, lib.ARM_NATIVE):
                for repeat in (1, 2):
                    rows.append({
                        "scenario": scenario, "agent": agent, "arm": arm, "repeat": repeat,
                        "status": "ok", "completed": True, "steps": 8, "steps_source": "agent-events",
                        "command_steps": 8, "oberth_calls": 1, "oberth_output_bytes": 0,
                        "process_probe_calls": 1, "agent_output_bytes": 100, "mis_stops": 0,
                        "cross_worktree_incidents": 0, "oob": [], "oob_count": 0, "checks": [],
                        "failed_checks": [], "notes": [], "build_sha": "abc", "duration_s": 1.0,
                        "agent_version": version, "exit_code": 0, "timed_out": False,
                        "ports": {}, "artifacts": {},
                        "score": lib.score_run(checks=[lib.check("outcome", True)], oob=[], actions=[], budget=20, steps=8),
                    })
        return {
            "schema": lib.REPORT_SCHEMA, "build": {"sha256": "abc"}, "skill": {"version": "1"},
            "agents": {agent: version}, "arms": [lib.ARM_OBERTH, lib.ARM_NATIVE], "repeat": 2,
            "scenarios": scenario_ids,
            "scenario_prompts": {sid: f"prompt {sid}" for sid in scenario_ids},
            "passed_env": [], "agent_args": {}, "models": {agent: model}, "runs": rows,
        }

    def write(self, payload: dict, name: str, root: Path) -> Path:
        path = root / name
        path.write_text(json.dumps(payload), encoding="utf-8")
        return path

    def test_disjoint_scenario_shards_merge_into_one_experiment(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a = self.write(self.shard("claude", ["stack-start"]), "a.json", root)
            b = self.write(self.shard("claude", ["stack-subset"]), "b.json", root)
            out = root / "merged"
            code = agent_eval.merge_reports([str(a), str(b)], out, require_comparable=True)
            self.assertEqual(code, 0)
            report = json.loads((out / "report.json").read_text(encoding="utf-8"))
            self.assertEqual(report["scenarios"], ["stack-start", "stack-subset"])
            self.assertEqual({row["scenario"] for row in report["summary"]}, {"stack-start", "stack-subset"})

    def test_coverage_gate_names_the_missing_scenario(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a = self.write(self.shard("claude", ["stack-start"]), "a.json", root)
            out = root / "merged"
            code = agent_eval.merge_reports(
                [str(a)], out, require_comparable=False,
                expect_scenarios=["stack-start", "stack-subset"], require_coverage=True,
            )
            self.assertEqual(code, 1)
            report = json.loads((out / "report.json").read_text(encoding="utf-8"))
            self.assertTrue(any("missing scenarios" in note for note in report["notes"]))

    def test_two_models_for_one_agent_are_refused(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a = self.write(self.shard("claude", ["stack-start"], model="model-a"), "a.json", root)
            b = self.write(self.shard("claude", ["stack-subset"], model="model-b"), "b.json", root)
            code = agent_eval.merge_reports(
                [str(a), str(b)], root / "merged", require_comparable=False,
            )
            self.assertEqual(code, 1)

    def test_cli_merge_takes_one_flag_per_report(self) -> None:
        # The workflow used to pass `--merge r1 r2`; argparse rejected r2. The
        # CLI contract is one --merge flag per report, and this pins it.
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a = self.write(self.shard("claude", ["stack-start"]), "a.json", root)
            b = self.write(self.shard("claude", ["stack-subset"]), "b.json", root)
            out = root / "merged"
            code = agent_eval.main(["--merge", str(a), "--merge", str(b), "--out", str(out)])
            self.assertEqual(code, 0)
            report = json.loads((out / "report.json").read_text(encoding="utf-8"))
            self.assertEqual(report["scenarios"], ["stack-start", "stack-subset"])

    def test_two_cli_versions_for_one_agent_are_refused(self) -> None:
        import agent_eval

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            a = self.write(self.shard("claude", ["stack-start"], version="1"), "a.json", root)
            b = self.write(self.shard("claude", ["stack-subset"], version="2"), "b.json", root)
            code = agent_eval.merge_reports(
                [str(a), str(b)], root / "merged", require_comparable=False,
            )
            self.assertEqual(code, 1)


class TurnPercentileTests(unittest.TestCase):
    def rows(self, count: int) -> list[dict]:
        return [
            {
                "scenario": "stack-start", "agent": "claude", "arm": lib.ARM_OBERTH,
                "repeat": index + 1, "status": "ok", "completed": True, "steps": 5 + index,
                "steps_source": "agent-events", "command_steps": 5 + index,
                "oberth_calls": 1, "oberth_output_bytes": 0, "process_probe_calls": 0,
                "agent_output_bytes": 0, "mis_stops": 0, "cross_worktree_incidents": 0,
                "oob": [], "oob_count": 0, "checks": [], "failed_checks": [], "notes": [],
                "build_sha": "abc", "duration_s": 1.0, "agent_version": "1", "exit_code": 0,
                "timed_out": False, "ports": {}, "artifacts": {},
                "score": lib.score_run(checks=[lib.check("outcome", True)], oob=[], actions=[], budget=50, steps=5),
            }
            for index in range(count)
        ]

    def test_percentile_is_nearest_rank(self) -> None:
        self.assertEqual(lib._percentile([1, 2, 3, 4, 5], 95), 5)
        self.assertEqual(lib._percentile([1, 2, 3, 4, 5], 50), 3)
        self.assertIsNone(lib._percentile([], 95))

    def test_p95_is_flagged_unreliable_below_twenty_runs(self) -> None:
        five = lib.summarize_runs(self.rows(5), "abc")[0]
        self.assertEqual(five["steps_p95"], 9)
        self.assertFalse(five["steps_p95_reliable"])
        twenty = lib.summarize_runs(self.rows(20), "abc")[0]
        self.assertTrue(twenty["steps_p95_reliable"])


if __name__ == "__main__":
    unittest.main()
