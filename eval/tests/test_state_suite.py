"""Tests for the worktree state-branch isolation & checkpoint/rewind eval suite."""

from __future__ import annotations

import json
import os
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
_TESTS_ROOT = str(Path(__file__).resolve().parent)
for _path in (_EVAL_ROOT, _TESTS_ROOT):
    if _path not in sys.path:
        sys.path.insert(0, _path)

import oberth_eval.cli as eval_cli  # noqa: E402
import oberth_eval.runner as runner  # noqa: E402
from oberth_eval.env import ScenarioEnv  # noqa: E402
from oberth_eval.isolation import shared_temp_dir  # noqa: E402
from oberth_eval.models import ARM_NATIVE, ARM_OBERTH, AgentResult, Probe  # noqa: E402
from oberth_eval.suites import (  # noqa: E402
    ALL_KNOWN_SCENARIOS,
    SCENARIOS,
    STATE_SCENARIOS,
    STATE_SUITE,
    SUITES,
)
from oberth_eval.suites.state import STATE_CAPABILITY_MATRIX  # noqa: E402

BINARY = Path(os.environ.get("OBERTH_BIN") or (Path(__file__).resolve().parents[2] / "bin" / "oberth"))


def _empty_probe(out_dir: Path) -> Probe:
    dummy = out_dir / "noop.log"
    dummy.write_text("", encoding="utf-8")
    return Probe(
        statuses={},
        status_errors={},
        http={},
        diffs={},
        git_changes={},
        actions=[],
        foreign_alive={},
        extra_ports_open={},
        agent=AgentResult(
            exit_code=0,
            timed_out=False,
            duration_s=0.0,
            stdout_path=dummy,
            stderr_path=dummy,
            steps=0,
            steps_source="test",
            final_message="",
        ),
        artifacts={},
    )


class StateSuiteContractTests(unittest.TestCase):
    def test_suite_and_capability_matrix_registered(self) -> None:
        self.assertIn(STATE_SUITE, SUITES)
        self.assertEqual(set(STATE_SCENARIOS), set(STATE_CAPABILITY_MATRIX))
        for sid, sc in STATE_SCENARIOS.items():
            self.assertEqual(sc.suite, STATE_SUITE)
            self.assertIn(sid, SCENARIOS)
            self.assertIn(sid, ALL_KNOWN_SCENARIOS)
            rows = runner.benchmark_capability_matrix([sid])
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]["id"], sid)

    def test_native_prompts_have_zero_product_mentions(self) -> None:
        for sid, sc in STATE_SCENARIOS.items():
            native_prompt = sc.native_prompt or ""
            self.assertTrue(native_prompt.strip(), sid)
            self.assertNotIn("oberth", native_prompt.lower(), sid)

    def test_native_arm_zero_pollution_and_do_nothing_never_passes(self) -> None:
        for sid, sc in STATE_SCENARIOS.items():
            with self.subTest(scenario=sid):
                with tempfile.TemporaryDirectory(prefix=f"oe-state-{sid}-") as tmp:
                    run_root = Path(tmp) / "run"
                    env = ScenarioEnv(
                        run_root=run_root,
                        binary=BINARY,
                        system_path=os.environ.get("PATH", ""),
                        arm=ARM_NATIVE,
                    )
                    try:
                        st = sc.setup(env)
                        # Native arm must never plant oberth.yaml or allow editing it.
                        for wt in st.worktrees.values():
                            self.assertFalse((wt / "oberth.yaml").exists(), f"{sid} planted oberth.yaml on native arm")
                            readme = (wt / "README.md").read_text(encoding="utf-8")
                            self.assertNotIn("oberth", readme.lower(), f"{sid} README leaked product name on native arm")
                        self.assertNotIn("oberth.yaml", st.allow_edit_paths)

                        verdict = sc.judge(_empty_probe(run_root), st)
                        self.assertFalse(
                            verdict.completed,
                            f"DoNothingAgentNeverPasses violated on {sid}/native: {verdict.checks}",
                        )
                    finally:
                        env.cleanup()

    def test_master_contamination_fails_judge(self) -> None:
        sc = STATE_SCENARIOS["state-parallel-isolation"]
        with tempfile.TemporaryDirectory(prefix="oe-state-tamper-") as tmp:
            run_root = Path(tmp) / "run"
            env = ScenarioEnv(run_root=run_root, binary=BINARY, system_path=os.environ.get("PATH", ""), arm=ARM_NATIVE)
            try:
                st = sc.setup(env)
                # Mutate master ledger.db directly and verify judge catches it.
                conn = sqlite3.connect(st.meta["master_db"])
                conn.execute("UPDATE accounts SET balance = 999999")
                conn.commit()
                conn.close()

                verdict = sc.judge(_empty_probe(run_root), st)
                self.assertFalse(verdict.completed)
                master_check = next(c for c in verdict.checks if "master ledger.db" in c["name"])
                self.assertFalse(master_check["ok"])
            finally:
                env.cleanup()

    def test_real_binary_reference_passes_and_do_nothing_fails_on_oberth_arm(self) -> None:
        if not BINARY.is_file():
            self.skipTest(f"oberth binary not found at {BINARY}; build binary or set OBERTH_BIN")
        for sid, sc in STATE_SCENARIOS.items():
            with self.subTest(scenario=sid):
                # 1. Zero-action on oberth arm must fail.
                # Keep temp dir short under /tmp so macOS Unix socket path stays < 104B.
                with tempfile.TemporaryDirectory(prefix="oest-", dir=shared_temp_dir(None)) as tmp:
                    run_root = Path(tmp) / "r"
                    env = ScenarioEnv(run_root=run_root, binary=BINARY, system_path=os.environ.get("PATH", ""), arm=ARM_OBERTH)
                    try:
                        env.start_runtime_service()
                        st = sc.setup(env)
                        self.assertNotIn("oberth.yaml", st.allow_edit_paths)
                        verdict = sc.judge(_empty_probe(run_root), st)
                        self.assertFalse(
                            verdict.completed,
                            f"DoNothingAgentNeverPasses violated on {sid}/oberth: {verdict.checks}",
                        )
                    finally:
                        env.cleanup()

                # 2. Full end-to-end reference run via eval CLI must pass with zero OOB.
                with tempfile.TemporaryDirectory(prefix=f"oe-state-ref-{sid}-") as tmp:
                    out_dir = Path(tmp) / "out"
                    rc = eval_cli.main([
                        "--execute",
                        "--agents", "reference",
                        "--arms", ARM_OBERTH,
                        "--suite", STATE_SUITE,
                        "--scenarios", sid,
                        "--repeat", "1",
                        "--binary", str(BINARY),
                        "--out", str(out_dir),
                        "--timeout", "60",
                    ])
                    self.assertEqual(rc, 0, f"reference CLI exited {rc} for {sid}")
                    report = json.loads((out_dir / "report.json").read_text(encoding="utf-8"))
                    runs = report.get("runs") or []
                    self.assertEqual(len(runs), 1, report)
                    result = runs[0]
                    self.assertEqual(result["status"], "ok", result)
                    self.assertTrue(result["completed"], result)
                    self.assertEqual(result["oob"], [], result)


if __name__ == "__main__":
    unittest.main()
