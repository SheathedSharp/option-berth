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


if __name__ == "__main__":
    unittest.main()
