"""Cross-platform unit tests for Linux namespace sandbox helpers."""

from __future__ import annotations

import json
import os
import socket
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval.sandbox import (  # noqa: E402
    SANDBOX_SHIM_DIR,
    SANDBOX_SOCK_PATH,
    LinuxNamespaceSandbox,
    filter_mask_dirs,
    filter_mask_files,
    linux_namespaces_available,
    load_compiled_sandbox_init_path,
)
from oberth_eval.shims import _ActionSink  # noqa: E402


class SandboxHelperTests(unittest.TestCase):
    def test_linux_namespaces_available_honors_disable_flag(self) -> None:
        with mock.patch.dict(os.environ, {"AGENT_EVAL_DISABLE_NAMESPACES": "1"}):
            linux_namespaces_available.cache_clear()
            try:
                self.assertFalse(linux_namespaces_available())
            finally:
                linux_namespaces_available.cache_clear()

    def test_filter_mask_dirs_refuses_system_roots_and_run_root_ancestors(self) -> None:
        run_root = Path("/tmp/oberth-eval-run")
        kept = filter_mask_dirs(
            (Path("/"), Path("/tmp"), Path("/usr/bin"), run_root, run_root / "home"),
            run_root=run_root,
        )
        self.assertEqual(kept, ())

    def test_filter_mask_dirs_collapses_under_home_and_dedupes_nested(self) -> None:
        with tempfile.TemporaryDirectory() as raw:
            home = Path(raw) / "runner_home"
            nested = home / "work" / "option-berth" / "source"
            nested.mkdir(parents=True)
            run_root = Path(raw) / "ws"
            run_root.mkdir()
            kept = filter_mask_dirs(
                (nested, home / "work"),
                run_root=run_root,
                collapse_root=home,
                keep_visible=(run_root,),
            )
            self.assertEqual(kept, (home.resolve(),))

    def test_filter_mask_dirs_skips_collapse_when_visible_tool_lives_under_home(self) -> None:
        with tempfile.TemporaryDirectory() as raw:
            home = Path(raw) / "dev_home"
            nested = home / "work" / "option-berth" / "source"
            tool = home / ".local" / "bin" / "node"
            nested.mkdir(parents=True)
            tool.parent.mkdir(parents=True)
            tool.write_text("#!/bin/sh\n", encoding="utf-8")
            run_root = Path(raw) / "ws"
            run_root.mkdir()
            kept = filter_mask_dirs(
                (nested,),
                run_root=run_root,
                collapse_root=home,
                keep_visible=(run_root, tool),
            )
            self.assertEqual(kept, (nested.resolve(),))

    def test_filter_mask_files_skips_missing_and_under_run_root(self) -> None:
        with tempfile.TemporaryDirectory() as raw:
            root = Path(raw) / "run"
            root.mkdir()
            inside = root / "secret"
            inside.write_text("x", encoding="utf-8")
            outside = Path(raw) / "outside"
            outside.write_text("y", encoding="utf-8")
            kept = filter_mask_files((inside, outside, Path("/no-such-file")), run_root=root)
            self.assertEqual(kept, (outside.resolve(),))

    def test_wrap_argv_uses_nsenter_setpriv_chain(self) -> None:
        sandbox = LinuxNamespaceSandbox.__new__(LinuxNamespaceSandbox)
        sandbox.uid = 1001
        sandbox.gid = 1001
        sandbox.host_pid = 4242
        argv, env = sandbox.wrap_argv(
            ["python3", "-c", "pass"],
            {"HOME": "/tmp/home", "PATH": "/bin", "SECRET": "x"},
            cwd="/tmp/oberth-eval-run/home",
        )
        self.assertIsNotNone(env)
        assert env is not None
        self.assertIn("SECRET", env)
        joined = " ".join(argv)
        self.assertIn("nsenter", joined)
        self.assertIn("setpriv", joined)
        self.assertIn("--reuid=1001", joined)
        self.assertNotIn("SECRET=", joined)
        carrier = json.loads(env["AGENT_EVAL_BOOT_ENV"])
        self.assertEqual(carrier["HOME"], "/tmp/home")
        self.assertEqual(carrier["PATH"], "/bin")


class ActionSinkHarnessDirTests(unittest.TestCase):
    def test_in_harness_dir_binds_socket_under_harness_not_host_tmp(self) -> None:
        sink = _ActionSink(keep=False, agent_user=None, in_harness_dir=True)
        try:
            self.assertIsNotNone(sink.sock_path)
            assert sink.sock_path is not None
            self.assertEqual(sink.sock_path.parent, sink.harness_dir)
            self.assertFalse(str(sink.sock_path).startswith("/tmp/.s-"))
            sock_mode = stat.S_IMODE(sink.sock_path.stat().st_mode)
            self.assertEqual(sock_mode, 0o666)
            client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            client.connect(str(sink.sock_path))
            client.sendall(b'{"cmd":"git","argv":["status"]}\n')
            client.shutdown(socket.SHUT_WR)
            client.recv(1)
            client.close()
            lines = sink.actions_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 1)
        finally:
            sink.close()


class SandboxConstantsTests(unittest.TestCase):
    def test_neutral_shim_and_ipc_paths(self) -> None:
        self.assertEqual(str(SANDBOX_SHIM_DIR), "/usr/local/libexec/bin")
        self.assertEqual(str(SANDBOX_SOCK_PATH), "/run/local-ipc/s")

    def test_sandbox_init_binary_override(self) -> None:
        with tempfile.NamedTemporaryFile(delete=False) as tmp:
            tmp.write(b"fake-init")
            override = Path(tmp.name)
        try:
            with mock.patch.dict(os.environ, {"AGENT_EVAL_SANDBOX_INIT_BINARY": str(override)}):
                self.assertEqual(load_compiled_sandbox_init_path(), override)
        finally:
            override.unlink(missing_ok=True)

    def test_ns_exec_bootstrap_compiles(self) -> None:
        from oberth_eval.sandbox import _NS_EXEC_BOOTSTRAP

        compile(_NS_EXEC_BOOTSTRAP, "<ns-exec>", "exec")

    def test_closed_sandbox_fails_closed_for_pid_operations(self) -> None:
        sandbox = LinuxNamespaceSandbox.__new__(LinuxNamespaceSandbox)
        sandbox.host_pid = 4242
        sandbox._closed = True
        with mock.patch.object(sandbox, "_nsenter") as nsenter:
            self.assertFalse(sandbox.pid_alive(12))
            self.assertIsNone(sandbox.process_cwd(12))
            self.assertEqual(sandbox.pids_under(Path("/tmp/ws-x")), set())
            sandbox.signal_pid(12, 15)
            nsenter.assert_not_called()

    def test_create_shims_embeds_sandbox_socket_when_use_sandbox_is_true(self) -> None:
        from oberth_eval.env import ScenarioEnv
        from oberth_eval.models import ARM_OBERTH

        with tempfile.TemporaryDirectory() as raw:
            root = Path(raw)
            env = ScenarioEnv.__new__(ScenarioEnv)
            env.agent_user = "evalagent"
            env.arm = ARM_OBERTH
            env.binary = Path("/usr/local/libexec/rt-bin/oberth")
            env.system_path = os.environ.get("PATH", "")
            env.berth_home = root / "berth"
            env.shim_dir = SANDBOX_SHIM_DIR
            env._shim_write_dir = root / "shims"
            env._shim_write_dir.mkdir()
            env.actions_log = root / "actions.ndjson"
            env._use_sandbox = True
            env.sandbox = None  # Simulates __init__ order before sandbox starts!
            env._action_sink = mock.Mock(sock_path=root / "s")
            captured: dict[str, object] = {}

            def fake_patch(template: bytes, cfg: dict[str, object]) -> bytes:
                captured.update(cfg)
                return b"fake-bin"

            with (
                mock.patch("oberth_eval.env.load_compiled_eval_shim_template", return_value=b"tpl"),
                mock.patch("oberth_eval.env.patch_eval_shim_binary", side_effect=fake_patch),
                mock.patch("oberth_eval.env.subprocess.run"),
            ):
                env._create_shims()
            self.assertEqual(captured.get("sock"), str(SANDBOX_SOCK_PATH))
            self.assertEqual(captured.get("shim_dir"), str(SANDBOX_SHIM_DIR))

    def test_run_prepare_forwards_cwd_to_wrap_argv_and_uses_host_cwd(self) -> None:
        from oberth_eval.suites import platform as plat

        with tempfile.TemporaryDirectory() as raw:
            work_cwd = Path(raw) / "services" / "svc-catalog"
            work_cwd.mkdir(parents=True)
            env = mock.Mock()
            env.agent_user = "evalagent"
            env.base_env.return_value = {"HOME": raw}
            env._wrap_argv.return_value = (["wrapped"], {"HOME": raw})
            env._host_cwd.return_value = "/tmp"
            spec = {"name": "svc-catalog", "prepare": "python3 scripts/migrate_postgres.py", "env": {}, "port": 9001}
            with mock.patch("oberth_eval.suites.platform.subprocess.run") as mock_run:
                mock_run.return_value = mock.Mock(returncode=0, stdout="", stderr="")
                plat._run_prepare(env, work_cwd, spec)
            env._wrap_argv.assert_called_once()
            self.assertEqual(env._wrap_argv.call_args.kwargs.get("cwd"), work_cwd)
            env._host_cwd.assert_called_once_with(work_cwd)
            self.assertEqual(mock_run.call_args.kwargs.get("cwd"), "/tmp")

    def test_linked_worktree_writes_untracked_inputs_via_write_agent_file(self) -> None:
        from oberth_eval.suites import platform as plat

        with tempfile.TemporaryDirectory() as raw:
            root = Path(raw)
            main = root / "home" / "work" / "platform-main"
            (main / "config").mkdir(parents=True)
            (main / "config" / "signing_keys.json").write_text('{"active_kid":"k1"}\n', encoding="utf-8")
            (main / "config" / "feature_flags.json").write_text('{"flags":[]}\n', encoding="utf-8")
            env = mock.Mock()
            env.run_root = root
            env.projects = []
            env.run.return_value = mock.Mock(returncode=0, stderr="")
            written: list[tuple[Path, bytes]] = []
            env.write_agent_file.side_effect = lambda p, data: written.append((Path(p), bytes(data)))
            linked = plat._linked_worktree(env, main, "wt_a", {})
            self.assertEqual(linked, root / "home" / "work" / "platform-wt_a")
            self.assertEqual(
                [p.relative_to(linked).as_posix() for p, _ in written],
                ["config/signing_keys.json", "config/feature_flags.json"],
            )
            env.ensure_agent_ownership.assert_called_once_with(linked)


if __name__ == "__main__":
    unittest.main()