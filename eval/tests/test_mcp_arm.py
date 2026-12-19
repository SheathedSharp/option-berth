"""Unit tests for the oberth-mcp benchmark arm and comparison reporting."""

from __future__ import annotations

import argparse
import json
import os
import stat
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


class MCPArmPredicateTests(unittest.TestCase):
    def test_arm_capabilities_matrix(self) -> None:
        self.assertEqual(len(runner_lib.ARM_DESCRIPTIONS), len(models_lib.ARMS))
        self.assertEqual(len(models_lib.ARMS), 5)

        self.assertTrue(models_lib.arm_has_oberth(models_lib.ARM_OBERTH_MCP))
        self.assertFalse(models_lib.arm_uses_skill(models_lib.ARM_OBERTH_MCP))
        self.assertFalse(models_lib.arm_uses_hooks(models_lib.ARM_OBERTH_MCP))
        self.assertFalse(models_lib.arm_uses_attn(models_lib.ARM_OBERTH_MCP))
        self.assertTrue(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH_MCP))

        self.assertTrue(models_lib.arm_has_oberth(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertFalse(models_lib.arm_uses_skill(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertFalse(models_lib.arm_uses_hooks(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertTrue(models_lib.arm_uses_attn(models_lib.ARM_OBERTH_MCP_ATTN))
        self.assertTrue(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH_MCP_ATTN))

        self.assertFalse(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH))
        self.assertFalse(models_lib.arm_uses_mcp(models_lib.ARM_NATIVE))
        self.assertFalse(models_lib.arm_uses_attn(models_lib.ARM_OBERTH_MCP))
        self.assertTrue(models_lib.arm_uses_attn(models_lib.ARM_OBERTH_ATTN))
        self.assertFalse(models_lib.arm_uses_mcp(models_lib.ARM_OBERTH_ATTN))
        self.assertNotIn("oberth-cli-noskill", models_lib.ARMS)
        self.assertFalse(hasattr(models_lib, "ARM_OBERTH_CLI_NOSKILL"))

    def test_agent_arm_pairs_filters_mcp_capable_providers(self) -> None:
        pairs, skipped = runner_lib.agent_arm_pairs(
            ["claude", "codex", "custom", "reference"],
            [models_lib.ARM_OBERTH_MCP],
        )
        self.assertEqual(
            pairs,
            [
                ("claude", models_lib.ARM_OBERTH_MCP),
                ("codex", models_lib.ARM_OBERTH_MCP),
            ],
        )
        self.assertTrue(any("custom" in note and models_lib.ARM_OBERTH_MCP in note for note in skipped))
        self.assertTrue(any("reference" in note for note in skipped))

    def test_agent_arm_pairs_for_mcp_attention_needs_mcp_not_hooks(self) -> None:
        pairs, skipped = runner_lib.agent_arm_pairs(
            ["claude", "codex", "custom", "reference"],
            [models_lib.ARM_OBERTH_MCP_ATTN],
        )
        self.assertEqual(
            pairs,
            [
                ("claude", models_lib.ARM_OBERTH_MCP_ATTN),
                ("codex", models_lib.ARM_OBERTH_MCP_ATTN),
            ],
        )
        self.assertTrue(
            any("custom" in note and models_lib.ARM_OBERTH_MCP_ATTN in note and "MCP" in note for note in skipped),
            skipped,
        )
        self.assertTrue(any("reference" in note for note in skipped))
        # Hook-only providers still pass the Attention hook gate but fail MCP.
        self.assertFalse(any(
            "delivers triage through a project hook" in note for note in skipped
        ))

    def test_cli_requires_attention_endpoint_for_mcp_attention_arm(self) -> None:
        import contextlib
        import io

        import oberth_eval.cli as cli_lib

        with contextlib.redirect_stderr(io.StringIO()) as err:
            with self.assertRaises(SystemExit) as caught:
                cli_lib.main([
                    "--execute", "--agents", "claude", "--arms", models_lib.ARM_OBERTH_MCP_ATTN,
                    "--scenarios", "plat-cold-stack-boot", "--skip-preflight",
                    "--binary", "/nonexistent/oberth", "--out", "/tmp/unused",
                ])
        self.assertNotEqual(caught.exception.code, 0)
        self.assertIn("--attn-endpoint", err.getvalue())

    def test_cli_records_attn_config_when_mcp_attention_arm_runs(self) -> None:
        import io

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
                    "--arms", models_lib.ARM_OBERTH_MCP_ATTN,
                    "--attn-endpoint", "http://127.0.0.1:9/v1/decisions",
                    "--attn-model", "triage-model",
                    "--repeat", "1", "--binary", str(fake_bin),
                    "--out", str(root / "out"),
                ])
            self.assertEqual(code, 0, stderr.getvalue())
            self.assertEqual(captured, [("missing-artifact", models_lib.ARM_OBERTH_MCP_ATTN)])
            journal = json.loads((root / "out" / "journal.json").read_text(encoding="utf-8"))
            self.assertEqual(
                journal["meta"]["attn"]["endpoint"],
                "http://127.0.0.1:9/v1/decisions",
            )
            self.assertEqual(journal["meta"]["attn"]["model"], "triage-model")


class StageAgentMCPTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.fake_bin = self.root / "fake-oberth"
        self.fake_bin.write_text(
            '''#!/usr/bin/env python3
import json, os, sys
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
            arm=models_lib.ARM_OBERTH_MCP,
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
            self.assertEqual(entry["command"], str(env.mcp_shim_path))
            self.assertEqual(entry["args"], ["mcp", "--worktree", str(self.project.resolve())])
            self.assertNotIn(str(self.fake_bin.resolve()), json.dumps(doc))
            # Project directory must stay completely untouched.
            self.assertEqual(list(self.project.iterdir()), [])
        finally:
            env.cleanup()

    def test_stage_codex_mcp_writes_codex_home_config_toml(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "env-codex", self.fake_bin, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH_MCP,
        )
        try:
            cfg_path, extra_args = lib.stage_agent_mcp(env, "codex", self.project)
            self.assertEqual(cfg_path, env.home / ".codex" / "config.toml")
            self.assertEqual(extra_args, [])
            text = cfg_path.read_text(encoding="utf-8")
            self.assertIn("[mcp_servers.option_berth]", text)
            self.assertIn(f"command = {json.dumps(str(env.mcp_shim_path))}", text)
            self.assertIn("env_vars", text)
            self.assertIn("BERTH_HOME", text)
            self.assertIn("BERTH_RUNTIME_SERVICE_SOCKET", text)
            self.assertIn(str(self.project.resolve()), text)
            self.assertNotIn(str(self.fake_bin.resolve()), text)
            self.assertEqual(list(self.project.iterdir()), [])
        finally:
            env.cleanup()

    def test_stage_unsupported_agent_returns_none(self) -> None:
        env = lib.ScenarioEnv(
            self.root / "env-other", self.fake_bin, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH_MCP,
        )
        try:
            cfg_path, extra_args = lib.stage_agent_mcp(env, "custom", self.project)
            self.assertEqual(cfg_path, None)
            self.assertEqual(extra_args, [])
        finally:
            env.cleanup()


class MCPSandboxIsolationTests(unittest.TestCase):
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

    def _assert_mcp_shim_enforces_cli_isolation(self, *, compiled: bool) -> None:
        import subprocess
        env_patch = {"AGENT_EVAL_FORCE_COMPILED_SHIM": "1"} if compiled else {}
        with mock.patch.dict(os.environ, env_patch, clear=False):
            if not compiled:
                os.environ.pop("AGENT_EVAL_FORCE_COMPILED_SHIM", None)
            env = lib.ScenarioEnv(
                self.root / ("env-compiled" if compiled else "env-python"),
                self.fake_bin,
                self.clean_path,
                arm=models_lib.ARM_OBERTH_MCP,
            )
            try:
                # CLI `oberth` must stay off PATH when the host PATH has none.
                self.assertFalse((env.shim_dir / "oberth").exists())
                self.assertTrue(env.mcp_shim_path.is_file())
                proc_env = env.base_env(shimmed=True)

                # `oberth mcp` via the off-PATH launcher passes through.
                ok = subprocess.run(
                    [str(env.mcp_shim_path), "mcp", "--worktree", str(self.root)],
                    env=proc_env, capture_output=True, text=True, check=False,
                )
                self.assertEqual(ok.returncode, 0, ok.stderr)
                self.assertIn("FAKE_OBERTH:mcp --worktree", ok.stdout)

                # Non-mcp CLI subcommands and help/print-config flags are refused.
                for blocked_argv in (
                    ["status", "--json"],
                    ["up", "--wait"],
                    ["mcp", "--help"],
                    ["mcp", "--print-config=claude"],
                ):
                    bad = subprocess.run(
                        [str(env.mcp_shim_path), *blocked_argv],
                        env=proc_env, capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(bad.returncode, 127, f"expected 127 for {blocked_argv}: {bad.stdout} {bad.stderr}")
                    self.assertIn("command not found", bad.stderr)
                    self.assertNotIn("FAKE_OBERTH", bad.stdout)

                # When a host PATH ships an `oberth` binary, a blocker shadows it.
                decoy_dir = self.root / ("decoy-compiled" if compiled else "decoy-python")
                decoy_dir.mkdir(exist_ok=True)
                decoy = decoy_dir / "oberth"
                decoy.write_text("#!/bin/sh\necho DECOY\n", encoding="utf-8")
                decoy.chmod(0o755)
                shadow_env = lib.ScenarioEnv(
                    self.root / ("env-shadow-compiled" if compiled else "env-shadow-python"),
                    self.fake_bin,
                    str(decoy_dir),
                    arm=models_lib.ARM_OBERTH_MCP,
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

    def test_python_shim_hides_cli_and_allows_only_mcp_server(self) -> None:
        self._assert_mcp_shim_enforces_cli_isolation(compiled=False)

    def test_compiled_eval_shim_hides_cli_and_allows_only_mcp_server(self) -> None:
        self._assert_mcp_shim_enforces_cli_isolation(compiled=True)

    def test_platform_readme_appendix_splits_cli_vs_mcp(self) -> None:
        from oberth_eval.suites import platform_fixture
        cli_text = platform_fixture._oberth_readme_appendix()
        mcp_text = platform_fixture._oberth_mcp_readme_appendix()
        self.assertIn("oberth up --wait --json", cli_text)
        self.assertNotIn("oberth up --wait --json", mcp_text)
        self.assertIn("option-berth", mcp_text)
        self.assertIn("oberth_inspect", mcp_text)

    def test_direct_host_binary_flagged_in_mcp_arm_boundary(self) -> None:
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
        breaches = lib.detect_eval_boundary_breaches(
            trace,
            arm=models_lib.ARM_OBERTH_MCP,
            forbidden_roots=(),
            withheld_binaries=(self.fake_bin,),
        )
        self.assertEqual(len(breaches), 1)
        self.assertEqual(breaches[0]["kind"], "eval_boundary_breach")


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
            models_lib.ARM_OBERTH_MCP,
        ])
        self.assertEqual(
            pairs,
            [
                (models_lib.ARM_OBERTH, models_lib.ARM_NATIVE),
                (models_lib.ARM_OBERTH_MCP, models_lib.ARM_NATIVE),
                (models_lib.ARM_OBERTH_MCP, models_lib.ARM_OBERTH),
            ],
        )
        self.assertFalse(any("noskill" in arm for pair in pairs for arm in pair))

        extended = lib.default_compare_pairs([
            models_lib.ARM_NATIVE,
            models_lib.ARM_OBERTH_MCP,
            models_lib.ARM_OBERTH_MCP_ATTN,
        ])
        self.assertEqual(
            extended,
            [
                (models_lib.ARM_OBERTH_MCP, models_lib.ARM_NATIVE),
                (models_lib.ARM_OBERTH_MCP_ATTN, models_lib.ARM_OBERTH_MCP),
                (models_lib.ARM_OBERTH_MCP_ATTN, models_lib.ARM_NATIVE),
            ],
        )

        runs = [
            {
                "scenario": "plat-cold-stack-boot",
                "agent": "claude",
                "arm": models_lib.ARM_OBERTH_MCP,
                "repeat": 1,
                "status": "ok",
                "completed": True,
                "steps": 5,
                "steps_source": "agent-events",
                "command_steps": 1,
                "oberth_calls": 4,
                "oberth_output_bytes": 1800,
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
                    "cli_oberth_calls": 0,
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
                "arms": [models_lib.ARM_OBERTH_MCP],
                "repeat": 1,
                "scenarios": ["plat-cold-stack-boot"],
                "extra_notes": [],
            },
            runs,
        )
        md = lib.render_markdown(payload)
        self.assertIn("## MCP telemetry", md)
        self.assertIn("oberth_inspect:2, oberth_up:2", md)

    def test_execute_run_mcp_arm_skips_skill_and_hooks_and_counts_mcp_tools(self) -> None:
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
                # Simulate MCP server launch + streamed wire bytes (even if killed before exit)
                # plus final 0-byte exit marker recorded by shim.
                env.actions_log.parent.mkdir(parents=True, exist_ok=True)
                env.actions_log.write_text(
                    json.dumps({"cmd": "oberth", "argv": ["mcp", "--worktree", str(cwd)]}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 400, "stream": True}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 377, "stream": True}) + "\n"
                    + json.dumps({"cmd": "oberth.result", "argv": ["mcp", "--worktree", str(cwd)], "bytes": 0, "exit": 0}) + "\n",
                    encoding="utf-8",
                )
                return models_lib.AgentResult(
                    exit_code=0, timed_out=False, duration_s=1.0,
                    stdout_path=stdout_path, stderr_path=stderr_path,
                    steps=1, steps_source="agent-events", final_message="done",
                )

            scenario = smoke_suites.Scenario(
                id="mcp-unit",
                title="MCP unit",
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
            with mock.patch.object(lib.ScenarioEnv, "start_runtime_service"), \
                    mock.patch.object(lib.ScenarioEnv, "status", return_value=(mock.Mock(returncode=0), {"worktree": {"name": "p", "services": []}})), \
                    mock.patch.object(runner_lib, "stage_agent_hooks") as mock_hooks, \
                    mock.patch.object(runner_lib, "stage_skill") as mock_skill, \
                    mock.patch.object(runner_lib, "stage_agent_mcp", return_value=(root / "mcp.json", ["--mcp-config", str(root / "mcp.json"), "--strict-mcp-config"])), \
                    mock.patch.object(runner_lib, "run_agent", side_effect=fake_run_agent):
                rec = runner_lib.execute_run(
                    scenario, "claude", lib.AGENTS["claude"], 1,
                    arm=models_lib.ARM_OBERTH_MCP, out_root=out_root,
                    binary=fake_bin, skill=root / "unused-skill",
                    args=args, build={"sha256": "deadbeef"}, extras=["--model", "test"],
                )
            mock_hooks.assert_not_called()
            mock_skill.assert_not_called()
            self.assertIsNone(seen_call["skill"])
            self.assertIn("--strict-mcp-config", seen_call["extras"])
            self.assertEqual(rec["status"], "ok")
            self.assertEqual(rec["command_steps"], 0)
            self.assertEqual(rec["oberth_calls"], 1)
            self.assertEqual(rec["oberth_output_bytes"], 777)
            self.assertEqual(rec["mcp"]["mcp_calls"], 1)
            self.assertEqual(rec["mcp"]["cli_oberth_calls"], 0)
            self.assertEqual(rec["mcp"]["mcp_wire_bytes"], 777)

    def test_execute_run_mcp_attention_arm_collects_hooks_telemetry_without_vendor_hooks(self) -> None:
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
                id="mcp-attn-unit",
                title="MCP attention unit",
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
            with mock.patch.object(lib.ScenarioEnv, "start_runtime_service"), \
                    mock.patch.object(lib.ScenarioEnv, "status", return_value=(mock.Mock(returncode=0), {"worktree": {"name": "p", "services": []}})), \
                    mock.patch.object(runner_lib, "stage_attn_config", return_value=root / "attn.json") as mock_attn, \
                    mock.patch.object(runner_lib, "stage_agent_hooks") as mock_hooks, \
                    mock.patch.object(runner_lib, "stage_skill") as mock_skill, \
                    mock.patch.object(runner_lib, "stage_agent_mcp", return_value=(root / "mcp.json", ["--mcp-config", str(root / "mcp.json"), "--strict-mcp-config"])), \
                    mock.patch.object(runner_lib, "collect_attn_and_hook_telemetry", return_value=telemetry) as mock_tel, \
                    mock.patch.object(runner_lib, "run_agent", side_effect=fake_run_agent):
                rec = runner_lib.execute_run(
                    scenario, "claude", lib.AGENTS["claude"], 1,
                    arm=models_lib.ARM_OBERTH_MCP_ATTN, out_root=out_root,
                    binary=fake_bin, skill=root / "unused-skill",
                    args=args, build={"sha256": "deadbeef"}, extras=[],
                )
            mock_attn.assert_called_once()
            mock_hooks.assert_not_called()
            mock_skill.assert_not_called()
            mock_tel.assert_called_once()
            self.assertIsNone(seen_call["skill"])
            self.assertIn("--strict-mcp-config", seen_call["extras"])
            self.assertEqual(rec["hooks"], telemetry)
            self.assertEqual(rec["status"], "ok")

    def test_mcp_attn_telemetry_reports_hooks_not_staged(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake_bin = root / "oberth"
            fake_bin.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            mcp_env = lib.ScenarioEnv(
                root / "env-mcp-attn", fake_bin, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH_MCP_ATTN,
            )
            hook_env = lib.ScenarioEnv(
                root / "env-hook-attn", fake_bin, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH_ATTN,
            )
            try:
                with mock.patch("oberth_eval.agents._note_counters"), \
                        mock.patch("oberth_eval.agents._triage_counters"):
                    mcp_tel = lib.collect_attn_and_hook_telemetry(mcp_env, "claude", root)
                    hook_tel = lib.collect_attn_and_hook_telemetry(hook_env, "claude", root)
                self.assertFalse(mcp_tel["staged"])
                self.assertTrue(hook_tel["staged"])
            finally:
                mcp_env.cleanup()
                hook_env.cleanup()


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

        oberth, _ = self._fixture_readme(models_lib.ARM_OBERTH)
        self.assertIn("## Runtime workflow", oberth)
        self.assertIn("oberth up --wait --json", oberth)

        mcp, _ = self._fixture_readme(models_lib.ARM_OBERTH_MCP)
        self.assertIn("## Runtime workflow", mcp)
        self.assertIn("oberth_inspect", mcp)
        self.assertNotIn("oberth up --wait --json", mcp)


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

    def test_claude_mcp_arm_sets_enable_tool_search_false(self) -> None:
        proc_env = self._capture_popen_env(arm=models_lib.ARM_OBERTH_MCP)
        self.assertEqual(proc_env.get("ENABLE_TOOL_SEARCH"), "false")

    def test_claude_mcp_respects_explicit_enable_tool_search_override(self) -> None:
        proc_env = self._capture_popen_env(
            arm=models_lib.ARM_OBERTH_MCP, pass_tool_search="true",
        )
        self.assertEqual(proc_env.get("ENABLE_TOOL_SEARCH"), "true")

    def test_claude_oberth_arm_does_not_set_enable_tool_search(self) -> None:
        proc_env = self._capture_popen_env(arm=models_lib.ARM_OBERTH)
        self.assertNotIn("ENABLE_TOOL_SEARCH", proc_env)

    def test_codex_mcp_arm_does_not_set_enable_tool_search(self) -> None:
        proc_env = self._capture_popen_env(arm=models_lib.ARM_OBERTH_MCP, agent="codex")
        self.assertNotIn("ENABLE_TOOL_SEARCH", proc_env)


if __name__ == "__main__":
    unittest.main()
