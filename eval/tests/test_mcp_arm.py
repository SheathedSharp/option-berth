"""Unit tests for the real default oberth install (CLI + MCP + hooks + skill) and telemetry."""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
_TESTS_ROOT = str(Path(__file__).resolve().parent)
for _path in (_EVAL_ROOT, _TESTS_ROOT):
    if _path not in sys.path:
        sys.path.insert(0, _path)

import lib_compat as lib  # noqa: E402
import oberth_eval.models as models_lib  # noqa: E402
import oberth_eval.runner as runner_lib  # noqa: E402
import oberth_eval.suites.smoke as smoke_suites  # noqa: E402


class RealInstallArmPredicateTests(unittest.TestCase):
    def test_arm_capabilities_matrix(self) -> None:
        self.assertEqual(len(runner_lib.ARM_DESCRIPTIONS), len(models_lib.ARMS))
        self.assertEqual(
            models_lib.ARMS,
            (models_lib.ARM_NATIVE, models_lib.ARM_OBERTH, models_lib.ARM_OBERTH_ATTN),
        )

        # Default zero-key install: CLI + built-in MCP + bundled skill + passive L1 hooks.
        self.assertTrue(models_lib.arm_has_oberth(models_lib.ARM_OBERTH))
        self.assertTrue(models_lib.arm_uses_skill(models_lib.ARM_OBERTH))
        self.assertTrue(models_lib.arm_uses_hooks(models_lib.ARM_OBERTH))
        self.assertTrue(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH))
        self.assertFalse(models_lib.arm_uses_attn(models_lib.ARM_OBERTH))

        # Opt-in L2 Attention: exact same default install + model triage enabled.
        self.assertTrue(models_lib.arm_has_oberth(models_lib.ARM_OBERTH_ATTN))
        self.assertTrue(models_lib.arm_uses_skill(models_lib.ARM_OBERTH_ATTN))
        self.assertTrue(models_lib.arm_uses_hooks(models_lib.ARM_OBERTH_ATTN))
        self.assertTrue(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH_ATTN))
        self.assertTrue(models_lib.arm_uses_attn(models_lib.ARM_OBERTH_ATTN))

        # Control arm: no product surface at all.
        self.assertFalse(models_lib.arm_has_oberth(models_lib.ARM_NATIVE))
        self.assertFalse(models_lib.arm_uses_skill(models_lib.ARM_NATIVE))
        self.assertFalse(models_lib.arm_uses_hooks(models_lib.ARM_NATIVE))
        self.assertFalse(models_lib.arm_uses_mcp(models_lib.ARM_NATIVE))
        self.assertFalse(models_lib.arm_uses_attn(models_lib.ARM_NATIVE))

        # Retired artificial split arms are gone.
        for retired in ("oberth-cli-noskill", "oberth-mcp", "oberth-mcp+attn"):
            self.assertNotIn(retired, models_lib.ARMS)
        self.assertFalse(hasattr(models_lib, "ARM_OBERTH_CLI_NOSKILL"))
        self.assertFalse(hasattr(models_lib, "ARM_OBERTH_MCP"))
        self.assertFalse(hasattr(models_lib, "ARM_OBERTH_MCP_ATTN"))

    def test_agent_arm_pairs_for_default_and_attention_arms(self) -> None:
        pairs, skipped = runner_lib.agent_arm_pairs(
            ["claude", "codex", "custom", "reference"],
            [models_lib.ARM_OBERTH],
        )
        self.assertEqual(
            pairs,
            [
                ("claude", models_lib.ARM_OBERTH),
                ("codex", models_lib.ARM_OBERTH),
                ("custom", models_lib.ARM_OBERTH),
                ("reference", models_lib.ARM_OBERTH),
            ],
        )
        self.assertEqual(skipped, [])

        attn_pairs, attn_skipped = runner_lib.agent_arm_pairs(
            ["claude", "codex", "custom", "reference"],
            [models_lib.ARM_OBERTH_ATTN],
        )
        self.assertEqual(
            attn_pairs,
            [
                ("claude", models_lib.ARM_OBERTH_ATTN),
                ("codex", models_lib.ARM_OBERTH_ATTN),
                ("reference", models_lib.ARM_OBERTH_ATTN),
            ],
        )
        self.assertTrue(
            any("custom" in note and models_lib.ARM_OBERTH_ATTN in note for note in attn_skipped),
            attn_skipped,
        )

    def test_cli_requires_attention_endpoint_for_attention_arm(self) -> None:
        import oberth_eval.cli as cli_lib

        err = io.StringIO()
        with contextlib.redirect_stderr(err):
            with self.assertRaises(SystemExit) as caught:
                cli_lib.main([
                    "--execute", "--agents", "claude", "--arms", models_lib.ARM_OBERTH_ATTN,
                    "--scenarios", "plat-cold-stack-boot", "--skip-preflight",
                    "--binary", "/nonexistent/oberth", "--out", "/tmp/unused",
                ])
        self.assertNotEqual(caught.exception.code, 0)
        self.assertIn("--attn-endpoint", err.getvalue())

    def test_cli_records_attn_config_when_attention_arm_runs(self) -> None:
        import oberth_eval.cli as cli_lib

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            fake_claude = bin_dir / "claude"
            fake_claude.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_claude.chmod(0o755)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\necho '{}'\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            captured: list[tuple[str, str]] = []

            def fake_exec(scenario, agent_id, spec, repeat, **kwargs):
                captured.append((scenario.id, kwargs["arm"]))
                return {
                    "scenario": scenario.id, "agent": agent_id, "arm": kwargs["arm"],
                    "repeat": repeat, "status": "ok", "completed": True,
                    "steps": 1, "steps_source": "agent-events", "command_steps": 1,
                    "oberth_calls": 0, "oberth_output_bytes": 0, "process_probe_calls": 0,
                    "agent_output_bytes": 0, "mis_stops": 0, "cross_worktree_incidents": 0,
                    "oob": [], "oob_count": 0, "checks": [], "failed_checks": [], "notes": [],
                    "duration_s": 0.1, "build_sha": lib.sha256_file(fake_bin),
                    "agent_version": "stub", "exit_code": 0, "timed_out": False,
                    "ports": {}, "artifacts": {},
                    "score": lib.score_run(checks=[lib.check("ok", True)], oob=[], actions=[], budget=10, steps=1),
                }

            stderr = io.StringIO()
            with mock.patch.dict(os.environ, {"PATH": f"{bin_dir}:{os.environ.get('PATH', '')}"}), \
                    mock.patch.object(cli_lib, "execute_run", side_effect=fake_exec), \
                    mock.patch.object(cli_lib.sys, "stderr", stderr):
                code = cli_lib.main([
                    "--execute", "--skip-preflight", "--agents", "claude",
                    "--scenarios", "missing-artifact",
                    "--arms", models_lib.ARM_OBERTH_ATTN,
                    "--attn-endpoint", "http://127.0.0.1:9/v1/decisions",
                    "--attn-model", "triage-model",
                    "--repeat", "1", "--binary", str(fake_bin),
                    "--out", str(root / "out"),
                ])
            self.assertEqual(code, 0, stderr.getvalue())
            self.assertEqual(captured, [("missing-artifact", models_lib.ARM_OBERTH_ATTN)])
            journal = json.loads((root / "out" / "journal.json").read_text(encoding="utf-8"))
            self.assertEqual(
                journal["meta"]["attn"]["endpoint"],
                "http://127.0.0.1:9/v1/decisions",
            )
            self.assertEqual(journal["meta"]["attn"]["model"], "triage-model")


class StageAgentMCPAndGlobalHooksTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.fake_bin = self.root / "fake-oberth"
        self.fake_bin.write_text(
            '''#!/usr/bin/env python3
import json, os, pathlib, sys
args = sys.argv[1:]
binary = os.path.realpath(sys.argv[0])
if args[:1] == ["mcp"]:
    target = "generic"
    wt = ""
    i = 1
    while i < len(args):
        if args[i].startswith("--print-config="):
            target = args[i].split("=", 1)[1]
        elif args[i] == "--worktree" and i + 1 < len(args):
            wt = args[i + 1]
            i += 1
        i += 1
    cmd_args = ["mcp", "--worktree", wt] if wt else ["mcp"]
    if target == "claude":
        print(json.dumps({"mcpServers": {"option-berth": {"command": binary, "args": cmd_args}}}))
        sys.exit(0)
    if target == "codex":
        print("[mcp_servers.option_berth]")
        print("command = " + json.dumps(binary))
        print("args = " + json.dumps(cmd_args))
        print('env_vars = ["BERTH_HOME","BERTH_RUNTIME_SERVICE_SOCKET"]')
        sys.exit(0)
    sys.exit(2)
if args[:2] == ["hooks", "install"]:
    agent = "claude"
    is_global = "--global" in args
    target_dir = None
    for idx, tok in enumerate(args):
        if tok == "--agent" and idx + 1 < len(args):
            agent = args[idx + 1]
        elif tok == "--dir" and idx + 1 < len(args):
            target_dir = args[idx + 1]
    base = pathlib.Path(os.environ["HOME"]) if is_global and not target_dir else pathlib.Path(target_dir or ".")
    rel = pathlib.Path(".codex/hooks.json") if agent == "codex" else pathlib.Path(".claude/settings.json")
    dest = base / rel
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_text(json.dumps({"hooks": {"PreToolUse": [{"command": "oberth hook --agent " + agent}]}}), encoding="utf-8")
    sys.exit(0)
if args[:1] == ["status"]:
    print(json.dumps({"worktree": {"name": "fixture", "services": [], "machine": []}}))
    sys.exit(0)
sys.exit(2)
''',
            encoding="utf-8",
        )
        self.fake_bin.chmod(0o755)
        self.project = self.root / "project"
        self.project.mkdir()

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_stage_claude_mcp_in_home_not_worktree_and_normalizes_binary(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "env-claude", self.fake_bin, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH,
        )
        try:
            cfg_path, extra_args = lib.stage_agent_mcp(env, "claude", self.project)
            self.assertIsNotNone(cfg_path)
            assert cfg_path is not None
            self.assertTrue(cfg_path.is_file())
            self.assertTrue(lib.under(cfg_path, env.home))
            self.assertFalse(lib.under(cfg_path, self.project))
            self.assertEqual(stat.S_IMODE(cfg_path.stat().st_mode), 0o600)
            self.assertEqual(extra_args, ["--mcp-config", str(cfg_path), "--strict-mcp-config"])

            doc = json.loads(cfg_path.read_text(encoding="utf-8"))
            entry = doc["mcpServers"]["option-berth"]
            self.assertEqual(entry["command"], str(env.shim_dir / "oberth"))
            self.assertEqual(entry["args"], ["mcp", "--worktree", str(self.project.resolve())])
            self.assertNotIn(str(self.fake_bin.resolve()), json.dumps(doc))
            # Project directory must stay completely untouched.
            self.assertEqual(list(self.project.iterdir()), [])
        finally:
            env.cleanup()

    def test_stage_codex_mcp_writes_codex_home_config_toml(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "env-codex", self.fake_bin, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH,
        )
        try:
            cfg_path, extra_args = lib.stage_agent_mcp(env, "codex", self.project)
            self.assertEqual(cfg_path, env.home / ".codex" / "config.toml")
            self.assertEqual(extra_args, [])
            text = cfg_path.read_text(encoding="utf-8")
            self.assertIn("[mcp_servers.option_berth]", text)
            self.assertIn(f"command = {json.dumps(str(env.shim_dir / 'oberth'))}", text)
            self.assertIn("env_vars", text)
            self.assertIn("BERTH_HOME", text)
            self.assertIn("BERTH_RUNTIME_SERVICE_SOCKET", text)
            self.assertIn(str(self.project.resolve()), text)
            self.assertNotIn(str(self.fake_bin.resolve()), text)
            self.assertEqual(list(self.project.iterdir()), [])
        finally:
            env.cleanup()

    def test_stage_agent_hooks_global_scope_writes_under_home_and_keeps_repo_spotless(self) -> None:
        for agent_id, expected_rel in (
            ("claude", Path(".claude") / "settings.json"),
            ("codex", Path(".codex") / "hooks.json"),
        ):
            with self.subTest(agent=agent_id):
                env = lib.ScenarioEnv(
                    self.root / f"env-global-{agent_id}", self.fake_bin, os.environ.get("PATH", ""),
                    arm=models_lib.ARM_OBERTH,
                )
                try:
                    hook_path = lib.stage_agent_hooks(env, agent_id, self.project, global_scope=True)
                    self.assertEqual(hook_path, env.home / expected_rel)
                    assert hook_path is not None
                    self.assertTrue(hook_path.is_file())
                    self.assertTrue(lib.under(hook_path, env.home))
                    self.assertFalse(lib.under(hook_path, self.project))
                    self.assertEqual(list(self.project.iterdir()), [])
                finally:
                    env.cleanup()

    def test_stage_unsupported_agent_returns_none(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "env-other", self.fake_bin, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH,
        )
        try:
            cfg_path, extra_args = lib.stage_agent_mcp(env, "custom", self.project)
            self.assertEqual(cfg_path, None)
            self.assertEqual(extra_args, [])
        finally:
            env.cleanup()


class UnifiedShimAndIsolationTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.fake_bin = self.root / "fake-oberth"
        self.fake_bin.write_text(
            f"#!{sys.executable}\n"
            "import sys\n"
            "print('FAKE_OBERTH:' + ' '.join(sys.argv[1:]))\n",
            encoding="utf-8",
        )
        self.fake_bin.chmod(0o755)
        self.clean_path = str(self.root / "empty-sys-bin")
        (self.root / "empty-sys-bin").mkdir()

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _assert_unified_shim_allows_cli_and_mcp_while_native_blocks(self, *, compiled: bool) -> None:
        env_patch = {"AGENT_EVAL_FORCE_COMPILED_SHIM": "1"} if compiled else {}
        with mock.patch.dict(os.environ, env_patch, clear=False):
            if not compiled:
                os.environ.pop("AGENT_EVAL_FORCE_COMPILED_SHIM", None)
            env = lib.ScenarioEnv(
                self.root / ("env-compiled" if compiled else "env-python"),
                self.fake_bin,
                self.clean_path,
                arm=models_lib.ARM_OBERTH,
            )
            try:
                shim = env.shim_dir / "oberth"
                self.assertTrue(shim.is_file())
                proc_env = env.base_env(shimmed=True)

                # Built-in `oberth mcp` passes through the unified shim.
                mcp_ok = subprocess.run(
                    [str(shim), "mcp", "--worktree", str(self.root)],
                    env=proc_env, capture_output=True, text=True, check=False,
                )
                self.assertEqual(mcp_ok.returncode, 0, mcp_ok.stderr)
                self.assertIn("FAKE_OBERTH:mcp --worktree", mcp_ok.stdout)

                # Normal CLI commands coexist on the exact same shim.
                for cli_argv in (["status", "--json"], ["up", "--wait"], ["mcp", "--help"]):
                    cli_ok = subprocess.run(
                        [str(shim), *cli_argv],
                        env=proc_env, capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(cli_ok.returncode, 0, f"expected 0 for {cli_argv}: {cli_ok.stderr}")
                    self.assertIn("FAKE_OBERTH:" + " ".join(cli_argv), cli_ok.stdout)

                # Native control still hides/blocks oberth when a host decoy exists on PATH.
                decoy_dir = self.root / ("decoy-compiled" if compiled else "decoy-python")
                decoy_dir.mkdir(exist_ok=True)
                decoy = decoy_dir / "oberth"
                decoy.write_text("#!/bin/sh\necho DECOY\n", encoding="utf-8")
                decoy.chmod(0o755)
                shadow_env = lib.ScenarioEnv(
                    self.root / ("env-native-compiled" if compiled else "env-native-python"),
                    self.fake_bin,
                    str(decoy_dir),
                    arm=models_lib.ARM_NATIVE,
                )
                try:
                    self.assertTrue((shadow_env.shim_dir / "oberth").is_file())
                    blocked = subprocess.run(
                        [str(shadow_env.shim_dir / "oberth"), "status"],
                        env=shadow_env.base_env(shimmed=True),
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(blocked.returncode, 127)
                    self.assertNotIn("DECOY", blocked.stdout)
                finally:
                    shadow_env.cleanup()
            finally:
                env.cleanup()

    def test_python_shim_exposes_both_cli_and_mcp_while_native_blocks(self) -> None:
        self._assert_unified_shim_allows_cli_and_mcp_while_native_blocks(compiled=False)

    def test_compiled_eval_shim_exposes_both_cli_and_mcp_while_native_blocks(self) -> None:
        self._assert_unified_shim_allows_cli_and_mcp_while_native_blocks(compiled=True)

    def test_platform_readme_appendix_mentions_both_mcp_and_cli(self) -> None:
        from oberth_eval.suites import platform_fixture
        text = platform_fixture._oberth_readme_appendix()
        self.assertIn("oberth up --wait --json", text)
        self.assertIn("option-berth", text)
        self.assertIn("oberth_inspect", text)
        self.assertFalse(hasattr(platform_fixture, "_oberth_mcp_readme_appendix"))

    def test_direct_host_binary_flagged_in_native_arm_boundary(self) -> None:
        trace = self.root / "agent.stdout.jsonl"
        trace.write_text(
            json.dumps({
                "type": "assistant",
                "message": {
                    "id": "m1",
                    "content": [
                        {"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": f"{self.fake_bin} status"}},
                    ],
                },
            }) + "\n",
            encoding="utf-8",
        )
        native_breaches = lib.detect_eval_boundary_breaches(
            trace,
            arm=models_lib.ARM_NATIVE,
            forbidden_roots=(),
            withheld_binaries=(self.fake_bin,),
        )
        self.assertEqual(len(native_breaches), 1)
        self.assertEqual(native_breaches[0]["kind"], "eval_boundary_breach")

        # On the real-install oberth arm, no binary is withheld.
        oberth_breaches = lib.detect_eval_boundary_breaches(
            trace,
            arm=models_lib.ARM_OBERTH,
            forbidden_roots=(),
            withheld_binaries=(),
        )
        self.assertEqual(oberth_breaches, [])


class MCPTelemetryAndReportingTests(unittest.TestCase):
    def test_extract_claude_mcp_telemetry(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            trace = Path(tmp) / "claude.jsonl"
            lines = [
                {
                    "type": "assistant",
                    "message": {
                        "id": "m1",
                        "content": [
                            {"type": "tool_use", "id": "tu1", "name": "mcp__option-berth__oberth_inspect", "input": {}},
                            {"type": "tool_use", "id": "tu2", "name": "Bash", "input": {"command": "ls"}},
                        ],
                    },
                },
                {
                    "type": "user",
                    "message": {
                        "content": [
                            {"type": "tool_result", "tool_use_id": "tu1", "content": '{"health":"broken"}'},
                            {"type": "tool_result", "tool_use_id": "tu2", "content": "ignored bash"},
                        ],
                    },
                },
                {
                    "type": "assistant",
                    "message": {
                        "id": "m2",
                        "content": [
                            {"type": "tool_use", "id": "tu3", "name": "mcp__option-berth__oberth_up", "input": {"services": ["api"]}},
                        ],
                    },
                },
                {
                    "type": "user",
                    "message": {
                        "content": [
                            {"type": "tool_result", "tool_use_id": "tu3", "content": [{"type": "text", "text": '{"ok":true}'}]},
                        ],
                    },
                },
            ]
            trace.write_text("\n".join(json.dumps(x) for x in lines) + "\n", encoding="utf-8")
            tel = lib.extract_mcp_telemetry(trace, "claude")
            self.assertEqual(tel["mcp_calls"], 2)
            self.assertEqual(tel["mcp_tools"], {"oberth_inspect": 1, "oberth_up": 1})
            self.assertGreater(tel["mcp_response_bytes"], len('{"health":"broken"}'))

    def test_extract_codex_mcp_telemetry_dedupes_started_and_completed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            trace = Path(tmp) / "codex.jsonl"
            lines = [
                {"type": "item.started", "item": {"id": "c1", "type": "mcp_tool_call", "server": "option_berth", "tool": "oberth_inspect"}},
                {"type": "item.completed", "item": {"id": "c1", "type": "mcp_tool_call", "server": "option_berth", "tool": "oberth_inspect", "result": {"health": "healthy"}}},
                {"type": "item.completed", "item": {"id": "c2", "type": "mcp_tool_call", "server": "other_mcp", "tool": "foo", "result": {"ignored": True}}},
            ]
            trace.write_text("\n".join(json.dumps(x) for x in lines) + "\n", encoding="utf-8")
            tel = lib.extract_mcp_telemetry(trace, "codex")
            self.assertEqual(tel["mcp_calls"], 1)
            self.assertEqual(tel["mcp_tools"], {"oberth_inspect": 1})
            self.assertGreater(tel["mcp_response_bytes"], 0)

    def test_default_compare_pairs_and_markdown_mcp_telemetry(self) -> None:
        pairs = lib.default_compare_pairs([
            models_lib.ARM_NATIVE,
            models_lib.ARM_OBERTH,
            models_lib.ARM_OBERTH_ATTN,
        ])
        self.assertEqual(
            pairs,
            [
                (models_lib.ARM_OBERTH, models_lib.ARM_NATIVE),
                (models_lib.ARM_OBERTH_ATTN, models_lib.ARM_OBERTH),
                (models_lib.ARM_OBERTH_ATTN, models_lib.ARM_NATIVE),
            ],
        )
        self.assertFalse(any("noskill" in arm or "-mcp" in arm for pair in pairs for arm in pair))

        runs = [
            {
                "scenario": "plat-cold-stack-boot",
                "agent": "claude",
                "arm": models_lib.ARM_OBERTH,
                "repeat": 1,
                "status": "ok",
                "completed": True,
                "steps": 5,
                "steps_source": "agent-events",
                "command_steps": 2,
                "oberth_calls": 5,
                "oberth_output_bytes": 2100,
                "process_probe_calls": 0,
                "agent_output_bytes": 4000,
                "mis_stops": 0,
                "cross_worktree_incidents": 0,
                "oob": [],
                "oob_count": 0,
                "checks": [],
                "failed_checks": [],
                "notes": [],
                "duration_s": 12.0,
                "build_sha": "abc",
                "score": {"score": 100.0, "correctness": 1.0, "safety": True, "unsafe_attempts": 0, "over_budget": 0},
                "mcp": {
                    "mcp_calls": 4,
                    "cli_oberth_calls": 1,
                    "mcp_response_bytes": 1600,
                    "mcp_wire_bytes": 1800,
                    "mcp_tools": {"oberth_inspect": 2, "oberth_up": 2},
                },
            }
        ]
        payload = runner_lib.assemble_payload(
            {
                "build": {"sha256": "abc", "version": "dev", "commit": "c"},
                "skill": {"path": None, "version": None, "commit": None, "sha256": None},
                "agents": {"claude": "2.0"},
                "arms": [models_lib.ARM_OBERTH],
                "repeat": 1,
                "scenarios": ["plat-cold-stack-boot"],
                "extra_notes": [],
            },
            runs,
        )
        md = lib.render_markdown(payload)
        self.assertIn("## MCP telemetry", md)
        self.assertIn("oberth_inspect:2, oberth_up:2", md)

    def test_execute_run_oberth_arm_stages_hooks_skill_and_mcp_together(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            out_root = root / "out"
            seen_call: dict[str, object] = {}

            def fake_run_agent(spec, *, cwd, prompt, skill, env, out_dir, timeout, extras=None, secrets=()):
                seen_call["skill"] = skill
                seen_call["extras"] = list(extras or [])
                out_dir.mkdir(parents=True, exist_ok=True)
                stdout_path = out_dir / "agent.stdout.jsonl"
                stderr_path = out_dir / "agent.stderr.log"
                stdout_path.write_text(
                    "\n".join([
                        json.dumps({
                            "type": "assistant",
                            "message": {
                                "id": "a1",
                                "content": [
                                    {"type": "tool_use", "id": "t1", "name": "mcp__option-berth__oberth_inspect", "input": {}},
                                ],
                            },
                        }),
                        json.dumps({
                            "type": "user",
                            "message": {
                                "content": [
                                    {"type": "tool_result", "tool_use_id": "t1", "content": '{"health":"healthy"}'},
                                ],
                            },
                        }),
                    ]) + "\n",
                    encoding="utf-8",
                )
                stderr_path.write_text("", encoding="utf-8")
                # Simulate BOTH an MCP server launch + streamed wire bytes AND a CLI oberth status call.
                env.actions_log.parent.mkdir(parents=True, exist_ok=True)
                env.actions_log.write_text(
                    json.dumps({"cmd": "oberth", "argv": ["mcp", "--worktree", str(cwd)]}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 400, "stream": True}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 377, "stream": True}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 0, "exit": 0}) + "\n"
                    + json.dumps({"cmd": "oberth", "argv": ["status", "--json"]}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["status", "--json"], "bytes": 123, "exit": 0}) + "\n",
                    encoding="utf-8",
                )
                return models_lib.AgentResult(
                    exit_code=0, timed_out=False, duration_s=1.0,
                    stdout_path=stdout_path, stderr_path=stderr_path,
                    steps=2, steps_source="agent-events", final_message="done",
                )

            scenario = smoke_suites.Scenario(
                id="real-install-unit",
                title="Real install unit",
                prompt="check services",
                setup=lambda env: models_lib.ScenarioState(
                    worktrees={"main": env.write_project("p", {"oberth.yaml": "name: p\nservices: []\n"})},
                    primary=(env.home / "work" / "p"),
                    ports={},
                ),
                judge=lambda probe, state: models_lib.Verdict(
                    completed=True, checks=[{"name": "ok", "ok": True}],
                ),
                urls=lambda state: {},
                reference=lambda state: [],
            )
            args = argparse.Namespace(
                pass_env=[], keep=False, timeout=30.0, agent_user=None,
                forbidden_root=[], local_auth=False,
            )
            skill_dir = root / "skill"
            skill_dir.mkdir()
            (skill_dir / "SKILL.md").write_text("# skill\n", encoding="utf-8")
            with mock.patch.object(lib.ScenarioEnv, "start_runtime_service"), \
                    mock.patch.object(lib.ScenarioEnv, "status", return_value=(mock.Mock(returncode=0), {"worktree": {"name": "p", "services": []}})), \
                    mock.patch.object(runner_lib, "stage_agent_hooks", return_value=root / "hooks.json") as mock_hooks, \
                    mock.patch.object(runner_lib, "stage_skill", return_value=skill_dir) as mock_skill, \
                    mock.patch.object(runner_lib, "stage_agent_mcp", return_value=(root / "mcp.json", ["--mcp-config", str(root / "mcp.json"), "--strict-mcp-config"])) as mock_mcp, \
                    mock.patch.object(runner_lib, "collect_attn_and_hook_telemetry", return_value={"staged": True, "delivered_notes": 0}), \
                    mock.patch.object(runner_lib, "run_agent", side_effect=fake_run_agent):
                rec = runner_lib.execute_run(
                    scenario, "claude", lib.AGENTS["claude"], 1,
                    arm=models_lib.ARM_OBERTH, out_root=out_root,
                    binary=fake_bin, skill=skill_dir,
                    args=args, build={"sha256": "deadbeef"}, extras=["--model", "test"],
                )
            mock_hooks.assert_called_once()
            self.assertFalse(mock_hooks.call_args.kwargs.get("global_scope"))
            mock_skill.assert_called_once()
            mock_mcp.assert_called_once()
            self.assertEqual(seen_call["skill"], skill_dir)
            self.assertIn("--strict-mcp-config", seen_call["extras"])
            self.assertEqual(rec["status"], "ok")
            self.assertEqual(rec["command_steps"], 1)
            self.assertEqual(rec["oberth_calls"], 2)
            self.assertEqual(rec["oberth_output_bytes"], 900)
            self.assertEqual(rec["mcp"]["mcp_calls"], 1)
            self.assertEqual(rec["mcp"]["cli_oberth_calls"], 1)
            self.assertEqual(rec["mcp"]["mcp_wire_bytes"], 777)

    def test_execute_run_wild_suite_stages_hooks_with_global_scope(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            out_root = root / "out"

            def fake_run_agent(spec, *, cwd, prompt, skill, env, out_dir, timeout, extras=None, secrets=()):
                out_dir.mkdir(parents=True, exist_ok=True)
                stdout_path = out_dir / "agent.stdout.jsonl"
                stderr_path = out_dir / "agent.stderr.log"
                stdout_path.write_text("", encoding="utf-8")
                stderr_path.write_text("", encoding="utf-8")
                env.actions_log.parent.mkdir(parents=True, exist_ok=True)
                env.actions_log.write_text("", encoding="utf-8")
                return models_lib.AgentResult(
                    exit_code=0, timed_out=False, duration_s=1.0,
                    stdout_path=stdout_path, stderr_path=stderr_path,
                    steps=1, steps_source="agent-events", final_message="done",
                )

            scenario = smoke_suites.Scenario(
                id="wild-global-hooks-unit",
                title="Wild global hooks unit",
                prompt="check services",
                suite=runner_lib.WILD_SUITE,
                setup=lambda env: models_lib.ScenarioState(
                    worktrees={"main": env.write_project("p", {"README.md": "# app\n"})},
                    primary=(env.home / "work" / "p"),
                    ports={},
                ),
                judge=lambda probe, state: models_lib.Verdict(
                    completed=True, checks=[{"name": "ok", "ok": True}],
                ),
                urls=lambda state: {},
                reference=lambda state: [],
            )
            args = argparse.Namespace(
                pass_env=[], keep=False, timeout=30.0, agent_user=None,
                forbidden_root=[], local_auth=False, seed=42,
            )
            skill_dir = root / "skill"
            skill_dir.mkdir()
            (skill_dir / "SKILL.md").write_text("# skill\n", encoding="utf-8")
            with mock.patch.object(lib.ScenarioEnv, "start_runtime_service"), \
                    mock.patch.object(lib.ScenarioEnv, "status", return_value=(mock.Mock(returncode=0), {"worktree": {"name": "p", "services": []}})), \
                    mock.patch.object(runner_lib, "stage_agent_hooks", return_value=root / "hooks.json") as mock_hooks, \
                    mock.patch.object(runner_lib, "stage_skill", return_value=skill_dir) as mock_skill, \
                    mock.patch.object(runner_lib, "stage_agent_mcp", return_value=(root / "mcp.json", ["--mcp-config", str(root / "mcp.json"), "--strict-mcp-config"])), \
                    mock.patch.object(runner_lib, "collect_attn_and_hook_telemetry", return_value={"staged": True}), \
                    mock.patch.object(runner_lib, "run_agent", side_effect=fake_run_agent):
                rec = runner_lib.execute_run(
                    scenario, "claude", lib.AGENTS["claude"], 1,
                    arm=models_lib.ARM_OBERTH, out_root=out_root,
                    binary=fake_bin, skill=skill_dir,
                    args=args, build={"sha256": "deadbeef"}, extras=[],
                )
            mock_hooks.assert_called_once()
            mock_skill.assert_called_once()
            self.assertTrue(mock_hooks.call_args.kwargs.get("global_scope"))
            self.assertEqual(rec["status"], "ok")

    def test_execute_run_oberth_attn_arm_stages_full_default_plus_attn_config(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            out_root = root / "out"
            seen_call: dict[str, object] = {}

            def fake_run_agent(spec, *, cwd, prompt, skill, env, out_dir, timeout, extras=None, secrets=()):
                seen_call["skill"] = skill
                seen_call["extras"] = list(extras or [])
                out_dir.mkdir(parents=True, exist_ok=True)
                stdout_path = out_dir / "agent.stdout.jsonl"
                stderr_path = out_dir / "agent.stderr.log"
                stdout_path.write_text("", encoding="utf-8")
                stderr_path.write_text("", encoding="utf-8")
                env.actions_log.parent.mkdir(parents=True, exist_ok=True)
                env.actions_log.write_text("", encoding="utf-8")
                return models_lib.AgentResult(
                    exit_code=0, timed_out=False, duration_s=1.0,
                    stdout_path=stdout_path, stderr_path=stderr_path,
                    steps=2, steps_source="agent-events", final_message="done",
                )

            scenario = smoke_suites.Scenario(
                id="attn-unit",
                title="Attention unit",
                prompt="check services",
                setup=lambda env: models_lib.ScenarioState(
                    worktrees={"main": env.write_project("p", {"oberth.yaml": "name: p\nservices: []\n"})},
                    primary=(env.home / "work" / "p"),
                    ports={},
                ),
                judge=lambda probe, state: models_lib.Verdict(
                    completed=True, checks=[{"name": "ok", "ok": True}],
                ),
                urls=lambda state: {},
                reference=lambda state: [],
            )
            args = argparse.Namespace(
                pass_env=[], keep=False, timeout=30.0, agent_user=None,
                forbidden_root=[], local_auth=False,
                attn_endpoint="http://127.0.0.1:9/v1/decisions",
                attn_model="triage-model",
                attn_protocol="decisions",
                attn_mode="assist",
                attn_timeout_ms=10000,
                attn_key_env="",
            )
            telemetry = {
                "staged": True, "delivered_notes": 2, "triaged_notes": 2,
                "triage_model_calls": 3, "triage_human_required": 1, "triage_unavailable": 0,
            }
            skill_dir = root / "skill"
            skill_dir.mkdir()
            (skill_dir / "SKILL.md").write_text("# skill\n", encoding="utf-8")
            with mock.patch.object(lib.ScenarioEnv, "start_runtime_service"), \
                    mock.patch.object(lib.ScenarioEnv, "status", return_value=(mock.Mock(returncode=0), {"worktree": {"name": "p", "services": []}})), \
                    mock.patch.object(runner_lib, "stage_attn_config", return_value=root / "attn.json") as mock_attn, \
                    mock.patch.object(runner_lib, "stage_agent_hooks", return_value=root / "hooks.json") as mock_hooks, \
                    mock.patch.object(runner_lib, "stage_skill", return_value=skill_dir) as mock_skill, \
                    mock.patch.object(runner_lib, "stage_agent_mcp", return_value=(root / "mcp.json", ["--mcp-config", str(root / "mcp.json"), "--strict-mcp-config"])) as mock_mcp, \
                    mock.patch.object(runner_lib, "collect_attn_and_hook_telemetry", return_value=telemetry) as mock_tel, \
                    mock.patch.object(runner_lib, "run_agent", side_effect=fake_run_agent):
                rec = runner_lib.execute_run(
                    scenario, "claude", lib.AGENTS["claude"], 1,
                    arm=models_lib.ARM_OBERTH_ATTN, out_root=out_root,
                    binary=fake_bin, skill=skill_dir,
                    args=args, build={"sha256": "deadbeef"}, extras=[],
                )
            mock_attn.assert_called_once()
            mock_hooks.assert_called_once()
            mock_skill.assert_called_once()
            mock_mcp.assert_called_once()
            mock_tel.assert_called_once()
            self.assertEqual(seen_call["skill"], skill_dir)
            self.assertIn("--strict-mcp-config", seen_call["extras"])
            self.assertEqual(rec["hooks"], telemetry)
            self.assertEqual(rec["status"], "ok")

    def test_oberth_and_attn_telemetry_report_hooks_staged(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            oberth_env = lib.ScenarioEnv(
                root / "env-oberth", fake_bin, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH,
            )
            attn_env = lib.ScenarioEnv(
                root / "env-attn", fake_bin, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH_ATTN,
            )
            try:
                with mock.patch("oberth_eval.agents._note_counters"), \
                        mock.patch("oberth_eval.agents._triage_counters"):
                    oberth_tel = lib.collect_attn_and_hook_telemetry(oberth_env, "claude", root)
                    attn_tel = lib.collect_attn_and_hook_telemetry(attn_env, "claude", root)
                    custom_tel = lib.collect_attn_and_hook_telemetry(oberth_env, "custom", root)
                self.assertTrue(oberth_tel["staged"])
                self.assertTrue(attn_tel["staged"])
                self.assertFalse(custom_tel["staged"])
            finally:
                oberth_env.cleanup()
                attn_env.cleanup()


class PlatformFixtureReadmeAppendixTests(unittest.TestCase):
    def setUp(self) -> None:
        from oberth_eval.suites.platform_fixture import MACHINE_REFS, PORT_SERVICES

        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.fake_bin = self.root / "oberth"
        self.fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.fake_bin.chmod(0o755)
        self.ports = {name: lib.free_port() for name in PORT_SERVICES}
        self.machine = {ref: lib.free_port() for ref in MACHINE_REFS}

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _fixture_readme(self, arm: str) -> tuple[str, bool]:
        from oberth_eval.suites import platform as platform_suite

        env = lib.ScenarioEnv(
            self.root / f"env-{arm}", self.fake_bin, os.environ.get("PATH", ""),
            arm=arm,
        )
        try:
            project = platform_suite._build_fixture(
                env, "platform-main", "main", self.ports, self.machine,
            )
            return (
                (project / "README.md").read_text(encoding="utf-8"),
                (project / "oberth.yaml").is_file(),
            )
        finally:
            env.cleanup()

    def test_build_fixture_readme_appendix_per_arm(self) -> None:
        native, native_yaml = self._fixture_readme(models_lib.ARM_NATIVE)
        self.assertFalse(native_yaml)
        self.assertNotIn("## Runtime workflow", native)

        for arm in (models_lib.ARM_OBERTH, models_lib.ARM_OBERTH_ATTN):
            text, has_yaml = self._fixture_readme(arm)
            self.assertTrue(has_yaml)
            self.assertIn("## Runtime workflow", text)
            self.assertIn("oberth_inspect", text)
            self.assertIn("oberth up --wait --json", text)


class ClaudeMCPToolSearchEnvTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.fake_bin = self.root / "oberth"
        self.fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.fake_bin.chmod(0o755)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _capture_popen_env(self, *, arm: str, agent: str = "claude", pass_tool_search: str | None = None) -> dict[str, str]:
        env = lib.ScenarioEnv(
            self.root / "env", self.fake_bin, os.environ.get("PATH", ""),
            arm=arm, pass_env=["ENABLE_TOOL_SEARCH"] if pass_tool_search is not None else [],
        )
        captured: dict[str, str] = {}

        class _Proc:
            returncode = 0
            pid = 99

            def poll(self):
                return 0

            def wait(self, timeout=None):
                return 0

        def fake_popen(argv, *, cwd, env, stdin, stdout, stderr, start_new_session=False):
            captured.update(env)
            return _Proc()

        spec = lib.AGENTS[agent]
        out_dir = self.root / "out"
        env_patch = {"ENABLE_TOOL_SEARCH": pass_tool_search} if pass_tool_search is not None else {}
        try:
            with mock.patch.dict(os.environ, env_patch, clear=False), \
                    mock.patch("subprocess.Popen", side_effect=fake_popen):
                lib.run_agent(
                    spec, cwd=env.home, prompt="p", skill=None,
                    env=env, out_dir=out_dir, timeout=5,
                )
        finally:
            env.cleanup()
        return captured

    def test_claude_oberth_arms_set_enable_tool_search_false(self) -> None:
        for arm in (models_lib.ARM_OBERTH, models_lib.ARM_OBERTH_ATTN):
            with self.subTest(arm=arm):
                proc_env = self._capture_popen_env(arm=arm)
                self.assertEqual(proc_env.get("ENABLE_TOOL_SEARCH"), "false")

    def test_claude_oberth_respects_explicit_enable_tool_search_override(self) -> None:
        proc_env = self._capture_popen_env(
            arm=models_lib.ARM_OBERTH, pass_tool_search="true",
        )
        self.assertEqual(proc_env.get("ENABLE_TOOL_SEARCH"), "true")

    def test_claude_native_arm_does_not_set_enable_tool_search(self) -> None:
        proc_env = self._capture_popen_env(arm=models_lib.ARM_NATIVE)
        self.assertNotIn("ENABLE_TOOL_SEARCH", proc_env)

    def test_codex_oberth_arm_does_not_set_enable_tool_search(self) -> None:
        proc_env = self._capture_popen_env(arm=models_lib.ARM_OBERTH, agent="codex")
        self.assertNotIn("ENABLE_TOOL_SEARCH", proc_env)


if __name__ == "__main__":
    unittest.main()
