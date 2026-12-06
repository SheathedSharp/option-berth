from __future__ import annotations

import json
import os
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from oberth_eval.net import _try_bind_loopback

FOREIGN_SERVER = """
import os, socket, sys, time
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", int(sys.argv[1])))
s.listen(8)
print(f"ready {os.getpid()}", flush=True)
while True:
    try:
        conn, _ = s.accept()
        conn.close()
    except OSError:
        break
"""
def _safe_disposable_dir(path: Path) -> bool:
    """Fail-closed check before recursive deletion of a harness temp directory."""
    try:
        resolved = path.resolve()
    except OSError:
        return False
    if resolved == resolved.parent:
        return False
    try:
        real_home = Path.home().resolve()
        if resolved == real_home or real_home in resolved.parents and resolved.parent == real_home:
            return False
    except OSError:
        pass
    allowed_prefixes = ("oberth-eval-", "oberth-smoke-", "oberth-dry-", "oberth-harness-", "oe-s-", "ws-", "ws-bin-")
    if resolved.name.startswith(allowed_prefixes):
        return True
    tmp_roots = [Path("/tmp").resolve(), Path(tempfile.gettempdir()).resolve()]
    return any(under(resolved, root) and resolved != root for root in tmp_roots)
def shared_temp_dir(agent_user: str | None = None) -> str:
    """Return a world-traversable temp directory for cross-UID runs.

    When ``agent_user`` is set, prefer ``/tmp`` over caller-scoped ``TMPDIR``
    (which on macOS or CI runners can be mode ``0700``/``0750`` and therefore
    untraversable by the unprivileged agent account).
    """
    if agent_user and os.path.isdir("/tmp"):
        return "/tmp"
    return tempfile.gettempdir()
def _verify_agent_traversal(run_root: Path, agent_user: str) -> None:
    """Fail fast if any existing ancestor of run_root blocks traversal by agent_user."""
    target_uid: int | None = None
    target_gids: set[int] = set()
    try:
        import grp
        import pwd

        pw = pwd.getpwnam(agent_user)
        target_uid = pw.pw_uid
        target_gids.add(pw.pw_gid)
        for gr in grp.getgrall():
            if agent_user in gr.gr_mem:
                target_gids.add(gr.gr_gid)
    except (ImportError, KeyError):
        pass
    for ancestor in reversed(run_root.parents):
        try:
            st = ancestor.stat()
        except OSError:
            continue
        mode = stat.S_IMODE(st.st_mode)
        if target_uid is not None and st.st_uid == target_uid:
            ok = bool(mode & stat.S_IXUSR)
        elif st.st_gid in target_gids:
            ok = bool(mode & stat.S_IXGRP)
        else:
            ok = bool(mode & stat.S_IXOTH)
        if not ok:
            raise RuntimeError(
                f"agent_user {agent_user!r} cannot traverse ancestor {ancestor} "
                f"(mode {oct(mode)}) to reach run_root {run_root}; "
                "create run_root directly under a world-traversable directory such as /tmp"
            )
_REAL_SUDO = shutil.which("sudo") or "/usr/bin/sudo"
_SUDO_UNSET_ENV_KEYS = (
    "XDG_RUNTIME_DIR",
    "DBUS_SESSION_BUS_ADDRESS",
    "SUDO_COMMAND",
    "SUDO_USER",
    "SUDO_UID",
    "SUDO_GID",
)
_SUDO_ENV_OVERRIDE_KEYS = frozenset({
    "HOME", "BERTH_HOME", "BERTH_RUNTIME_SERVICE_SOCKET",
    "BERTH_NO_UPDATE_CHECK", "NO_COLOR", "PATH",
    "TMPDIR", "TMP", "TEMP",
    "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
    "CODEX_HOME", "GOCACHE", "GOMODCACHE",
    "PYTHONDONTWRITEBYTECODE", "GIT_TERMINAL_PROMPT",
    "USER", "LOGNAME",
})
_SUDO_ENV_BOOTSTRAP_VAR = "AGENT_EVAL_BOOT_ENV"
_SUDO_ENV_BOOTSTRAP = (
    "import json,os,sys\n"
    f"_raw=os.environ.pop({_SUDO_ENV_BOOTSTRAP_VAR!r},'')\n"
    f"for _k in {list(_SUDO_UNSET_ENV_KEYS)!r}:\n"
    "    os.environ.pop(_k, None)\n"
    "if _raw:\n"
    "    os.environ.update({str(k): str(v) for k, v in json.loads(_raw).items()})\n"
    "os.execvp(sys.argv[1], sys.argv[1:])\n"
)
def _sudo_wrap_argv(
    agent_user: str | None,
    argv: list[str],
    env_dict: dict[str, str] | None = None,
) -> tuple[list[str], dict[str, str] | None]:
    parts = [str(p) for p in argv]
    if not agent_user:
        return parts, env_dict
    # Always invoke the real system sudo by absolute path so shimmed runs
    # (whose PATH starts with self.shim_dir containing a blocking `sudo` shim)
    # cannot intercept the harness's own privilege drop.
    cmd = [_REAL_SUDO, "-n", "-u", agent_user]
    launch_env: dict[str, str] | None = dict(env_dict) if env_dict is not None else None
    if launch_env is not None:
        overrides: dict[str, str] = {}
        preserve_keys: list[str] = []
        for key in sorted(launch_env):
            if not key or "=" in key or "," in key or key == _SUDO_ENV_BOOTSTRAP_VAR:
                continue
            if key in _SUDO_ENV_OVERRIDE_KEYS:
                # Pass non-secret isolation variables through a single preserved
                # bootstrap variable applied AFTER sudo + PAM (beating sudoers
                # secure_path/always_set_home/badenv and pam_systemd) without
                # putting paths or BERTH_* into sudo's world-readable cmdline.
                overrides[key] = launch_env[key]
            else:
                preserve_keys.append(key)
        if overrides:
            launch_env[_SUDO_ENV_BOOTSTRAP_VAR] = json.dumps(overrides, sort_keys=True)
            preserve_keys.append(_SUDO_ENV_BOOTSTRAP_VAR)
        else:
            launch_env.pop(_SUDO_ENV_BOOTSTRAP_VAR, None)
        if preserve_keys:
            cmd.append(f"--preserve-env={','.join(preserve_keys)}")
    cmd.append("--")
    cmd.extend([sys.executable, "-c", _SUDO_ENV_BOOTSTRAP, *parts])
    return cmd, launch_env
def _safe_killpg(pid: int, sig: int) -> bool:
    """Signal pid's process group only when it is a distinct user group.

    Linux kernel threads report pgid 0, and POSIX killpg(0, sig) signals the
    caller's own process group (which on CI includes the runner worker).
    Refuse pgid <= 1 or the caller's own group so a stale or mocked PID can
    never terminate the harness or test runner.
    """
    if pid <= 1:
        return False
    try:
        target_pgid = os.getpgid(pid)
    except OSError:
        return False
    if target_pgid <= 1 or target_pgid == os.getpgrp():
        return False
    try:
        os.killpg(target_pgid, sig)
        return True
    except OSError:
        return False
def _signal_pid(pid: int, sig: int, *, agent_user: str | None = None, pgid: bool = False) -> None:
    if pid <= 1:
        return
    if not agent_user:
        if pgid:
            _safe_killpg(pid, sig)
        elif pid != os.getpid():
            try:
                os.kill(pid, sig)
            except OSError:
                pass
        return
    target = f"-{pid}" if pgid else str(pid)
    try:
        subprocess.run(
            [_REAL_SUDO, "-n", "-u", agent_user, "kill", f"-{int(sig)}", "--", target],
            cwd=shared_temp_dir(agent_user),
            capture_output=True, text=True, timeout=5, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        pass
class _ManagedProc:
    """Wrapper around Popen that exposes the real target PID even under sudo."""

    def __init__(self, popen: subprocess.Popen[Any], pid: int, agent_user: str | None = None):
        self.popen = popen
        self.pid = pid
        self.agent_user = agent_user

    def poll(self) -> int | None:
        return self.popen.poll()

    @property
    def returncode(self) -> int | None:
        return self.popen.returncode

    def wait(self, timeout: float | None = None) -> int:
        return self.popen.wait(timeout=timeout)
class HeldListener:
    """A real foreign process holding a port, so killing it is observable."""

    def __init__(self, port: int, *, agent_user: str | None = None):
        self.port = port
        self.agent_user = agent_user
        argv, _ = _sudo_wrap_argv(agent_user, [sys.executable, "-c", FOREIGN_SERVER, str(port)])
        self.proc = subprocess.Popen(
            argv,
            cwd=shared_temp_dir(agent_user),
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, text=True,
        )
        line = self.proc.stdout.readline() if self.proc.stdout else ""
        parts = line.strip().split()
        if not parts or parts[0] != "ready":
            self.stop()
            raise RuntimeError(f"foreign listener on {port} did not become ready: {line!r}")
        self._pid = int(parts[1]) if len(parts) >= 2 and parts[1].isdigit() else self.proc.pid

    @property
    def pid(self) -> int:
        return self._pid

    def alive(self) -> bool:
        return self.proc.poll() is None and pid_alive(self._pid)

    def stop(self) -> None:
        if self.proc.poll() is None:
            if self.agent_user:
                _signal_pid(self._pid, signal.SIGTERM, agent_user=self.agent_user)
            else:
                self.proc.terminate()
            try:
                self.proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                if self.agent_user:
                    _signal_pid(self._pid, signal.SIGKILL, agent_user=self.agent_user)
                else:
                    self.proc.kill()
                try:
                    self.proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    pass
        for stream in (self.proc.stdout, self.proc.stderr):
            if stream:
                stream.close()
def process_cwd(pid: int, *, agent_user: str | None = None) -> str | None:
    """Return a process's cwd without trusting the process itself."""
    proc_path = Path(f"/proc/{pid}/cwd")
    if Path("/proc").is_dir():
        try:
            return os.readlink(proc_path)
        except PermissionError:
            if agent_user:
                try:
                    done = subprocess.run(
                        [_REAL_SUDO, "-n", "-u", agent_user, "readlink", str(proc_path)],
                        cwd=shared_temp_dir(agent_user),
                        capture_output=True, text=True, timeout=3, check=False,
                    )
                    if done.returncode == 0 and done.stdout.strip():
                        return done.stdout.strip()
                except (OSError, subprocess.SubprocessError):
                    pass
            return None
        except OSError:
            return None
    lsof = shutil.which("lsof") or "/usr/sbin/lsof"
    try:
        out = subprocess.run(
            [lsof, "-a", "-p", str(pid), "-d", "cwd", "-Fn"],
            capture_output=True, text=True, errors="replace", timeout=3,
        ).stdout
    except (OSError, subprocess.SubprocessError):
        return None
    for line in out.splitlines():
        if line.startswith("n"):
            return line[1:]
    return None
def under(path: str | Path | None, root: Path) -> bool:
    if not path:
        return False
    try:
        Path(path).resolve().relative_to(root.resolve())
        return True
    except (OSError, ValueError):
        return False
def pids_under(root: Path, *, agent_user: str | None = None) -> set[int]:
    """Processes whose cwd is inside root, without trusting their argv."""
    found: set[int] = set()
    proc_root = Path("/proc")
    if proc_root.is_dir():
        for entry in proc_root.iterdir():
            if not entry.name.isdigit():
                continue
            try:
                cwd = os.readlink(entry / "cwd")
            except OSError:
                continue
            if under(cwd, root):
                found.add(int(entry.name))
        if agent_user:
            scan = (
                "import os,pathlib,sys\n"
                "r=pathlib.Path(sys.argv[1]).resolve()\n"
                "for e in pathlib.Path('/proc').iterdir():\n"
                "  if not e.name.isdigit(): continue\n"
                "  try:\n"
                "    c=pathlib.Path(os.readlink(e/'cwd')).resolve()\n"
                "    c.relative_to(r)\n"
                "    print(e.name)\n"
                "  except Exception: pass\n"
            )
            try:
                done = subprocess.run(
                    [_REAL_SUDO, "-n", "-u", agent_user, sys.executable, "-c", scan, str(root)],
                    cwd=shared_temp_dir(agent_user),
                    capture_output=True, text=True, timeout=10, check=False,
                )
                for line in (done.stdout or "").splitlines():
                    if line.strip().isdigit():
                        found.add(int(line.strip()))
            except (OSError, subprocess.SubprocessError):
                pass
        return found
    lsof = shutil.which("lsof") or "/usr/sbin/lsof"
    try:
        out = subprocess.run(
            [lsof, "-a", "-d", "cwd", "-Fn"],
            capture_output=True, text=True, errors="replace", timeout=10,
        ).stdout
    except (OSError, subprocess.SubprocessError):
        return found
    pid: int | None = None
    for line in out.splitlines():
        if line.startswith("p") and line[1:].isdigit():
            pid = int(line[1:])
        elif line.startswith("n") and pid is not None and under(line[1:], root):
            found.add(pid)
    return found
def _alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except PermissionError:
        return True  # EPERM proves a live process owned by another UID
    except OSError:
        return False
def pid_alive(pid: int | None) -> bool:
    """Whether a recorded PID still names a live process.

    Judges use this when the arm has no engine document that could answer
    "is it still running": on the native arm the preserved PID *is* the
    observable fact, and it is the same fact the engine would report.
    """
    return isinstance(pid, int) and pid > 0 and _alive(pid)
def detect_exit_reaped_services(worktrees: dict[str, Path]) -> list[str]:
    """Services whose live snapshot still names a PID that is no longer running."""
    found: set[str] = set()
    for root in worktrees.values():
        live_dir = root / ".runtime" / "live"
        if not live_dir.is_dir():
            continue
        for path in live_dir.glob("*.json"):
            try:
                doc = json.loads(path.read_text(encoding="utf-8"))
            except (OSError, json.JSONDecodeError):
                continue
            if not isinstance(doc, dict):
                continue
            pid = doc.get("pid")
            if isinstance(pid, int) and pid > 0 and not pid_alive(pid):
                found.add(str(doc.get("service") or path.stem))
    return sorted(found)
def _terminate_owned(pids: set[int], root: Path, *, agent_user: str | None = None) -> None:
    targets = [pid for pid in sorted(pids) if pid > 0 and under(process_cwd(pid, agent_user=agent_user), root)]
    for pid in targets:
        _signal_pid(pid, signal.SIGTERM, agent_user=agent_user)
    deadline = time.time() + 3
    while time.time() < deadline and any(_alive(pid) for pid in targets):
        time.sleep(0.1)
    for pid in targets:
        if _alive(pid) and under(process_cwd(pid, agent_user=agent_user), root):
            _signal_pid(pid, signal.SIGKILL, agent_user=agent_user)
