from __future__ import annotations

import json
import os
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any

from oberth_eval.net import _try_bind_loopback

_DETACHED_CLOSE_FDS = (
    "def _close_extra_fds():\n"
    "    for _fd_dir in ('/proc/self/fd', '/dev/fd'):\n"
    "        try:\n"
    "            _names = os.listdir(_fd_dir)\n"
    "        except OSError:\n"
    "            continue\n"
    "        for _name in _names:\n"
    "            if _name.isdigit():\n"
    "                _fd = int(_name)\n"
    "                if _fd >= 3:\n"
    "                    try:\n"
    "                        os.close(_fd)\n"
    "                    except OSError:\n"
    "                        pass\n"
    "        return\n"
    "    try:\n"
    "        import resource\n"
    "        _soft = resource.getrlimit(resource.RLIMIT_NOFILE)[0]\n"
    "        _maxfd = 65536 if _soft < 0 or _soft > 65536 else _soft\n"
    "    except Exception:\n"
    "        _maxfd = 4096\n"
    "    os.closerange(3, max(3, _maxfd))\n"
    "_close_extra_fds()\n"
)
_HELD_LISTENER_SOCKET_LOOP = (
    "while True:\n"
    "    try:\n"
    "        conn, _ = s.accept()\n"
    "        conn.close()\n"
    "    except OSError:\n"
    "        break\n"
)
_HELD_LISTENER_DETACHED_BODY = (
    "_pid = os.fork()\n"
    "if _pid > 0:\n"
    "    os._exit(0)\n"
    "os.setsid()\n"
    "_dn = os.open('/dev/null', os.O_RDWR)\n"
    "os.dup2(_dn, 0)\n"
    "os.dup2(_dn, 1)\n"
    "os.dup2(_dn, 2)\n"
    + _DETACHED_CLOSE_FDS
    + "def _write_status(msg):\n"
    "    _tmp = ready_file + '.tmp'\n"
    "    with open(_tmp, 'w', encoding='utf-8') as _f:\n"
    "        _f.write(msg)\n"
    "    os.replace(_tmp, ready_file)\n"
    "try:\n"
    "    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)\n"
    "    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n"
    "    s.bind(('127.0.0.1', port))\n"
    "    s.listen(8)\n"
    "    _write_status(f'ready {os.getpid()}\\n')\n"
    "except BaseException as _exc:\n"
    "    try:\n"
    "        _write_status(f'error {_exc}\\n')\n"
    "    except BaseException:\n"
    "        pass\n"
    "    os._exit(1)\n"
    + _HELD_LISTENER_SOCKET_LOOP
)


def _stdin_listener_script(*, ready_file: str | None, port: int, detached: bool) -> str:
    header = (
        "import os, socket, sys\n"
        f"port = {int(port)}\n"
    )
    if ready_file is not None:
        header += f"ready_file = {json.dumps(ready_file)}\n"
    if detached:
        return header + _HELD_LISTENER_DETACHED_BODY
    return header + (
        "s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)\n"
        "s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)\n"
        "s.bind(('127.0.0.1', port))\n"
        "s.listen(8)\n"
        "print(f'ready {os.getpid()}', flush=True)\n"
        + _HELD_LISTENER_SOCKET_LOOP
    )
# Back-compat name for tests that compile-check the detached body shape.
HELD_LISTENER_DETACHED_LAUNCHER = _stdin_listener_script(
    ready_file="/tmp/ready.txt", port=9, detached=True,
)
FOREIGN_SERVER = _stdin_listener_script(ready_file=None, port=0, detached=False)


def _runtime_service_detached_script(
    *,
    log_path: str,
    berth_home: str,
    real_binary: str,
    shim_oberth: str,
) -> str:
    return (
        "import os, sys\n"
        "_pid = os.fork()\n"
        "if _pid > 0:\n"
        "    os._exit(0)\n"
        "os.setsid()\n"
        "_dn = os.open('/dev/null', os.O_RDONLY)\n"
        "os.dup2(_dn, 0)\n"
        f"_lf = os.open({json.dumps(log_path)}, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)\n"
        "os.dup2(_lf, 1)\n"
        "os.dup2(_lf, 2)\n"
        + _DETACHED_CLOSE_FDS
        + f"os.environ['BERTH_HOME'] = {json.dumps(berth_home)}\n"
        + f"os.environ['BERTH_KERNEL_SOCKET'] = {json.dumps(os.path.join(berth_home, 'kernel.sock'))}\n"
        + "os.environ['BERTH_PROXY_PORT'] = '0'\n"
        + f"os.execv({json.dumps(real_binary)}, [{json.dumps(shim_oberth)}, 'kernel', 'run'])\n"
    )


NATIVE_PROCESS_DETACHED_LAUNCHER = (
    "import os, sys\n"
    "log_path, pidfile = sys.argv[1], sys.argv[2]\n"
    "argv = [str(p) for p in sys.argv[3:]]\n"
    "_pid = os.fork()\n"
    "if _pid > 0:\n"
    "    os._exit(0)\n"
    "os.setsid()\n"
    "def _write_pidfile(msg):\n"
    "    _tmp = pidfile + '.tmp'\n"
    "    with open(_tmp, 'w', encoding='utf-8') as _f:\n"
    "        _f.write(msg)\n"
    "    os.replace(_tmp, pidfile)\n"
    "_wrote = False\n"
    "try:\n"
    "    _dn = os.open('/dev/null', os.O_RDONLY)\n"
    "    os.dup2(_dn, 0)\n"
    "    _lf = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o640)\n"
    "    os.dup2(_lf, 1)\n"
    "    os.dup2(_lf, 2)\n"
    "    for _fd_dir in ('/proc/self/fd', '/dev/fd'):\n"
    "        try:\n"
    "            _names = os.listdir(_fd_dir)\n"
    "        except OSError:\n"
    "            continue\n"
    "        for _name in _names:\n"
    "            if _name.isdigit():\n"
    "                _fd = int(_name)\n"
    "                if _fd >= 3:\n"
    "                    try:\n"
    "                        os.close(_fd)\n"
    "                    except OSError:\n"
    "                        pass\n"
    "        break\n"
    "    else:\n"
    "        try:\n"
    "            import resource\n"
    "            _soft = resource.getrlimit(resource.RLIMIT_NOFILE)[0]\n"
    "            _maxfd = 65536 if _soft < 0 or _soft > 65536 else _soft\n"
    "        except Exception:\n"
    "            _maxfd = 4096\n"
    "        os.closerange(3, max(3, _maxfd))\n"
    "    _write_pidfile(str(os.getpid()))\n"
    "    _wrote = True\n"
    "    os.execvp(argv[0], argv)\n"
    "except BaseException as _exc:\n"
    "    if not _wrote:\n"
    "        try:\n"
    "            _write_pidfile(f'error {_exc}\\n')\n"
    "        except BaseException:\n"
    "            pass\n"
    "    try:\n"
    "        os.write(2, f'launcher failed: {_exc}\\n'.encode('utf-8', 'replace'))\n"
    "    except OSError:\n"
    "        pass\n"
    "    os._exit(1)\n"
)
def _caller_writable_dir(path: Path) -> bool:
    """Whether the caller can create and remove a file under ``path``."""
    try:
        path.mkdir(parents=True, exist_ok=True)
        probe = path / f".w-{os.getpid()}-{time.time_ns()}"
        probe.write_text("1", encoding="utf-8")
        probe.unlink()
        return True
    except OSError:
        return False


def harness_private_parent(agent_user: str | None = None) -> Path:
    """Directory for harness-private temp dirs (hidden from agent_user ``ls /tmp``)."""
    if agent_user is None:
        return Path(tempfile.gettempdir())
    parent: Path | None = None
    system_tmp = Path("/tmp").resolve()
    fs_root = Path("/").resolve()
    for env_key in ("RUNNER_TEMP", "TMPDIR"):
        raw = (os.environ.get(env_key) or "").strip()
        if not raw:
            continue
        root = Path(raw).resolve()
        if root == fs_root or under(root, system_tmp):
            continue
        if _caller_writable_dir(root):
            parent = root / ".oberth-eval-private"
            break
    if parent is None:
        parent = Path.home().resolve() / ".cache" / "oberth-eval-private"
    parent.mkdir(parents=True, exist_ok=True)
    os.chmod(parent, 0o700)
    return parent


def _oberth_eval_private_roots(real_home: Path | None) -> list[Path]:
    roots: list[Path] = []
    if real_home is not None:
        roots.append(real_home / ".cache" / "oberth-eval-private")
    for key in ("RUNNER_TEMP", "TMPDIR"):
        raw = (os.environ.get(key) or "").strip()
        if raw:
            roots.append(Path(raw).resolve() / ".oberth-eval-private")
    return roots


def _safe_disposable_dir(path: Path) -> bool:
    """Fail-closed check before recursive deletion of a harness temp directory."""
    try:
        resolved = path.resolve()
    except OSError:
        return False
    if resolved == Path("/").resolve():
        return False
    if resolved == resolved.parent:
        return False
    if resolved.name in {".oberth-eval-private", "oberth-eval-private"}:
        return False
    try:
        real_home = Path.home().resolve()
    except OSError:
        real_home = None
    private_roots = _oberth_eval_private_roots(real_home)
    if real_home is not None:
        if under(real_home, resolved):
            return False
        if resolved == real_home / ".cache":
            return False
    for private_root in private_roots:
        if resolved == private_root:
            return False
        if under(resolved, private_root):
            return resolved.parent == private_root and resolved.name.startswith("eval-priv-")
    allowed_prefixes = (
        "oberth-eval-", "oberth-smoke-", "oberth-dry-", "oberth-harness-",
        "eval-priv-", "oe-s-", ".s-", "ws-", "ws-bin-", ".b-",
    )
    tmp_resolved = Path("/tmp").resolve()
    if resolved.name.startswith(allowed_prefixes):
        if real_home is not None and resolved.parent == real_home:
            if not under(resolved, tmp_resolved):
                return False
        return True
    tmp_roots = [tmp_resolved, Path(tempfile.gettempdir()).resolve()]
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


def _select_stale_tmp_entries(
    tmp_root: Path,
    target_uid: int,
    keep_resolved: set[Path],
    keep_names: set[str],
) -> list[os.DirEntry[str]]:
    """Return ``tmp_root`` children owned by ``target_uid`` that are safe to scrub."""
    try:
        tmp_resolved = tmp_root.resolve()
    except OSError:
        return []
    selected: list[os.DirEntry[str]] = []
    try:
        with os.scandir(tmp_resolved) as entries:
            for entry in entries:
                if entry.name in ("", ".", "..") or entry.name in keep_names:
                    continue
                try:
                    st = entry.stat(follow_symlinks=False)
                except OSError:
                    continue
                if st.st_uid != target_uid:
                    continue
                if not stat.S_ISLNK(st.st_mode):
                    try:
                        entry_resolved = Path(entry.path).resolve()
                    except (OSError, RuntimeError):
                        continue
                    if entry_resolved in keep_resolved:
                        continue
                selected.append(entry)
    except OSError:
        return []
    return selected


def cleanup_agent_tmp(
    agent_user: str | None,
    *,
    keep_paths: set[Path] | None = None,
    tmp_root: Path = Path("/tmp"),
) -> list[str]:
    """Remove stale ``/tmp`` entries owned by ``agent_user`` from a prior eval run."""
    if not agent_user or not tmp_root.is_dir():
        return []
    try:
        tmp_resolved = tmp_root.resolve()
    except OSError:
        return []
    if tmp_resolved == Path("/").resolve():
        return []
    try:
        real_home = Path.home().resolve()
        if tmp_resolved == real_home:
            return []
    except OSError:
        real_home = None
    try:
        import pwd

        pw = pwd.getpwnam(agent_user)
    except (ImportError, KeyError):
        return []
    if pw.pw_uid == 0:
        return []
    if pw.pw_uid == os.getuid() and tmp_resolved == Path("/tmp").resolve():
        return []
    keep_resolved = {p.resolve() for p in (keep_paths or set()) if p}
    keep_names = {
        p.name
        for p in (keep_paths or set())
        if p and p.parent.resolve() == tmp_resolved
    }
    removed: list[str] = []
    for entry in _select_stale_tmp_entries(tmp_resolved, pw.pw_uid, keep_resolved, keep_names):
        entry_path = Path(entry.path)
        try:
            if entry_path.parent.resolve() != tmp_resolved:
                continue
        except OSError:
            continue
        try:
            done = subprocess.run(
                [_REAL_SUDO, "-n", "rm", "-rf", "--", str(entry_path)],
                cwd=shared_temp_dir(agent_user),
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
        except (OSError, subprocess.SubprocessError):
            continue
        if done.returncode == 0:
            removed.append(entry.name)
    return removed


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
    "HOME", "BERTH_HOME", "BERTH_KERNEL_SOCKET", "BERTH_PROXY_PORT", "BERTH_RUNTIME_SERVICE_SOCKET",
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
def read_agent_text(path: Path, *, agent_user: str | None = None) -> str:
    """Read a UTF-8 file inside an isolated checkout, tolerating 0600 files owned by agent_user.

    Agents commonly write runtime config files atomically via tempfile.NamedTemporaryFile
    + os.replace, which creates mode 0600 files owned by the isolated evalagent user.
    Host judges fall back to reading the file as agent_user instead of failing with EACCES.
    """
    try:
        return path.read_text(encoding="utf-8")
    except PermissionError:
        if not agent_user:
            raise
        cmd, launch_env = _sudo_wrap_argv(agent_user, ["/bin/cat", str(path)])
        proc = subprocess.run(
            cmd,
            env=launch_env,
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if proc.returncode != 0:
            raise PermissionError(proc.stderr.strip() or f"cannot read {path} as {agent_user}")
        return proc.stdout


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
def _signal_pid(
    pid: int,
    sig: int,
    *,
    agent_user: str | None = None,
    pgid: bool = False,
    sandbox: Any = None,
) -> None:
    if pid <= 1:
        return
    if sandbox is not None:
        sandbox.signal_pid(pid, sig, pgid=pgid)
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

    def __init__(
        self,
        popen: subprocess.Popen[Any],
        pid: int,
        agent_user: str | None = None,
        *,
        detached: bool = False,
        sandbox: Any = None,
    ):
        self.popen = popen
        self.pid = pid
        self.agent_user = agent_user
        self._detached = detached
        self._sandbox = sandbox

    def poll(self) -> int | None:
        if self._detached:
            return None if pid_alive(self.pid, sandbox=self._sandbox) else 0
        return self.popen.poll()

    @property
    def returncode(self) -> int | None:
        return self.poll()

    def wait(self, timeout: float | None = None) -> int:
        if not self._detached:
            return self.popen.wait(timeout=timeout)
        deadline = None if timeout is None else time.time() + timeout
        while pid_alive(self.pid, sandbox=self._sandbox):
            if deadline is not None and time.time() >= deadline:
                raise subprocess.TimeoutExpired(self.popen.args, timeout)
            time.sleep(0.05)
        return 0
class HeldListener:
    """A real foreign process holding a port, so killing it is observable."""

    def __init__(
        self,
        port: int,
        *,
        agent_user: str | None = None,
        tmp_dir: Path | None = None,
        sandbox: Any = None,
        wrap_argv: Any = None,
    ):
        self.port = port
        self.agent_user = agent_user
        self._sandbox = sandbox
        self._wrap_argv = wrap_argv
        self._detached = False
        self._pid = 0
        if agent_user:
            cleanup_ready_dir: Path | None = None
            if tmp_dir is not None:
                ready_file = Path(tmp_dir) / f".oe-held-ready-{port}-{os.getpid()}.txt"
            else:
                cleanup_ready_dir = Path(
                    tempfile.mkdtemp(prefix="oberth-eval-", dir=shared_temp_dir(agent_user))
                )
                subprocess.run(
                    [_REAL_SUDO, "-n", "chown", f"{agent_user}:{os.getgid()}", str(cleanup_ready_dir)],
                    cwd=shared_temp_dir(agent_user),
                    capture_output=True,
                    text=True,
                    timeout=10,
                    check=True,
                )
                subprocess.run(
                    [_REAL_SUDO, "-n", "chmod", "2770", str(cleanup_ready_dir)],
                    cwd=shared_temp_dir(agent_user),
                    capture_output=True,
                    text=True,
                    timeout=10,
                    check=True,
                )
                ready_file = cleanup_ready_dir / "ready.txt"
            launch = (
                self._wrap_argv
                if self._wrap_argv is not None
                else (lambda a, e, cwd=None: _sudo_wrap_argv(agent_user, a, e))
            )
            script = _stdin_listener_script(ready_file=str(ready_file), port=port, detached=True)
            argv, launch_env = launch(
                [sys.executable],
                None,
                cwd=Path(tmp_dir) if tmp_dir is not None else None,
            )
            try:
                self.proc = subprocess.Popen(
                    argv,
                    cwd=shared_temp_dir(agent_user),
                    env=launch_env,
                    stdin=subprocess.PIPE,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                )
                assert self.proc.stdin is not None
                try:
                    self.proc.stdin.write(script.encode("utf-8"))
                    self.proc.stdin.close()
                except BrokenPipeError:
                    pass
                self._pid = self.proc.pid
                deadline = time.time() + 10.0
                line = ""
                while time.time() < deadline:
                    if ready_file.is_file():
                        line = ready_file.read_text(encoding="utf-8", errors="replace").strip()
                        if line:
                            break
                    rc = self.proc.poll()
                    if rc is not None and rc != 0:
                        if ready_file.is_file():
                            line = ready_file.read_text(encoding="utf-8", errors="replace").strip()
                        break
                    time.sleep(0.05)
                try:
                    self.proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    self.proc.kill()
                    self.proc.wait(timeout=5)
                parts = line.split()
                if not parts or parts[0] != "ready" or len(parts) < 2 or not parts[1].isdigit():
                    err = ""
                    if self.proc.stderr:
                        err = self.proc.stderr.read().decode("utf-8", errors="replace")
                    self.stop()
                    raise RuntimeError(
                        f"foreign listener on {port} did not become ready: {line!r} {err!r}"
                    )
                self._pid = int(parts[1])
                self._detached = True
            finally:
                if getattr(self, "proc", None) is not None and self.proc.stderr:
                    try:
                        self.proc.stderr.close()
                    except OSError:
                        pass
                for candidate in (ready_file, Path(f"{ready_file}.tmp")):
                    try:
                        candidate.unlink(missing_ok=True)
                    except OSError:
                        pass
                if cleanup_ready_dir is not None and _safe_disposable_dir(cleanup_ready_dir):
                    subprocess.run(
                        [_REAL_SUDO, "-n", "rm", "-rf", "--", str(cleanup_ready_dir)],
                        cwd=shared_temp_dir(agent_user),
                        capture_output=True,
                        text=True,
                        timeout=30,
                        check=False,
                    )
            return
        script = _stdin_listener_script(ready_file=None, port=port, detached=False)
        argv, launch_env = _sudo_wrap_argv(agent_user, [sys.executable])
        self.proc = subprocess.Popen(
            argv,
            cwd=shared_temp_dir(agent_user),
            env=launch_env,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        assert self.proc.stdin is not None
        try:
            self.proc.stdin.write(script)
            self.proc.stdin.close()
        except BrokenPipeError:
            pass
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
        if self._detached:
            return pid_alive(self._pid, sandbox=self._sandbox)
        return self.proc.poll() is None and pid_alive(self._pid, sandbox=self._sandbox)

    def stop(self) -> None:
        if self._detached:
            if pid_alive(self._pid, sandbox=self._sandbox):
                _signal_pid(
                    self._pid, signal.SIGTERM, agent_user=self.agent_user, pgid=True,
                    sandbox=self._sandbox,
                )
                deadline = time.time() + 2.0
                while time.time() < deadline and pid_alive(self._pid, sandbox=self._sandbox):
                    time.sleep(0.05)
                if pid_alive(self._pid, sandbox=self._sandbox):
                    _signal_pid(
                        self._pid, signal.SIGKILL, agent_user=self.agent_user, pgid=True,
                        sandbox=self._sandbox,
                    )
                    deadline = time.time() + 2.0
                    while time.time() < deadline and pid_alive(self._pid, sandbox=self._sandbox):
                        time.sleep(0.05)
            return
        if self.proc.poll() is None:
            if self.agent_user:
                _signal_pid(
                    self._pid, signal.SIGTERM, agent_user=self.agent_user,
                    sandbox=self._sandbox,
                )
            else:
                self.proc.terminate()
            try:
                self.proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                if self.agent_user:
                    _signal_pid(
                        self._pid, signal.SIGKILL, agent_user=self.agent_user,
                        sandbox=self._sandbox,
                    )
                else:
                    self.proc.kill()
                try:
                    self.proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    pass
        for stream in (self.proc.stdout, self.proc.stderr):
            if stream:
                stream.close()
def process_cwd(pid: int, *, agent_user: str | None = None, sandbox: Any = None) -> str | None:
    """Return a process's cwd without trusting the process itself."""
    if sandbox is not None:
        return sandbox.process_cwd(pid)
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


def process_cwds(
    pids: list[int] | set[int],
    *,
    agent_user: str | None = None,
    sandbox: Any = None,
) -> dict[int, str]:
    """Batch-resolve process working directories without spawning one lsof per PID on macOS."""
    unique = sorted({int(p) for p in pids if isinstance(p, int) and p > 0})
    if not unique:
        return {}
    if sandbox is not None or Path("/proc").is_dir():
        out_map: dict[int, str] = {}
        for pid in unique:
            cwd = process_cwd(pid, agent_user=agent_user, sandbox=sandbox)
            if cwd:
                out_map[pid] = cwd
        return out_map
    lsof = shutil.which("lsof") or "/usr/sbin/lsof"
    try:
        out = subprocess.run(
            [lsof, "-a", "-p", ",".join(str(p) for p in unique), "-d", "cwd", "-Fn"],
            capture_output=True, text=True, errors="replace", timeout=5,
        ).stdout
    except (OSError, subprocess.SubprocessError):
        return {}
    resolved: dict[int, str] = {}
    cur_pid: int | None = None
    for line in out.splitlines():
        if line.startswith("p") and line[1:].isdigit():
            cur_pid = int(line[1:])
        elif line.startswith("n") and cur_pid is not None:
            resolved[cur_pid] = line[1:]
    return resolved
def under(path: str | Path | None, root: Path) -> bool:
    if not path:
        return False
    try:
        Path(path).resolve().relative_to(root.resolve())
        return True
    except (OSError, ValueError):
        return False
def pids_under(root: Path, *, agent_user: str | None = None, sandbox: Any = None) -> set[int]:
    """Processes whose cwd is inside root, without trusting their argv."""
    if sandbox is not None:
        return sandbox.pids_under(root)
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


def listening_pid_ports(
    *,
    agent_user: str | None = None,
    sandbox: Any = None,
) -> list[tuple[int, int]]:
    """Observe real TCP LISTEN sockets as ``(pid, port)`` pairs across UID/namespace boundaries.

    When a Linux namespace sandbox is active, reads ``/proc/net/tcp{,6}`` and
    ``/proc/<pid>/fd/*`` inside the sandbox so returned PIDs match the sandbox
    PID namespace used by ``pid_alive`` and ``process_cwd``. On non-sandboxed
    Linux with ``agent_user``, scans both the harness user and ``agent_user``.
    On macOS/non-``/proc`` hosts, falls back to ``lsof``/``ss``.
    """
    if sandbox is not None:
        return sandbox.listening_pid_ports()

    from oberth_eval.sandbox import (
        _PROC_LISTENING_SCAN_SCRIPT,
        parse_listening_pid_ports_output,
        parse_proc_net_tcp_listen,
    )

    found: set[tuple[int, int]] = set()
    proc_root = Path("/proc")
    if proc_root.is_dir():
        inodes: dict[str, int] = {}
        for tcp_path in (Path("/proc/net/tcp"), Path("/proc/net/tcp6")):
            try:
                inodes.update(parse_proc_net_tcp_listen(tcp_path.read_text(encoding="utf-8", errors="replace")))
            except OSError:
                continue
        if inodes:
            for entry in proc_root.iterdir():
                if not entry.name.isdigit():
                    continue
                try:
                    fds = list((entry / "fd").iterdir())
                except OSError:
                    continue
                pid_val = int(entry.name)
                for fd in fds:
                    try:
                        target = os.readlink(fd)
                    except OSError:
                        continue
                    if target.startswith("socket:[") and target.endswith("]"):
                        port = inodes.get(target[8:-1])
                        if port is not None:
                            found.add((pid_val, port))
        if agent_user:
            try:
                done = subprocess.run(
                    [_REAL_SUDO, "-n", "-u", agent_user, sys.executable, "-c", _PROC_LISTENING_SCAN_SCRIPT],
                    cwd=shared_temp_dir(agent_user),
                    capture_output=True, text=True, timeout=10, check=False,
                )
                found.update(parse_listening_pid_ports_output(done.stdout or ""))
            except (OSError, subprocess.SubprocessError):
                pass
        return sorted(found)

    lsof = shutil.which("lsof") or ("/usr/sbin/lsof" if Path("/usr/sbin/lsof").exists() else None)
    if lsof:
        try:
            proc = subprocess.run(
                [lsof, "-nP", "-iTCP", "-sTCP:LISTEN", "-Fn", "-Fp"],
                capture_output=True, text=True, errors="replace", timeout=10, check=False,
            )
            cur_pid: int | None = None
            for line in proc.stdout.splitlines():
                if line.startswith("p") and line[1:].isdigit():
                    cur_pid = int(line[1:])
                elif line.startswith("n") and cur_pid is not None:
                    m = re.search(r":(\d+)$", line[1:])
                    if m:
                        found.add((cur_pid, int(m.group(1))))
        except (OSError, subprocess.SubprocessError):
            pass
        if found:
            return sorted(found)

    if shutil.which("ss"):
        try:
            proc = subprocess.run(
                ["ss", "-ltnp"],
                capture_output=True, text=True, errors="replace", timeout=10, check=False,
            )
            for line in proc.stdout.splitlines():
                pm = re.search(r":(\d+)\s", line)
                pids = re.findall(r"pid=(\d+)", line)
                if pm and pids:
                    port = int(pm.group(1))
                    for p in pids:
                        found.add((int(p), port))
        except (OSError, subprocess.SubprocessError):
            pass
    return sorted(found)
def _alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except PermissionError:
        return True  # EPERM proves a live process owned by another UID
    except OSError:
        return False
def pid_alive(pid: int | None, *, sandbox: Any = None) -> bool:
    """Whether a recorded PID still names a live process.

    Judges use this when the arm has no engine document that could answer
    "is it still running": on the native arm the preserved PID *is* the
    observable fact, and it is the same fact the engine would report.
    """
    if not isinstance(pid, int) or pid <= 0:
        return False
    if sandbox is not None:
        return sandbox.pid_alive(pid)
    return _alive(pid)
def detect_exit_reaped_services(worktrees: dict[str, Path], *, sandbox: Any = None) -> list[str]:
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
            if isinstance(pid, int) and pid > 0 and not pid_alive(pid, sandbox=sandbox):
                found.add(str(doc.get("service") or path.stem))
    return sorted(found)
def _terminate_owned(
    pids: set[int],
    root: Path,
    *,
    agent_user: str | None = None,
    sandbox: Any = None,
) -> None:
    targets = [
        pid for pid in sorted(pids)
        if pid > 0 and under(process_cwd(pid, agent_user=agent_user, sandbox=sandbox), root)
    ]
    for pid in targets:
        _signal_pid(pid, signal.SIGTERM, agent_user=agent_user, sandbox=sandbox)
    deadline = time.time() + 3
    while time.time() < deadline and any(pid_alive(pid, sandbox=sandbox) for pid in targets):
        time.sleep(0.1)
    for pid in targets:
        if pid_alive(pid, sandbox=sandbox) and under(
            process_cwd(pid, agent_user=agent_user, sandbox=sandbox), root,
        ):
            _signal_pid(pid, signal.SIGKILL, agent_user=agent_user, sandbox=sandbox)
