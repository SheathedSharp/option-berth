"""Unit tests for the website's measured-results snapshot. No network, no run."""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

import oberth_eval.export_site as export  # noqa: E402


def run(scenario: str, arm: str, repeat: int, steps: int, *,
        completed: bool = True, duration: float = 10.0, oob: int = 0) -> dict:
    return {
        "scenario": scenario, "agent": "codex", "arm": arm, "repeat": repeat,
        "steps": steps, "completed": completed, "duration_s": duration,
        "oob_count": oob, "status": "ok" if completed else "not_completed",
    }


def report() -> dict:
    return {
        "schema": export.REPORT_SCHEMA,
        "generated_at": "2026-11-04T08:34:50Z",
        "agents": {"codex": "codex-cli 0.172.0"},
        # The workflow records every provider's model; the snapshot uses the
        # one agent that actually ran.
        "models": {"codex": "gpt-6-luna", "claude": "qwen-3.8-flash"},
        "arms": ["oberth", "native"],
        "repeat": 2,
        "runs": [
            run("s1", "oberth", 1, 4), run("s1", "oberth", 2, 6),
            run("s1", "native", 1, 8), run("s1", "native", 2, 10, completed=False),
            run("s2", "oberth", 1, 5), run("s2", "oberth", 2, 7),
            run("s2", "native", 1, 9), run("s2", "native", 2, 11),
        ],
    }


class SnapshotTests(unittest.TestCase):
    def test_snapshot_names_one_agent_and_its_model(self) -> None:
        snapshot = export.build_snapshot(report(), run_url="https://github.com/o/r/actions/runs/1", suite="large")
        self.assertEqual(snapshot["schema"], export.SCHEMA)
        self.assertEqual(snapshot["agent"]["id"], "codex")
        self.assertEqual(snapshot["model"], "gpt-6-luna")
        self.assertEqual(snapshot["runs"], 8)
        self.assertEqual(snapshot["scenarios"], 2)
        self.assertEqual(snapshot["metrics"]["oberth"]["completed"], 4)
        self.assertEqual(snapshot["metrics"]["native"]["completed"], 3)
        self.assertEqual(snapshot["scenarios_with_fewer_turns"], 2)
        self.assertEqual(snapshot["comparable_scenarios"], 2)

    def test_the_model_must_belong_to_the_agent_that_ran(self) -> None:
        payload = report()
        payload["models"] = {"claude": "qwen-3.8-flash"}
        with self.assertRaises(export.ExportError):
            export.build_snapshot(payload, run_url="https://github.com/o/r/actions/runs/1", suite="large")

    def test_more_than_one_agent_is_refused(self) -> None:
        payload = report()
        payload["agents"] = {"codex": "1", "claude": "2"}
        with self.assertRaises(export.ExportError):
            export.build_snapshot(payload, run_url="https://github.com/o/r/actions/runs/1", suite="large")

    def test_missing_arm_is_refused(self) -> None:
        payload = report()
        payload["runs"] = [r for r in payload["runs"] if r["arm"] != "native"]
        with self.assertRaises(export.ExportError):
            export.build_snapshot(payload, run_url="https://github.com/o/r/actions/runs/1", suite="large")

    def test_single_repeat_is_refused(self) -> None:
        payload = report()
        payload["repeat"] = 1
        with self.assertRaises(export.ExportError):
            export.build_snapshot(payload, run_url="https://github.com/o/r/actions/runs/1", suite="large")

    def test_cli_writes_the_snapshot_and_refuses_a_bad_report(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "report.json"
            source.write_text(json.dumps(report()), encoding="utf-8")
            out = root / "eval.json"
            code = export.main([
                str(source), "--out", str(out),
                "--run-url", "https://github.com/o/r/actions/runs/1", "--suite", "large",
            ])
            self.assertEqual(code, 0)
            self.assertEqual(json.loads(out.read_text(encoding="utf-8"))["runs"], 8)

            broken = root / "broken.json"
            broken.write_text("{}", encoding="utf-8")
            code = export.main([
                str(broken), "--out", str(out),
                "--run-url", "https://github.com/o/r/actions/runs/1",
            ])
            self.assertEqual(code, 1)


    def test_cli_defaults_to_the_platform_suite(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "report.json"
            source.write_text(json.dumps(report()), encoding="utf-8")
            out = root / "eval.json"
            code = export.main([
                str(source), "--out", str(out),
                "--run-url", "https://github.com/o/r/actions/runs/1",
            ])
            self.assertEqual(code, 0)
            self.assertEqual(json.loads(out.read_text(encoding="utf-8"))["suite"], "platform")


class SchemaCompatibilityTests(unittest.TestCase):
    def test_current_report_schema_exports(self) -> None:
        payload = report()
        payload["schema"] = export.REPORT_SCHEMA
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertEqual(snapshot["schema"], export.SCHEMA)
        self.assertEqual(snapshot["suite"], "platform")

    def test_legacy_and_unknown_schemas_are_refused(self) -> None:
        for bad in (
            "oberth.agent-eval.report/v1",
            "option-berth/agent-eval/v2",
            "option-berth/agent-eval/v3",
            "option-berth/agent-eval/v99",
        ):
            with self.subTest(schema=bad):
                payload = report()
                payload["schema"] = bad
                with self.assertRaises(export.ExportError):
                    export.build_snapshot(payload, run_url="https://github.com/o/r/actions/runs/1", suite="large")


class ThreeArmTests(unittest.TestCase):
    def with_attention(self) -> dict:
        payload = report()
        payload["schema"] = export.REPORT_SCHEMA
        payload["arms"] = ["native", "oberth", "oberth+attn"]
        for scenario in ("s1", "s2"):
            for repeat, steps in ((1, 3), (2, 5)):
                payload["runs"].append(run(scenario, "oberth+attn", repeat, steps, duration=9.0))
        return payload

    def test_the_attention_arm_is_published_when_it_ran(self) -> None:
        snapshot = export.build_snapshot(
            self.with_attention(), run_url="https://github.com/o/r/actions/runs/1",
            suite="platform",
        )
        self.assertEqual(snapshot["arms"], ["oberth", "native", "oberth+attn"])
        attention = snapshot["metrics"]["oberth+attn"]
        self.assertEqual(set(attention), {
            "completed", "total", "steps_p50", "steps_p95", "duration_p50_s", "oob_total",
        })
        self.assertEqual(attention["completed"], 4)
        self.assertEqual(attention["total"], 4)
        self.assertEqual(attention["steps_p50"], 3)
        # The required two arms keep their own numbers.
        self.assertEqual(snapshot["metrics"]["native"]["completed"], 3)
        self.assertEqual(snapshot["runs"], 12)

    def test_a_two_arm_report_keeps_the_two_arm_shape(self) -> None:
        snapshot = export.build_snapshot(
            report(), run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertEqual(snapshot["arms"], ["oberth", "native"])
        self.assertNotIn("oberth+attn", snapshot["metrics"])

    def test_the_site_build_accepts_a_three_arm_snapshot(self) -> None:
        import importlib.util

        path = Path(__file__).resolve().parents[2] / "site" / "build.py"
        spec = importlib.util.spec_from_file_location("site_build_three_arm", path)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        snapshot = export.build_snapshot(
            self.with_attention(), run_url="https://github.com/o/r/actions/runs/1",
            suite="platform",
        )
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "eval.json"
            target.write_text(json.dumps(snapshot), encoding="utf-8")
            values = module.snapshot_values(module.load_snapshot(target))
        self.assertEqual(values["proof_completion_with"], "4/4")
        self.assertEqual(values["proof_completion_without"], "3/4")


class MCPEArmTests(unittest.TestCase):
    def with_mcp(self, *, extra_arms: tuple[str, ...] = ()) -> dict:
        payload = report()
        payload["schema"] = export.REPORT_SCHEMA
        arms = ["native", "oberth", *extra_arms, export.MCP_ARM]
        payload["arms"] = arms
        for scenario in ("s1", "s2"):
            for repeat, steps in ((1, 4), (2, 6)):
                payload["runs"].append(run(scenario, export.MCP_ARM, repeat, steps, duration=8.0))
        return payload

    def test_mcp_arm_is_published_when_it_ran(self) -> None:
        snapshot = export.build_snapshot(
            self.with_mcp(), run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertIn(export.MCP_ARM, snapshot["arms"])
        mcp = snapshot["metrics"][export.MCP_ARM]
        self.assertEqual(mcp["completed"], 4)
        self.assertEqual(mcp["total"], 4)
        self.assertEqual(snapshot["runs"], 12)

    def test_four_arm_report_with_attention_and_mcp(self) -> None:
        payload = self.with_mcp(extra_arms=(export.ATTENTION_ARM,))
        for scenario in ("s1", "s2"):
            for repeat, steps in ((1, 3), (2, 5)):
                payload["runs"].append(run(scenario, export.ATTENTION_ARM, repeat, steps, duration=9.0))
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertEqual(
            snapshot["arms"],
            ["oberth", "native", export.ATTENTION_ARM, export.MCP_ARM],
        )

    def test_mcp_attention_arm_is_published_when_it_ran(self) -> None:
        payload = self.with_mcp()
        for scenario in ("s1", "s2"):
            for repeat, steps in ((1, 3), (2, 5)):
                payload["runs"].append(run(scenario, export.MCP_ATTN_ARM, repeat, steps, duration=8.5))
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertIn(export.MCP_ATTN_ARM, snapshot["arms"])
        self.assertEqual(
            snapshot["arms"],
            ["oberth", "native", export.MCP_ARM, export.MCP_ATTN_ARM],
        )
        self.assertEqual(snapshot["metrics"][export.MCP_ATTN_ARM]["completed"], 4)
        self.assertEqual(snapshot["metrics"][export.MCP_ATTN_ARM]["total"], 4)

    def test_scale_and_capability_matrix_are_carried_when_present(self) -> None:
        payload = report()
        scale = {"total_loc": 100, "total_files": 2, "cheat_repair_scripts": []}
        matrix = [{"id": "s1", "category": "Example"}]
        payload["benchmark_scale"] = scale
        payload["capability_matrix"] = matrix
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertEqual(snapshot["benchmark_scale"], scale)
        self.assertEqual(snapshot["capability_matrix"], matrix)
        plain = export.build_snapshot(
            report(), run_url="https://github.com/o/r/actions/runs/1", suite="platform",
        )
        self.assertNotIn("benchmark_scale", plain)
        self.assertNotIn("capability_matrix", plain)


class AgentSelectionTests(unittest.TestCase):
    def multi_agent(self) -> dict:
        payload = report()
        payload["schema"] = export.REPORT_SCHEMA
        payload["agents"] = {"codex": "codex-cli 0.172.0", "claude": "2.1.314"}
        payload["models"] = {"codex": "gpt-6-luna", "claude": "qwen-3.8-flash"}
        for item in payload["runs"]:
            item["agent"] = "codex"
        payload["runs"] += [
            dict(item, agent="claude") for item in payload["runs"]
        ]
        return payload

    def test_naming_the_agent_publishes_that_agent_only(self) -> None:
        snapshot = export.build_snapshot(
            self.multi_agent(), run_url="https://github.com/o/r/actions/runs/1",
            suite="platform", agent_id="claude",
        )
        self.assertEqual(snapshot["agent"]["id"], "claude")
        self.assertEqual(snapshot["model"], "qwen-3.8-flash")
        self.assertEqual(snapshot["runs"], 8)

    def test_an_unknown_agent_is_refused(self) -> None:
        with self.assertRaises(export.ExportError):
            export.build_snapshot(
                self.multi_agent(), run_url="https://github.com/o/r/actions/runs/1",
                suite="platform", agent_id="unknown",
            )

    def test_a_multi_agent_report_still_needs_the_flag(self) -> None:
        with self.assertRaises(export.ExportError):
            export.build_snapshot(
                self.multi_agent(), run_url="https://github.com/o/r/actions/runs/1", suite="platform",
            )

    def test_cli_accepts_agent(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "report.json"
            source.write_text(json.dumps(self.multi_agent()), encoding="utf-8")
            out = root / "eval.json"
            code = export.main([
                str(source), "--out", str(out), "--agent", "claude",
                "--run-url", "https://github.com/o/r/actions/runs/1", "--suite", "platform",
            ])
            self.assertEqual(code, 0)
            self.assertEqual(json.loads(out.read_text(encoding="utf-8"))["agent"]["id"], "claude")


class TokenMetricTests(unittest.TestCase):
    def with_tokens(self) -> dict:
        payload = report()
        payload["schema"] = export.REPORT_SCHEMA
        for index, item in enumerate(payload["runs"]):
            item["tokens"] = {
                "input_tokens": 100 * (index + 1),
                "output_tokens": 10,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "total_tokens": 110 * (index + 1),
                "cost_usd": 0.01 * (index + 1),
            }
        return payload

    def test_token_metrics_appear_only_when_reported(self) -> None:
        plain = export.build_snapshot(
            report(), run_url="https://github.com/o/r/actions/runs/1", suite="large",
        )
        self.assertNotIn("tokens", plain["metrics"]["oberth"])
        payload = self.with_tokens()
        measured = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="large",
        )
        oberth = measured["metrics"]["oberth"]
        self.assertEqual(oberth["tokens"]["runs"], 4)
        # Nearest-rank p50 over this arm's 110/220/550/660 is the second one.
        self.assertEqual(oberth["tokens"]["total_p50"], 220)
        self.assertAlmostEqual(oberth["tokens"]["cost_p50_usd"], 0.035)

    def test_a_null_token_block_is_not_a_measurement(self) -> None:
        payload = report()
        for item in payload["runs"]:
            item["tokens"] = None
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/1", suite="large",
        )
        self.assertNotIn("tokens", snapshot["metrics"]["oberth"])

    def test_harness_error_runs_are_excluded_from_totals_and_medians(self) -> None:
        payload = report()
        payload["runs"][-1] = {
            "scenario": "s2",
            "agent": "codex",
            "arm": "native",
            "repeat": 2,
            "steps": None,
            "completed": False,
            "duration_s": 0.5,
            "oob_count": 0,
            "status": "harness_error",
        }
        snapshot = export.build_snapshot(
            payload, run_url="https://github.com/o/r/actions/runs/9", suite="platform"
        )
        self.assertEqual(snapshot["runs"], 7)
        native = snapshot["metrics"]["native"]
        self.assertEqual(native["completed"], 2)
        self.assertEqual(native["total"], 3)
        # Setup crash duration (0.5s) must not skew the agent's median duration.
        self.assertEqual(native["duration_p50_s"], 10.0)


class SiteBuildSnapshotTests(unittest.TestCase):
    def load_build(self):
        import importlib.util
        path = Path(__file__).resolve().parents[2] / "site" / "build.py"
        spec = importlib.util.spec_from_file_location("site_build_for_test", path)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def snapshot(self) -> dict:
        return export.build_snapshot(
            report(), run_url="https://github.com/o/r/actions/runs/1", suite="large"
        )

    def test_build_turns_the_snapshot_into_display_values(self) -> None:
        build = self.load_build()
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "eval.json"
            path.write_text(json.dumps(self.snapshot()), encoding="utf-8")
            values = build.snapshot_values(build.load_snapshot(path))
        self.assertEqual(values["proof_completion_with"], "4/4")
        self.assertEqual(values["proof_completion_without"], "3/4")
        self.assertEqual(values["proof_rate_without"], "75%")
        self.assertEqual(values["proof_run_count"], "8")
        self.assertEqual(values["proof_scenario_count"], "2")
        self.assertEqual(values["proof_comparable_scenarios"], "2")
        self.assertEqual(values["proof_measured_date"], "2026-11-04")
        self.assertTrue(values["proof_run_url"].startswith("https://github.com/"))

    def test_build_refuses_a_snapshot_without_a_run_url(self) -> None:
        build = self.load_build()
        payload = self.snapshot()
        payload["run_url"] = ""
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "eval.json"
            path.write_text(json.dumps(payload), encoding="utf-8")
            with self.assertRaises(ValueError):
                build.load_snapshot(path)

    def test_build_ignores_token_metrics_it_does_not_render(self) -> None:
        # The site contract is versioned; an added optional block must not break
        # the page, so the build reads the keys it knows and ignores the rest.
        build = self.load_build()
        payload = self.snapshot()
        payload["metrics"]["oberth"]["tokens"] = {"runs": 4, "total_p50": 1000}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "eval.json"
            path.write_text(json.dumps(payload), encoding="utf-8")
            values = build.snapshot_values(build.load_snapshot(path))
        self.assertEqual(values["proof_completion_with"], "4/4")


if __name__ == "__main__":
    unittest.main()
