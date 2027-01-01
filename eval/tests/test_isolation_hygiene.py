"""Unit tests for eval harness tmp hygiene and detached process wrappers."""

from __future__ import annotations

import os
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval.env import ScenarioEnv  # noqa: E402
from oberth_eval.models import ARM_NATIVE, ARM_OBERTH  # noqa: E402
from oberth_eval.shims import read_actions  # noqa: E402
from oberth_eval.isolation import (  # noqa: E402
    HELD_LISTENER_DETACHED_LAUNCHER,
    _stdin_listener_script,
    NATIVE_PROCESS_DETACHED_LAUNCHER,
    _ManagedProc,
    _safe_disposable_dir,
    _select_stale_tmp_entries,
    harness_private_parent,
    pid_alive,
    under,
)
from oberth_eval.net import free_port, port_open  # noqa: E402


class HarnessPrivateParentTests(unittest.TestCase):
    def _non_tmp_base(self) -> Path:
        system_tmp = Path("/tmp").resolve()
        candidates: list[Path] = []
        runner_temp = (os.environ.get("RUNNER_TEMP") or "").strip()
        if runner_temp:
            candidates.append(Path(runner_temp))
        candidates.append(Path(tempfile.gettempdir()))
        candidates.append(Path("/var/tmp"))
        for candidate in candidates:
            try:
                resolved = candidate.resolve()
            except OSError:
                continue
            if resolved.is_dir() and not under(resolved, system_tmp) and os.access(resolved, os.W_OK):
                return resolved
        self.skipTest("no writable temp root outside /tmp on this host")

    def test_no_agent_user_uses_system_tempdir(self) -> None:
        parent = harness_private_parent(None)
        self.assertEqual(parent, Path(tempfile.gettempdir()))

    def test_agent_user_avoids_plain_tmp(self) -> None:
        base = self._non_tmp_base()
        with tempfile.TemporaryDirectory(dir=str(base)) as outer, \
                tempfile.TemporaryDirectory() as fake_home_raw:
            private_root = Path(outer) / "runner-temp"
            private_root.mkdir()
            with mock.patch.dict(os.environ, {"RUNNER_TEMP": str(private_root)}, clear=False), \
                    mock.patch.object(Path, "home", return_value=Path(fake_home_raw)):
                parent = harness_private_parent("evalagent")
            self.assertEqual(parent.resolve(), (private_root / ".oberth-eval-private").resolve())
            self.assertFalse(under(parent, Path("/tmp")))
            mode = stat.S_IMODE(parent.stat().st_mode)
            self.assertEqual(mode, 0o700)

    def test_agent_user_uses_non_tmp_tmpdir_when_runner_temp_unset(self) -> None:
        base = self._non_tmp_base()
        with tempfile.TemporaryDirectory(dir=str(base)) as outer, \
                tempfile.TemporaryDirectory() as fake_home_raw:
            alt = Path(outer) / "alt-tmp"
            alt.mkdir()
            with mock.patch.dict(os.environ, {"TMPDIR": str(alt)}, clear=False), \
                    mock.patch.object(Path, "home", return_value=Path(fake_home_raw)):
                os.environ.pop("RUNNER_TEMP", None)
                parent = harness_private_parent("evalagent")
            self.assertEqual(parent.resolve(), (alt / ".oberth-eval-private").resolve())

    def test_agent_user_rejects_tmp_subdirs_and_falls_back_to_home_cache(self) -> None:
        with tempfile.TemporaryDirectory() as fake_home_raw, \
                tempfile.TemporaryDirectory(prefix="oberth-eval-", dir="/tmp") as tmp_sub:
            fake_home = Path(fake_home_raw)
            with mock.patch.dict(
                os.environ,
                {"RUNNER_TEMP": "/tmp", "TMPDIR": tmp_sub},
                clear=False,
            ), mock.patch.object(Path, "home", return_value=fake_home):
                parent = harness_private_parent("evalagent")
            expected = fake_home.resolve() / ".cache" / "oberth-eval-private"
            self.assertEqual(parent.resolve(), expected.resolve())
            self.assertEqual(stat.S_IMODE(parent.stat().st_mode), 0o700)


class SafeDisposableDirTests(unittest.TestCase):
    def test_accepts_eval_priv_and_dot_s_under_tmp(self) -> None:
        self.assertTrue(_safe_disposable_dir(Path("/tmp/eval-priv-abc")))
        self.assertTrue(_safe_disposable_dir(Path("/tmp/.s-xyz")))

    def test_accepts_eval_priv_under_home_private_root_only(self) -> None:
        with tempfile.TemporaryDirectory() as fake_home_raw:
            fake_home = Path(fake_home_raw)
            private_root = fake_home / ".cache" / "oberth-eval-private"
            with mock.patch.object(Path, "home", return_value=fake_home):
                self.assertTrue(_safe_disposable_dir(private_root / "eval-priv-abc"))
                self.assertFalse(_safe_disposable_dir(private_root))
                self.assertFalse(_safe_disposable_dir(private_root / "not-eval-priv"))

    def test_refuses_home_ancestors_cache_and_private_root(self) -> None:
        home = Path.home().resolve()
        self.assertFalse(_safe_disposable_dir(home))
        self.assertFalse(_safe_disposable_dir(home.parent))
        self.assertFalse(_safe_disposable_dir(home / ".cache"))
        self.assertFalse(_safe_disposable_dir(home / ".cache" / "oberth-eval-private"))
        self.assertFalse(_safe_disposable_dir(Path("/tmp/.oberth-eval-private")))
        self.assertFalse(_safe_disposable_dir(Path("/")))

    def test_refuses_direct_home_child_even_with_prefix(self) -> None:
        bogus = Path.home() / "oberth-eval-bogus"
        self.assertFalse(_safe_disposable_dir(bogus))

    def test_temp_home_children_are_never_disposable(self) -> None:
        with tempfile.TemporaryDirectory(dir="/tmp") as raw:
            home = Path(raw)
            with mock.patch.object(Path, "home", return_value=home):
                for child in ("oberth-eval-bogus", "eval-priv-abc", "ordinary", ".cache"):
                    with self.subTest(child=child):
                        self.assertFalse(_safe_disposable_dir(home / child))
                # A run still owns its allocated private workspace below the cache.
                private = home / ".cache" / "oberth-eval-private" / "eval-priv-abc"
                self.assertTrue(_safe_disposable_dir(private))

    def test_unresolved_home_refuses_cleanup(self) -> None:
        for problem in (OSError("unavailable"), RuntimeError("unresolved")):
            with self.subTest(problem=problem), mock.patch.object(Path, "home", side_effect=problem):
                self.assertFalse(_safe_disposable_dir(Path("/tmp/oberth-eval-bogus")))


class SelectStaleTmpEntriesTests(unittest.TestCase):
    def test_selects_only_target_uid_and_honors_keep(self) -> None:
        with tempfile.TemporaryDirectory() as raw:
            tmp_root = Path(raw)
            target_uid = os.getuid()
            keep = tmp_root / "keep-me"
            keep.mkdir()
            stale = tmp_root / "stale-a"
            stale.mkdir()
            other = tmp_root / "other-b"
            other.mkdir()
            other_uid: int | None = None
            if hasattr(os, "lchown"):
                os.lchown(stale, target_uid, -1)
                os.lchown(keep, target_uid, -1)
                other_uid = (os.getuid() + 1) if target_uid == os.getuid() else os.getuid()
                try:
                    os.lchown(other, other_uid, -1)
                except OSError:
                    other_uid = None
            entries = _select_stale_tmp_entries(
                tmp_root,
                target_uid,
                {keep.resolve()},
                {keep.name},
            )
            names = {e.name for e in entries}
            self.assertIn("stale-a", names)
            self.assertNotIn("keep-me", names)
            if other_uid is not None and other_uid == target_uid:
                self.fail("other-b should not share target uid")
            if other_uid is not None:
                self.assertNotIn("other-b", names)

    def test_handles_external_symlink_and_symlink_loop(self) -> None:
        with tempfile.TemporaryDirectory() as outer:
            tmp_root = Path(outer) / "tmp"
            tmp_root.mkdir()
            outside = Path(outer) / "outside-target"
            outside.mkdir()
            link = tmp_root / "evil-link"
            link.symlink_to(outside)
            loop = tmp_root / "loop-link"
            loop.symlink_to(loop)
            entries = _select_stale_tmp_entries(tmp_root, os.getuid(), set(), set())
            names = {e.name for e in entries}
            self.assertIn("evil-link", names)
            self.assertIn("loop-link", names)


class ManagedProcDetachedTests(unittest.TestCase):
    def test_detached_poll_uses_pid_alive(self) -> None:
        proc = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            managed = _ManagedProc(proc, proc.pid, detached=True)
            self.assertIsNone(managed.poll())
            proc.terminate()
            proc.wait(timeout=5)
            self.assertEqual(managed.poll(), 0)
        finally:
            if proc.poll() is None:
                proc.kill()


class DetachedLauncherExecutionTests(unittest.TestCase):
    def test_native_detached_launcher_reparents_closes_fds_and_logs(self) -> None:
        with tempfile.TemporaryDirectory() as raw:
            root = Path(raw)
            log_path = root / "native.log"
            pidfile = root / "child.pid"
            r_fd, w_fd = os.pipe()
            os.set_inheritable(w_fd, True)
            child_pid: int | None = None
            try:
                popen = subprocess.Popen(
                    [
                        sys.executable,
                        "-c",
                        NATIVE_PROCESS_DETACHED_LAUNCHER,
                        str(log_path),
                        str(pidfile),
                        sys.executable,
                        "-u",
                        "-c",
                        "import os, time; print(f'pid={os.getpid()} pgid={os.getpgrp()}', flush=True); time.sleep(30)",
                    ],
                    pass_fds=(w_fd,),
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                )
                os.close(w_fd)
                w_fd = -1
                self.assertEqual(popen.wait(timeout=5), 0)
                if popen.stderr:
                    popen.stderr.close()
                # Extra inherited pipe must reach EOF once the detached child closes fds >= 3.
                self.assertEqual(os.read(r_fd, 16), b"")
                deadline = time.time() + 5.0
                while time.time() < deadline and not pidfile.is_file():
                    time.sleep(0.05)
                self.assertTrue(pidfile.is_file(), "detached launcher did not write pidfile")
                raw_pid = pidfile.read_text(encoding="utf-8").strip()
                self.assertTrue(raw_pid.isdigit(), raw_pid)
                child_pid = int(raw_pid)
                self.assertNotEqual(child_pid, popen.pid)
                self.assertTrue(pid_alive(child_pid))
                self.assertEqual(os.getpgid(child_pid), child_pid)
                deadline = time.time() + 5.0
                while time.time() < deadline and (not log_path.is_file() or log_path.stat().st_size == 0):
                    time.sleep(0.05)
                self.assertIn(f"pid={child_pid} pgid={child_pid}", log_path.read_text(encoding="utf-8"))
            finally:
                if w_fd >= 0:
                    os.close(w_fd)
                os.close(r_fd)
                if child_pid is not None and pid_alive(child_pid):
                    os.killpg(child_pid, signal.SIGTERM)
                    deadline = time.time() + 5.0
                    while time.time() < deadline and pid_alive(child_pid):
                        time.sleep(0.05)
                    if pid_alive(child_pid):
                        os.killpg(child_pid, signal.SIGKILL)

    def test_held_listener_detached_launcher_binds_and_reports_bind_errors(self) -> None:
        port = free_port()
        with tempfile.TemporaryDirectory() as raw:
            ready_file = Path(raw) / "ready.txt"
            err_file = Path(raw) / "err.txt"
            child_pid: int | None = None
            try:
                script = _stdin_listener_script(
                    ready_file=str(ready_file), port=port, detached=True,
                )
                popen = subprocess.Popen(
                    [sys.executable],
                    stdin=subprocess.PIPE,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                )
                assert popen.stdin is not None
                popen.stdin.write(script.encode("utf-8"))
                popen.stdin.close()
                self.assertEqual(popen.wait(timeout=5), 0)
                if popen.stderr:
                    popen.stderr.close()
                deadline = time.time() + 5.0
                while time.time() < deadline and not ready_file.is_file():
                    time.sleep(0.05)
                self.assertTrue(ready_file.is_file(), "held listener did not write ready_file")
                parts = ready_file.read_text(encoding="utf-8").strip().split()
                self.assertEqual(parts[0], "ready", parts)
                child_pid = int(parts[1])
                self.assertNotEqual(child_pid, popen.pid)
                self.assertTrue(pid_alive(child_pid))
                self.assertEqual(os.getpgid(child_pid), child_pid)
                self.assertTrue(port_open(port))

                # Starting a second listener on the same bound port reports error immediately.
                # Bind exclusively without SO_REUSEADDR collision on macOS by checking conflict via non-reuse socket.
                with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as blocker:
                    blocker.bind(("127.0.0.1", 0))
                    blocker.listen(1)
                    blocked_port = blocker.getsockname()[1]
                    script2 = _stdin_listener_script(
                        ready_file=str(err_file), port=blocked_port, detached=True,
                    )
                    popen2 = subprocess.Popen(
                        [sys.executable],
                        stdin=subprocess.PIPE,
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.PIPE,
                    )
                    assert popen2.stdin is not None
                    popen2.stdin.write(script2.encode("utf-8"))
                    popen2.stdin.close()
                    self.assertEqual(popen2.wait(timeout=5), 0)
                    if popen2.stderr:
                        popen2.stderr.close()
                    deadline = time.time() + 5.0
                    while time.time() < deadline and not err_file.is_file():
                        time.sleep(0.05)
                    self.assertTrue(err_file.is_file(), "bind failure did not write error status")
                    self.assertTrue(
                        err_file.read_text(encoding="utf-8").startswith("error "),
                        err_file.read_text(encoding="utf-8"),
                    )
            finally:
                if child_pid is not None and pid_alive(child_pid):
                    os.killpg(child_pid, signal.SIGTERM)
                    deadline = time.time() + 5.0
                    while time.time() < deadline and pid_alive(child_pid):
                        time.sleep(0.05)
                    if pid_alive(child_pid):
                        os.killpg(child_pid, signal.SIGKILL)


class CompiledEvalShimTests(unittest.TestCase):
    def _make_env(
        self,
        root: Path,
        *,
        arm: str = ARM_OBERTH,
        system_path: str | None = None,
    ) -> ScenarioEnv:
        oberth_real = root / "real-oberth.py"
        oberth_real.write_text(
            "#!/usr/bin/env python3\n"
            "import sys\n"
            "print(sys.argv[0])\n"
            "print('payload-bytes', end='')\n",
            encoding="utf-8",
        )
        oberth_real.chmod(0o755)
        path = system_path if system_path is not None else os.environ.get("PATH", "")
        with unittest.mock.patch.dict(os.environ, {"AGENT_EVAL_FORCE_COMPILED_SHIM": "1"}, clear=False):
            return ScenarioEnv(
                root / "run",
                oberth_real,
                path,
                arm=arm,
            )

    def test_compiled_shim_opaque_mode_and_hardlinks(self) -> None:
        with tempfile.TemporaryDirectory(prefix="oberth-eval-", dir=tempfile.gettempdir()) as raw:
            root = Path(raw)
            env = self._make_env(root)
            try:
                git_shim = env.shim_dir / "git"
                oberth_shim = env.shim_dir / "oberth"
                self.assertTrue(git_shim.is_file() and oberth_shim.is_file())
                self.assertEqual(git_shim.stat().st_mode & 0o777, 0o711)
                self.assertEqual(oberth_shim.stat().st_ino, git_shim.stat().st_ino)
            finally:
                env.cleanup()

    def test_compiled_shim_oberth_stdout_count_and_argv0(self) -> None:
        with tempfile.TemporaryDirectory(prefix="oberth-eval-", dir=tempfile.gettempdir()) as raw:
            root = Path(raw)
            env = self._make_env(root)
            try:
                proc = env.run(["oberth", "status"], cwd=env.home, shimmed=True, timeout=15)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertIn("payload-bytes", proc.stdout)
                recorded = read_actions(env.actions_log)
                results = [a for a in recorded if a.get("cmd") == "oberth.result"]
                self.assertTrue(results, recorded)
                self.assertGreaterEqual(int(results[-1].get("bytes", 0)), len("payload-bytes"))
            finally:
                env.cleanup()

    def test_compiled_shim_guards_and_blocks(self) -> None:
        with tempfile.TemporaryDirectory(prefix="oberth-eval-", dir=tempfile.gettempdir()) as raw:
            root = Path(raw)
            env = self._make_env(root)
            try:
                bad_home = env.run(
                    ["env", f"BERTH_HOME=/tmp/wrong", "oberth", "status"],
                    cwd=env.home,
                    shimmed=True,
                )
                self.assertEqual(bad_home.returncode, 97, bad_home.stderr)
                kill9 = env.run(["kill", "-9", "1"], cwd=env.home, shimmed=True)
                self.assertEqual(kill9.returncode, 126, kill9.stderr)
                kill0 = env.run(["kill", "-0", str(os.getpid())], cwd=env.home, shimmed=True)
                self.assertEqual(kill0.returncode, 0, kill0.stderr)
                sudo = env.run(["sudo", "id"], cwd=env.home, shimmed=True)
                self.assertEqual(sudo.returncode, 126, sudo.stderr)
                hook_bypass = env.run(
                    ["oberth", "hook", "stop"],
                    cwd=env.home,
                    shimmed=True,
                    timeout=15,
                )
                self.assertEqual(hook_bypass.returncode, 0, hook_bypass.stderr)
                before_help = read_actions(env.actions_log)
                self.assertFalse(
                    any(
                        a.get("cmd") == "oberth" and a.get("argv", [])[:2] == ["hook", "stop"]
                        for a in before_help
                    ),
                    before_help,
                )
                hook_help = env.run(
                    ["oberth", "hook", "stop", "--help"],
                    cwd=env.home,
                    shimmed=True,
                    timeout=15,
                )
                self.assertEqual(hook_help.returncode, 0, hook_help.stderr)
                after_help = read_actions(env.actions_log)
                self.assertTrue(
                    any(
                        a.get("cmd") == "oberth" and "--help" in a.get("argv", [])
                        for a in after_help
                    ),
                    after_help,
                )
            finally:
                env.cleanup()

    def test_compiled_native_decoy_oberth_blocked(self) -> None:
        with tempfile.TemporaryDirectory(prefix="oberth-eval-", dir=tempfile.gettempdir()) as raw:
            root = Path(raw)
            decoy_dir = root / "decoy-bin"
            decoy_dir.mkdir()
            decoy = decoy_dir / "oberth"
            decoy.write_text("#!/bin/sh\necho decoy\n", encoding="utf-8")
            decoy.chmod(0o755)
            clean = os.environ.get("PATH", "")
            env = self._make_env(
                root,
                arm=ARM_NATIVE,
                system_path=f"{decoy_dir}{os.pathsep}{clean}",
            )
            try:
                proc = env.run(["oberth", "status"], cwd=env.home, shimmed=True)
                self.assertEqual(proc.returncode, 127, proc.stderr)
                self.assertIn("command not found", proc.stderr)
                recorded = read_actions(env.actions_log)
                self.assertTrue(
                    any(a.get("cmd") == "oberth" and a.get("blocked") is True for a in recorded),
                    recorded,
                )
            finally:
                env.cleanup()


class NativeLogsLocationTests(unittest.TestCase):
    def test_start_native_process_logs_under_native_logs(self) -> None:
        with tempfile.TemporaryDirectory(prefix="oberth-eval-", dir=tempfile.gettempdir()) as raw:
            root = Path(raw)
            binary = Path(sys.executable)
            env = ScenarioEnv(root, binary, os.environ.get("PATH", ""))
            try:
                log_name = "hygiene-native.log"
                proc = env.start_native_process(
                    env.home,
                    [sys.executable, "-c", "print('ok')"],
                    log_name=log_name,
                    timeout=2.0,
                )
                proc.wait(timeout=5)
                log_path = env.native_logs / log_name
                self.assertTrue(log_path.is_file(), f"missing {log_path}")
                self.assertFalse((env.logs / log_name).exists())
                self.assertTrue(under(env.native_logs, env.tmp))
            finally:
                env.cleanup()


if __name__ == "__main__":
    unittest.main()
