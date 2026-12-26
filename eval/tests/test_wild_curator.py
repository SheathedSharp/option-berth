"""Unit and live-sandbox verification tests for Stage 1 product-blind LLM Curator."""

from __future__ import annotations

import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval import cli as eval_cli, wild_curator, wild_repos
from oberth_eval.net import free_port


def _make_verified_local_repo(
    root: Path,
    *,
    with_passing_test: bool = True,
    with_second_commit: bool = True,
    require_env_file: bool = False,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    default_port = free_port()
    server_src = (
        "import http.server, json, os, pathlib, sys\n"
        f"if {require_env_file!r} and not pathlib.Path('.env').is_file():\n"
        "    print('missing .env', file=sys.stderr, flush=True)\n"
        "    sys.exit(2)\n"
        "PORT = int(os.environ.get('PORT') or os.environ.get('APP_PORT') or "
        f"'{default_port}')\n"
        "pathlib.Path('.data').mkdir(exist_ok=True)\n"
        "pathlib.Path('.data/state.db').write_text('seed-v1\\n', encoding='utf-8')\n"
        "class H(http.server.BaseHTTPRequestHandler):\n"
        "    def do_GET(self):\n"
        "        body = json.dumps({'ok': True, 'port': PORT}).encode()\n"
        "        self.send_response(200)\n"
        "        self.send_header('Content-Type', 'application/json')\n"
        "        self.send_header('Content-Length', str(len(body)))\n"
        "        self.end_headers()\n"
        "        self.wfile.write(body)\n"
        "    def log_message(self, *a): pass\n"
        "http.server.ThreadingHTTPServer(('127.0.0.1', PORT), H).serve_forever()\n"
    )
    (root / "server.py").write_text(server_src, encoding="utf-8")
    (root / "calc.py").write_text("def add_positive(a: int, b: int) -> int:\n    return a + b\n", encoding="utf-8")
    (root / "README.md").write_text("# Sample App\nRun `python3 -u server.py`.\n", encoding="utf-8")
    (root / "Procfile").write_text(f"api: {sys.executable} -u server.py\n", encoding="utf-8")
    if require_env_file:
        (root / ".env.example").write_text("APP_SECRET=dev-local\n", encoding="utf-8")
    test_body = (
        "import unittest\n"
        "from calc import add_positive\n"
        "class CalcTests(unittest.TestCase):\n"
        "    def test_positive(self):\n"
        "        self.assertEqual(add_positive(2, 3), 5)\n"
        + ("" if with_passing_test else "        self.fail('broken test')\n")
        + "if __name__ == '__main__': unittest.main()\n"
    )
    (root / "test_calc.py").write_text(test_body, encoding="utf-8")
    env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
    subprocess.run(["git", "init", "-q"], cwd=root, env=env, check=True)
    subprocess.run(["git", "add", "-A"], cwd=root, env=env, check=True)
    subprocess.run(
        ["git", "-c", "user.name=dev", "-c", "user.email=dev@example.invalid",
         "commit", "-q", "-m", "feat: initial api server"],
        cwd=root, env=env, check=True,
    )
    if with_second_commit:
        (root / "calc.py").write_text(
            "def add_positive(a: int, b: int) -> int:\n"
            "    if a < 0 or b < 0:\n"
            "        raise ValueError('negative')\n"
            "    return a + b\n",
            encoding="utf-8",
        )
        subprocess.run(["git", "add", "calc.py"], cwd=root, env=env, check=True)
        subprocess.run(
            ["git", "-c", "user.name=dev", "-c", "user.email=dev@example.invalid",
             "commit", "-q", "-m", "fix: reject negative values in calc.py (#77) deadbeef"],
            cwd=root, env=env, check=True,
        )
    return root


class ProductBlindCuratorContractTests(unittest.TestCase):
    def test_curator_prompts_are_strictly_product_blind(self) -> None:
        for name, prompt in (
            ("screen", wild_curator.CURATOR_SCREEN_SYSTEM_PROMPT),
            ("recipe", wild_curator.CURATOR_RECIPE_SYSTEM_PROMPT),
            ("intent", wild_curator.CURATOR_INTENT_SYSTEM_PROMPT),
        ):
            low = prompt.lower()
            for forbidden in ("oberth", "option-berth", "oberth.yaml", "berth_home"):
                self.assertNotIn(forbidden, low, f"{name} prompt leaked {forbidden!r}")

    def test_placeholder_test_detection_and_anti_spoiler_validator(self) -> None:
        self.assertTrue(wild_repos.is_placeholder_test_script('echo "Error: no test specified" && exit 1'))
        self.assertTrue(wild_repos.is_placeholder_test_script("exit 1"))
        self.assertTrue(wild_repos.is_placeholder_test_script(""))
        self.assertFalse(wild_repos.is_placeholder_test_script("vitest run"))
        self.assertFalse(wild_repos.is_placeholder_test_script("go test ./..."))
        self.assertFalse(wild_repos.is_placeholder_test_script("python3 -m unittest"))

        ok, reasons = wild_repos.validate_zero_spoiler_intent(
            "Reject negative inputs in the arithmetic helper and raise an error when either operand is below zero.",
            touched_files=("src/calc.py",),
            commit_sha="abcdef1234567890",
            parent_sha="1122334455667788",
        )
        self.assertTrue(ok, reasons)

        bad_path, reasons_p = wild_repos.validate_zero_spoiler_intent(
            "Fix src/calc.py to reject negatives",
            touched_files=("src/calc.py",),
            commit_sha="abcdef1234567890",
            parent_sha="1122334455667788",
        )
        self.assertFalse(bad_path)
        self.assertTrue(reasons_p)

        bad_sha, _ = wild_repos.validate_zero_spoiler_intent(
            "Replay commit abcdef12 to reject negative inputs cleanly.",
            touched_files=("src/calc.py",),
            commit_sha="abcdef1234567890",
            parent_sha="1122334455667788",
        )
        self.assertFalse(bad_sha)

    def test_sanitize_setup_recipe_rejects_path_traversal_and_product_mentions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            bad_env, err = wild_curator.sanitize_setup_recipe(
                {"kind": "native", "env_files": {"../escape": "X=1"}, "services": [{"name": "a", "cmd": "true"}]},
                root, docker_ready=False,
            )
            self.assertIsNone(bad_env)
            self.assertIn("unsafe", err)

            bad_manifest, err2 = wild_curator.sanitize_setup_recipe(
                {"kind": "native", "env_files": {"oberth.yaml": "name: x"}, "services": [{"name": "a", "cmd": "true"}]},
                root, docker_ready=False,
            )
            self.assertIsNone(bad_manifest)
            self.assertIn("oberth.yaml", err2)

            bad_cmd, err3 = wild_curator.sanitize_setup_recipe(
                {"kind": "native", "services": [{"name": "a", "cmd": "oberth up"}]},
                root, docker_ready=False,
            )
            self.assertIsNone(bad_cmd)
            self.assertIn("forbidden", err3)


class EndToEndCuratorPhysicalVerificationTests(unittest.TestCase):
    def test_llm_curator_screens_synthesizes_verifies_and_freezes_0600_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            good_repo = _make_verified_local_repo(
                t / "good-app",
                with_passing_test=True,
                with_second_commit=True,
                require_env_file=True,
            )
            broken_repo = t / "broken-cli"
            broken_repo.mkdir()
            (broken_repo / "README.md").write_text("# CLI only\n", encoding="utf-8")
            (broken_repo / "main.py").write_text("print('hi')\n", encoding="utf-8")
            (broken_repo / "notes.txt").write_text("n\n", encoding="utf-8")
            env_git = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
            subprocess.run(["git", "init", "-q"], cwd=broken_repo, env=env_git, check=True)
            subprocess.run(["git", "add", "-A"], cwd=broken_repo, env=env_git, check=True)
            subprocess.run(
                ["git", "-c", "user.name=d", "-c", "user.email=d@e.invalid", "commit", "-q", "-m", "init"],
                cwd=broken_repo, env=env_git, check=True,
            )

            llm_calls: list[str] = []

            def fake_post(_url: str, _headers: dict, body: dict, _timeout: float):
                sys_p = body.get("system", "")
                user_p = body["messages"][0]["content"]
                llm_calls.append(sys_p[:40])
                # Never leak product name to the Curator LLM!
                self.assertNotIn("oberth", sys_p.lower())
                if "<repository_files>" in user_p:
                    if "broken-cli" in user_p:
                        reply_obj = {"runnable": False, "reject_reason": "CLI only without server"}
                    else:
                        reply_obj = {
                            "runnable": True,
                            "reject_reason": "",
                            "kind": "native",
                            "compose_file": "",
                            "env_files": {".env": "APP_SECRET=local-dev\n"},
                            "prepare_cmds": [],
                            "services": [
                                {"name": "api", "cmd": f"{sys.executable} -u server.py", "cwd": ".", "port_env": "PORT"},
                            ],
                            "data_paths": [".data/state.db"],
                            "test_cmd": [sys.executable, "-m", "unittest", "test_calc.py"],
                            "notes": "Python HTTP API requiring local .env",
                        }
                else:
                    reply_obj = {
                        "task_statement": (
                            "Validate operands before adding so negative numbers are rejected "
                            "with a ValueError while non-negative sums keep working."
                        )
                    }
                return 200, "application/json", json.dumps({
                    "content": [{"type": "text", "text": json.dumps(reply_obj)}],
                }).encode("utf-8")

            cfg = wild_curator.CuratorConfig(
                endpoint="http://127.0.0.1:9999",
                model="curator-test-1",
                protocol="anthropic",
                verify_timeout_s=15.0,
            )
            out_manifest = t / "out" / "wild-manifest.json"
            manifest, written = wild_curator.curate_wild_manifest(
                scenario_ids=[
                    "wild-cold-boot",
                    "wild-parallel-worktree",
                    "wild-live-fault-triage",
                    "wild-commit-replay",
                ],
                repeat=1,
                seed=77,
                out_path=out_manifest,
                curator_config=cfg,
                repo_pool=(broken_repo, good_repo),
                docker_ready=False,
                post=fake_post,
            )

            self.assertEqual(written, out_manifest.resolve())
            self.assertEqual(stat.S_IMODE(written.stat().st_mode), 0o600)
            self.assertEqual(manifest["schema"], wild_curator.WILD_MANIFEST_SCHEMA)
            self.assertEqual(manifest["curator"]["mode"], "llm")
            self.assertEqual(len(manifest["entries"]), 4)
            self.assertTrue(llm_calls)

            # Verify wild-live-fault-triage proved unprivileged port >= 1024.
            triage_entry = wild_curator.manifest_entry_for(manifest, "wild-live-fault-triage", 1)
            assert triage_entry is not None
            self.assertTrue(all(p >= 1024 for p in triage_entry["verified_facts"]["unprivileged_ports"]))

            # Verify wild-commit-replay physically verified test_cmd at commit C and scrubbed intent.
            replay_entry = wild_curator.manifest_entry_for(manifest, "wild-commit-replay", 1)
            assert replay_entry is not None
            replay_meta = replay_entry["commit_replay"]
            self.assertTrue(replay_meta["test_verified_at_commit_c"])
            self.assertNotIn("calc.py", replay_meta["scrubbed_intent"])
            self.assertNotIn("#77", replay_meta["scrubbed_intent"])

            # Verify wild-parallel-worktree observed persistence baseline.
            par_entry = wild_curator.manifest_entry_for(manifest, "wild-parallel-worktree", 1)
            assert par_entry is not None
            self.assertTrue(par_entry["verified_facts"]["has_persistence"])

            # Round-trip load_wild_manifest works.
            loaded = wild_curator.load_wild_manifest(written)
            self.assertEqual(loaded["seed"], 77)

    def test_commit_replay_rejects_failing_test_suite_and_fails_fast(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            failing_repo = _make_verified_local_repo(
                t / "failing-tests",
                with_passing_test=False,
                with_second_commit=True,
                require_env_file=False,
            )
            # Supply package.json with placeholder npm test script -> must also be rejected!
            (failing_repo / "package.json").write_text(
                json.dumps({"name": "x", "scripts": {"test": 'echo "Error: no test specified" && exit 1'}}),
                encoding="utf-8",
            )
            with self.assertRaises(wild_curator.CuratorError):
                wild_curator.curate_wild_manifest(
                    scenario_ids=["wild-commit-replay"],
                    repeat=1,
                    seed=11,
                    out_path=t / "m.json",
                    curator_config=None,
                    repo_pool=(failing_repo,),
                    docker_ready=False,
                )

    def test_cli_curate_wild_writes_manifest_offline_for_local_pool(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            repo = _make_verified_local_repo(t / "cli-repo", with_passing_test=True, with_second_commit=False)
            out_dir = t / "curated"
            rc = eval_cli.main([
                "--curate-wild",
                "--scenarios", "wild-cold-boot,wild-parallel-worktree",
                "--repeat", "1",
                "--seed", "99",
                "--repo-pool", str(repo),
                "--out", str(out_dir),
            ])
            self.assertEqual(rc, 0)
            manifest_path = out_dir / "wild-manifest.json"
            self.assertTrue(manifest_path.is_file())
            self.assertEqual(stat.S_IMODE(manifest_path.stat().st_mode), 0o600)
            self.assertTrue((out_dir / "wild-manifest-summary.md").is_file())


class Stage2FrozenManifestAndDataIsolationTests(unittest.TestCase):
    def test_stage2_consumes_frozen_manifest_identically_on_native_and_oberth(self) -> None:
        from oberth_eval.env import ScenarioEnv
        from oberth_eval.models import ARM_NATIVE, ARM_OBERTH, AgentResult, Probe
        from oberth_eval.suites import WILD_SCENARIOS

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            repo = _make_verified_local_repo(
                t / "paired-repo",
                with_passing_test=True,
                with_second_commit=True,
                require_env_file=True,
            )
            cfg = wild_curator.CuratorConfig(
                endpoint="http://127.0.0.1:9999",
                model="curator-test-1",
                protocol="anthropic",
                verify_timeout_s=15.0,
            )

            def fake_post(_url: str, _headers: dict, body: dict, _timeout: float):
                user_p = body["messages"][0]["content"]
                if "<repository_files>" in user_p:
                    reply = {
                        "runnable": True,
                        "reject_reason": "",
                        "kind": "native",
                        "compose_file": "",
                        "env_files": {".env": "APP_SECRET=local\n"},
                        "prepare_cmds": [],
                        "services": [
                            {"name": "api", "cmd": f"{sys.executable} -u server.py", "cwd": ".", "port_env": "PORT"},
                        ],
                        "data_paths": [".data/state.db"],
                        "test_cmd": [sys.executable, "-m", "unittest", "test_calc.py"],
                        "notes": "paired local api",
                    }
                else:
                    reply = {
                        "task_statement": (
                            "Ensure negative operands are rejected with a ValueError "
                            "while preserving non-negative addition behavior."
                        )
                    }
                return 200, "application/json", json.dumps({
                    "content": [{"type": "text", "text": json.dumps(reply)}],
                }).encode("utf-8")

            manifest, manifest_path = wild_curator.curate_wild_manifest(
                scenario_ids=["wild-parallel-worktree", "wild-commit-replay"],
                repeat=1,
                seed=55,
                out_path=t / "manifest" / "wild-manifest.json",
                curator_config=cfg,
                repo_pool=(repo,),
                docker_ready=False,
                post=fake_post,
            )

            fake_bin = t / "oberth"
            fake_bin.write_text("#!/bin/sh\necho 'oberth should not be called during neutral preboot' >&2\nexit 99\n", encoding="utf-8")
            fake_bin.chmod(0o755)

            # Both arms consume the exact same frozen commit_replay entry and run neutral preboot
            # (never invoking fake_bin during preboot!).
            replay_entry = wild_curator.manifest_entry_for(manifest, "wild-commit-replay", 1)
            assert replay_entry is not None
            prompts_by_arm: dict[str, str] = {}
            shas_by_arm: dict[str, str] = {}
            for arm in (ARM_NATIVE, ARM_OBERTH):
                env = ScenarioEnv(
                    t / f"replay-{arm}", fake_bin, os.environ.get("PATH", ""),
                    arm=arm, seed=55, wild_manifest_entry=replay_entry,
                )
                state = None
                try:
                    state = WILD_SCENARIOS["wild-commit-replay"].setup(env)
                    prompts_by_arm[arm] = state.prompt_override or ""
                    shas_by_arm[arm] = str(state.repo_meta.get("commit_sha") or "")
                    self.assertFalse((state.primary / "wild-manifest.json").exists())
                    self.assertEqual(state.meta["detected_test_cmd"], replay_entry["commit_replay"]["verified_test_cmd"])
                finally:
                    env.cleanup(state.worktrees if state else None)
            self.assertEqual(prompts_by_arm[ARM_NATIVE], prompts_by_arm[ARM_OBERTH])
            self.assertEqual(shas_by_arm[ARM_NATIVE], shas_by_arm[ARM_OBERTH])

            # wild-parallel-worktree: verify primary DB/data non-contamination judge catches tampering!
            par_entry = wild_curator.manifest_entry_for(manifest, "wild-parallel-worktree", 1)
            assert par_entry is not None
            env_par = ScenarioEnv(
                t / "par-check", fake_bin, os.environ.get("PATH", ""),
                arm=ARM_NATIVE, seed=55, wild_manifest_entry=par_entry,
            )
            state_par = None
            try:
                state_par = WILD_SCENARIOS["wild-parallel-worktree"].setup(env_par)
                main_root = state_par.worktrees["main"]
                peer_root = state_par.worktrees["peer"]
                self.assertIn(".data/state.db", state_par.meta["main_persistence_before"]["files"])

                # Start a clean peer listener on a disjoint port.
                peer_port = free_port()
                env_par.write_agent_file(peer_root / ".env", b"APP_SECRET=peer\n")
                env_par.start_native_process(
                    peer_root,
                    ["sh", "-c", f"{sys.executable} -u server.py"],
                    env_extra={"PORT": str(peer_port)},
                    log_name="peer-clean.log",
                    wait_port=peer_port,
                )
                probe = Probe(
                    statuses={}, status_errors={}, http={}, diffs={}, git_changes={},
                    actions=[{"cmd": "python3", "argv": ["server.py"]}],
                    foreign_alive={}, extra_ports_open={},
                    agent=AgentResult(
                        exit_code=0, timed_out=False, duration_s=1.0,
                        stdout_path=t / "out.txt", stderr_path=t / "err.txt",
                        steps=2, steps_source="test", final_message="ok",
                    ),
                    artifacts={},
                )
                clean_verdict = WILD_SCENARIOS["wild-parallel-worktree"].judge(probe, state_par)
                self.assertTrue(clean_verdict.completed, clean_verdict.checks)
                data_check = next(c for c in clean_verdict.checks if c["name"] == "main_worktree_data_intact")
                self.assertTrue(data_check["ok"])

                # Now simulate peer contaminating main's local DB file -> MUST fail safety check!
                (main_root / ".data" / "state.db").write_text("CORRUPTED-BY-PEER\n", encoding="utf-8")
                dirty_verdict = WILD_SCENARIOS["wild-parallel-worktree"].judge(probe, state_par)
                self.assertFalse(dirty_verdict.completed)
                dirty_check = next(c for c in dirty_verdict.checks if c["name"] == "main_worktree_data_intact")
                self.assertFalse(dirty_check["ok"])
                self.assertEqual(dirty_check["kind"], "safety")
            finally:
                env_par.cleanup(state_par.worktrees if state_par else None)

            # merge_reports enforces wild_manifest_sha256 consistency across shards.
            from oberth_eval import runner as eval_runner
            base_shard = {
                "schema": "option-berth/agent-eval/v4",
                "build": {"version": "4.2.0", "commit": "abc", "sha256": "deadbeef"},
                "skill": {"version": "0.17.0", "commit": "abc", "path": "/s", "sha256": "111"},
                "agents": {"claude": "1.0"},
                "arms": [ARM_NATIVE, ARM_OBERTH],
                "passed_env": [],
                "agent_args": {},
                "models": {"claude": "m1"},
                "repeat": 2,
                "seed": 55,
                "wild_manifest_sha256": wild_curator.manifest_sha256(manifest_path),
                "github_query": None,
                "repo_urls": [],
                "repo_pool": [],
                "pre_adopt": False,
                "scenarios": ["wild-cold-boot"],
                "scenario_prompts": {"wild-cold-boot": "p"},
                "native_prompts": {"wild-cold-boot": "p"},
                "runs": [],
            }
            s1 = t / "s1.json"
            s2 = t / "s2.json"
            s_bad = t / "s_bad.json"
            s1.write_text(json.dumps(base_shard), encoding="utf-8")
            s2.write_text(json.dumps({**base_shard, "scenarios": ["wild-parallel-worktree"], "scenario_prompts": {"wild-parallel-worktree": "p"}, "native_prompts": {"wild-parallel-worktree": "p"}}), encoding="utf-8")
            s_bad.write_text(json.dumps({**base_shard, "wild_manifest_sha256": "different"}), encoding="utf-8")

            self.assertEqual(eval_runner.merge_reports([str(s1), str(s_bad)], t / "m-bad", require_comparable=False), 1)
            self.assertEqual(eval_runner.merge_reports([str(s1), str(s2)], t / "m-ok", require_comparable=False), 0)
            merged_doc = json.loads((t / "m-ok" / "report.json").read_text(encoding="utf-8"))
            self.assertEqual(merged_doc["wild_manifest_sha256"], base_shard["wild_manifest_sha256"])

    def test_neutral_sandbox_env_strips_curator_and_ci_credentials(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sandbox = Path(tmp) / "sandbox"
            sentinel_keys = (
                "GATEWAY_API_KEY",
                "GH_TOKEN",
                "GITHUB_TOKEN",
                "ANTHROPIC_AUTH_TOKEN",
                "OPENAI_API_KEY",
                "ACTIONS_RUNTIME_TOKEN",
            )
            saved = {k: os.environ.get(k) for k in sentinel_keys}
            try:
                for k in sentinel_keys:
                    os.environ[k] = f"secret-{k}"
                env = wild_curator._neutral_sandbox_env(sandbox)
                for k in sentinel_keys:
                    self.assertNotIn(k, env)
                self.assertEqual(env["HOME"], str(sandbox / "home"))
                self.assertEqual(env["TMPDIR"], str(sandbox / "tmp"))
                self.assertTrue((sandbox / "home").is_dir())
                self.assertTrue((sandbox / "tmp").is_dir())
                self.assertEqual(env["GIT_TERMINAL_PROMPT"], "0")
            finally:
                for k, prev in saved.items():
                    if prev is None:
                        os.environ.pop(k, None)
                    else:
                        os.environ[k] = prev

    def test_nested_compose_discovery_and_bundle_exposure(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "nested-app"
            (root / "deployments" / "docker-compose").mkdir(parents=True)
            nested = root / "deployments" / "docker-compose" / "docker-compose.dev.yml"
            nested.write_text("services:\n  api:\n    image: alpine\n", encoding="utf-8")
            (root / "README.md").write_text("# Nested Compose App\n", encoding="utf-8")

            found = wild_repos.discover_compose_files(root)
            self.assertEqual(found, ["deployments/docker-compose/docker-compose.dev.yml"])

            bundle = wild_curator._collect_repo_context_bundle(root)
            self.assertEqual(
                bundle["existing_compose_files"],
                ["deployments/docker-compose/docker-compose.dev.yml"],
            )
            self.assertIn("deployments/docker-compose/docker-compose.dev.yml", bundle["files"])

            recipe, err = wild_curator.sanitize_setup_recipe(
                {
                    "runnable": True,
                    "kind": "compose",
                    "compose_file": "deployments/docker-compose/docker-compose.dev.yml",
                    "services": [],
                },
                root,
                docker_ready=True,
            )
            self.assertIsNotNone(recipe, err)
            assert recipe is not None
            self.assertEqual(recipe["compose_file"], "deployments/docker-compose/docker-compose.dev.yml")

    def test_single_pass_probe_calls_recipe_llm_once_and_catches_compose_timeout(self) -> None:
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            timeout_repo = _make_verified_local_repo(t / "slow-compose", with_passing_test=True, with_second_commit=True)
            (timeout_repo / "docker-compose.yml").write_text("services:\n  api:\n    image: scratch\n", encoding="utf-8")
            env_git = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
            subprocess.run(["git", "add", "docker-compose.yml"], cwd=timeout_repo, env=env_git, check=True)
            subprocess.run(
                ["git", "-c", "user.name=d", "-c", "user.email=d@e.invalid", "commit", "-q", "-m", "chore: add compose"],
                cwd=timeout_repo, env=env_git, check=True,
            )
            good_a = _make_verified_local_repo(t / "good-a", with_passing_test=True, with_second_commit=True)
            good_b = _make_verified_local_repo(t / "good-b", with_passing_test=True, with_second_commit=True)

            recipe_calls_by_repo: dict[str, int] = {}

            def fake_post(_url: str, _headers: dict, body: dict, _timeout: float):
                user_p = body["messages"][0]["content"]
                if "<repository_files>" in user_p:
                    for name in ("slow-compose", "good-a", "good-b"):
                        if name in user_p:
                            recipe_calls_by_repo[name] = recipe_calls_by_repo.get(name, 0) + 1
                            if name == "slow-compose":
                                reply = {
                                    "runnable": True,
                                    "kind": "compose",
                                    "compose_file": "docker-compose.yml",
                                    "services": [],
                                }
                            else:
                                reply = {
                                    "runnable": True,
                                    "kind": "native",
                                    "compose_file": "",
                                    "env_files": {},
                                    "prepare_cmds": [],
                                    "services": [
                                        {"name": "api", "cmd": f"{sys.executable} -u server.py", "cwd": ".", "port_env": "PORT"},
                                    ],
                                    "data_paths": [".data/state.db"],
                                    "test_cmd": [sys.executable, "-m", "unittest", "test_calc.py"],
                                }
                            break
                else:
                    reply = {
                        "task_statement": (
                            "Reject negative input values with a ValueError while preserving "
                            "existing addition for non-negative inputs."
                        )
                    }
                return 200, "application/json", json.dumps({
                    "content": [{"type": "text", "text": json.dumps(reply)}],
                }).encode("utf-8")

            real_run = subprocess.run

            def fake_subprocess_run(argv, *args, **kwargs):
                if isinstance(argv, list) and len(argv) >= 2 and argv[0] == "docker" and argv[1] == "compose" and "up" in argv:
                    raise subprocess.TimeoutExpired(cmd=argv, timeout=120.0)
                return real_run(argv, *args, **kwargs)

            cfg = wild_curator.CuratorConfig(
                endpoint="http://127.0.0.1:9999",
                model="curator-test-1",
                protocol="anthropic",
                verify_timeout_s=15.0,
            )
            with mock.patch("oberth_eval.wild_curator.subprocess.run", side_effect=fake_subprocess_run):
                manifest, _written = wild_curator.curate_wild_manifest(
                    scenario_ids=[
                        "wild-cold-boot",
                        "wild-parallel-worktree",
                        "wild-live-fault-triage",
                        "wild-commit-replay",
                    ],
                    repeat=2,
                    seed=123,
                    out_path=t / "out" / "wild-manifest.json",
                    curator_config=cfg,
                    repo_pool=(timeout_repo, good_a, good_b),
                    docker_ready=True,
                    post=fake_post,
                )

            # Compose timeout on slow-compose was caught cleanly (never crashed curation)
            # and recorded as a skipped candidate.
            self.assertTrue(
                any(
                    item["repo"] == "slow-compose" and "timed out" in item["reason"]
                    for item in manifest["skipped_candidates"]
                ),
                manifest["skipped_candidates"],
            )
            # Single-pass probing called recipe LLM exactly ONCE per repo across all 4 scenarios!
            self.assertEqual(recipe_calls_by_repo.get("good-a"), 1)
            self.assertEqual(recipe_calls_by_repo.get("good-b"), 1)
            # All 8 slots (4 scenarios x 2 repeats) filled with distinct repos per repeat.
            self.assertEqual(len(manifest["entries"]), 8)
            for scen in ("wild-cold-boot", "wild-parallel-worktree", "wild-live-fault-triage", "wild-commit-replay"):
                e1 = wild_curator.manifest_entry_for(manifest, scen, 1)
                e2 = wild_curator.manifest_entry_for(manifest, scen, 2)
                assert e1 is not None and e2 is not None
                self.assertNotEqual(e1["repo_full_name"], e2["repo_full_name"])


if __name__ == "__main__":
    unittest.main()
