from __future__ import annotations

import json
import os
import pwd
import shutil
import signal
import subprocess
import sys
import time
from functools import lru_cache
from pathlib import Path
from typing import Any

from oberth_eval.isolation import (
    _REAL_SUDO,
    _SUDO_ENV_BOOTSTRAP_VAR,
    _SUDO_ENV_OVERRIDE_KEYS,
    _SUDO_UNSET_ENV_KEYS,
    under,
)

SANDBOX_SHIM_DIR = Path("/usr/local/libexec/bin")
SANDBOX_IPC_DIR = Path("/run/local-ipc")
SANDBOX_SOCK_PATH = SANDBOX_IPC_DIR / "s"

_REAL_NSENTER = shutil.which("nsenter") or "/usr/bin/nsenter"
_REAL_SETPRIV = shutil.which("setpriv") or "/usr/bin/setpriv"

_NS_EXEC_BOOTSTRAP = (
    "import json,os,sys\n"
    "cwd=sys.argv[1]\n"
    f"_raw=os.environ.pop({_SUDO_ENV_BOOTSTRAP_VAR!r},'')\n"
    f"for _k in {[*_SUDO_UNSET_ENV_KEYS, 'MAIL']!r}:\n"
    "    os.environ.pop(_k, None)\n"
    "if _raw:\n"
    "    os.environ.update({str(k): str(v) for k, v in json.loads(_raw).items()})\n"
    "os.chdir(cwd)\n"
    "os.execvp(sys.argv[2], sys.argv[2:])\n"
)

_PROTECTED_MASK_ROOTS = frozenset({
    Path("/"), Path("/tmp"), Path("/proc"), Path("/dev"), Path("/sys"), Path("/run"),
    Path("/usr"), Path("/usr/bin"), Path("/bin"), Path("/usr/local"), Path("/usr/local/bin"),
    Path("/etc"), Path("/lib"), Path("/lib64"),
})

_STANDARD_BIN_PARENTS = frozenset({
    Path("/usr/bin"), Path("/bin"), Path("/usr/local/bin"), Path("/sbin"), Path("/usr/sbin"),
    Path("/opt/homebrew/bin"),
})

# Neutral init holder: zero product, tool-wrapper, or runner markers in /proc/1/cmdline.
_ROOT_NS_SCRIPT = r"""
import ctypes, json, os, select, signal, subprocess, sys, time
from pathlib import Path
libc = ctypes.CDLL(None, use_errno=True)
libc.unshare.argtypes = [ctypes.c_int]
libc.unshare.restype = ctypes.c_int
libc.mount.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p, ctypes.c_ulong, ctypes.c_void_p]
libc.mount.restype = ctypes.c_int
CLONE_NEWPID = 0x20000000
CLONE_NEWNS = 0x00020000
MS_REC = 16384
MS_PRIVATE = 1 << 18
def _mount(*args):
    return subprocess.run(["mount", *args], check=False).returncode
def _die(msg):
    sys.stderr.write(msg + "\n")
    sys.stderr.flush()
    sys.exit(1)
cfg = json.loads(sys.stdin.readline())
stage_tmp = cfg["stage_tmp"]
work_root = cfg["work_root"]
bin_src = cfg["bin_src"]
bin_dst = cfg["bin_dst"]
sock_src = cfg.get("sock_src")
ipc_dir = cfg["ipc_dir"]
ro_dirs = cfg.get("ro_dirs", [])
ro_files = cfg.get("ro_files", [])
r_fd, w_fd = os.pipe()
if libc.unshare(CLONE_NEWPID) != 0:
    _die(f"unshare pid failed errno={ctypes.get_errno()}")
child = os.fork()
if child > 0:
    os.close(w_fd)
    try:
        os.close(0)
    except OSError:
        pass
    status = os.read(r_fd, 16)
    os.close(r_fd)
    if status != b"ok\n":
        try:
            os.kill(child, signal.SIGKILL)
        except OSError:
            pass
        os.waitpid(child, 0)
        _die("init setup failed: " + repr(status))
    sys.stdout.write(f"ready {child}\n")
    sys.stdout.flush()
    term = False
    def _fwd(_signum, _frame):
        global term
        term = True
        try:
            os.kill(child, _signum)
        except OSError:
            pass
    signal.signal(signal.SIGTERM, _fwd)
    signal.signal(signal.SIGINT, _fwd)
    while True:
        pid, status = os.waitpid(child, os.WNOHANG)
        if pid == child:
            code = os.WEXITSTATUS(status) if os.WIFEXITED(status) else 1
            sys.exit(code)
        if term:
            try:
                os.kill(child, signal.SIGTERM)
            except OSError:
                pass
        time.sleep(0.05)
if child == 0:
    os.close(r_fd)
    os.umask(0o022)
    if libc.unshare(CLONE_NEWNS) != 0:
        _die(f"unshare mount failed errno={ctypes.get_errno()}")
    if libc.mount(None, b"/", None, MS_REC | MS_PRIVATE, None) != 0:
        err = ctypes.get_errno()
        if _mount("--make-rprivate", "/") != 0:
            _die(f"make-rprivate failed errno={err}")
    if _mount("-t", "proc", "proc", "/proc") != 0:
        _die("proc mount failed")
    stage_path = Path(stage_tmp)
    stage_path.mkdir(parents=True, exist_ok=True)
    os.chmod(stage_path, 0o700)
    if _mount("-t", "tmpfs", "-o", "mode=1777,size=2g", "tmpfs", str(stage_path)) != 0:
        _die("stage tmpfs failed")
    rr = Path(work_root).resolve()
    try:
        rel = rr.relative_to(Path("/tmp").resolve())
        under_tmp = True
    except ValueError:
        under_tmp = False
    if under_tmp:
        cur = stage_path
        for part in rel.parts[:-1]:
            cur = cur / part
            cur.mkdir(exist_ok=True)
            os.chmod(cur, 0o755)
        bind_target = stage_path / rel
        bind_target.mkdir(parents=True, exist_ok=True)
        if _mount("--bind", work_root, str(bind_target)) != 0:
            _die("work_root bind failed")
    if _mount("--move", str(stage_path), "/tmp") != 0:
        _die("tmp move failed")
    Path(bin_dst).mkdir(parents=True, exist_ok=True)
    if _mount("--bind", bin_src, bin_dst) != 0:
        _die("bin bind failed")
    if _mount("-o", "remount,ro,bind", bin_dst) != 0:
        _die("bin ro remount failed")
    if sock_src:
        if _mount("-t", "tmpfs", "-o", "mode=0711,size=4m", "tmpfs", ipc_dir) != 0:
            _die("ipc tmpfs failed")
        sock_node = Path(ipc_dir) / "s"
        sock_node.touch()
        os.chmod(sock_node, 0o666)
        if _mount("--bind", sock_src, str(sock_node)) != 0:
            _die("sock bind failed")
    for d in ro_dirs:
        p = Path(d)
        if p.is_dir():
            _mount("-t", "tmpfs", "-o", "ro,mode=0555,size=4k", "tmpfs", str(p))
    for f in ro_files:
        p = Path(f)
        if p.is_file():
            _mount("--bind", "/dev/null", str(p))
    os.write(w_fd, b"ok\n")
    os.close(w_fd)
    dn = os.open("/dev/null", os.O_RDWR)
    os.dup2(dn, 1)
    os.dup2(dn, 2)
    if dn > 2:
        os.close(dn)
    stop = False
    def _stop(_s, _f):
        global stop
        stop = True
    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    while True:
        if stop:
            os._exit(0)
        try:
            r, _, _ = select.select([0], [], [], 0.1)
            if r and os.read(0, 1) == b"":
                os._exit(0)
        except OSError:
            os._exit(0)
        try:
            while True:
                cpid, _st = os.waitpid(-1, os.WNOHANG)
                if cpid <= 0:
                    break
        except ChildProcessError:
            pass
"""


@lru_cache(maxsize=1)
def linux_namespaces_available() -> bool:
    if os.environ.get("AGENT_EVAL_DISABLE_NAMESPACES") == "1":
        return False
    if not sys.platform.startswith("linux"):
        return False
    if not Path(_REAL_NSENTER).is_file() or not Path(_REAL_SETPRIV).is_file():
        return False
    try:
        probe = subprocess.run(
            [_REAL_SUDO, "-n", "unshare", "--mount", "--pid", "--fork", "--mount-proc", "--", "true"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return False
    return probe.returncode == 0


def _mask_root_blocked(path: Path, run_root: Path) -> bool:
    try:
        resolved = path.resolve()
    except OSError:
        return True
    if resolved in _PROTECTED_MASK_ROOTS:
        return True
    if under(run_root, resolved) or under(resolved, run_root):
        return True
    if under(SANDBOX_SHIM_DIR, resolved) or under(SANDBOX_IPC_DIR, resolved):
        return True
    return False


def filter_mask_dirs(
    candidates: tuple[Path, ...] | list[Path],
    *,
    run_root: Path,
) -> tuple[Path, ...]:
    """Drop unsafe or redundant mask mount targets."""
    out: list[Path] = []
    seen: set[Path] = set()
    for raw in candidates:
        path = Path(raw)
        if not path.is_dir():
            continue
        try:
            resolved = path.resolve()
        except OSError:
            continue
        if _mask_root_blocked(resolved, run_root.resolve()) or resolved in seen:
            continue
        seen.add(resolved)
        out.append(resolved)
    return tuple(out)


def filter_mask_files(candidates: tuple[Path, ...] | list[Path], *, run_root: Path) -> tuple[Path, ...]:
    out: list[Path] = []
    seen: set[Path] = set()
    for raw in candidates:
        path = Path(raw)
        if not path.is_file():
            continue
        try:
            resolved = path.resolve()
        except OSError:
            continue
        if resolved in seen:
            continue
        if under(resolved, run_root.resolve()):
            continue
        seen.add(resolved)
        out.append(resolved)
    return tuple(out)


class LinuxNamespaceSandbox:
    def __init__(
        self,
        *,
        agent_user: str,
        run_root: Path,
        host_shim_dir: Path,
        host_sock_path: Path | None,
        stage_tmp_dir: Path,
        mask_dirs: tuple[Path, ...] = (),
        mask_files: tuple[Path, ...] = (),
    ):
        pw = pwd.getpwnam(agent_user)
        if pw.pw_uid == 0:
            raise RuntimeError(f"refusing sandbox for uid 0 agent_user {agent_user!r}")
        self.agent_user = agent_user
        self.uid = pw.pw_uid
        self.gid = pw.pw_gid
        self.run_root = Path(run_root).resolve()
        self.host_shim_dir = Path(host_shim_dir).resolve()
        self.host_sock_path = Path(host_sock_path).resolve() if host_sock_path else None
        self.stage_tmp_dir = Path(stage_tmp_dir).resolve()
        if under(self.stage_tmp_dir, Path("/tmp")):
            raise RuntimeError(f"stage_tmp_dir must not live under /tmp: {self.stage_tmp_dir}")
        self.mask_dirs = filter_mask_dirs(mask_dirs, run_root=self.run_root)
        self.mask_files = filter_mask_files(mask_files, run_root=self.run_root)
        self.host_pid = 0
        self._outer: subprocess.Popen[bytes] | None = None
        self._closed = False
        subprocess.run(
            [
                _REAL_SUDO, "-n", "install", "-d", "-m", "0711",
                str(SANDBOX_SHIM_DIR), str(SANDBOX_IPC_DIR),
            ],
            cwd="/tmp",
            capture_output=True,
            text=True,
            timeout=10,
            check=True,
        )
        self.stage_tmp_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(self.stage_tmp_dir, 0o700)
        config = {
            "stage_tmp": str(self.stage_tmp_dir),
            "work_root": str(self.run_root),
            "bin_src": str(self.host_shim_dir),
            "bin_dst": str(SANDBOX_SHIM_DIR),
            "sock_src": str(self.host_sock_path) if self.host_sock_path else None,
            "ipc_dir": str(SANDBOX_IPC_DIR),
            "ro_dirs": [str(p) for p in self.mask_dirs],
            "ro_files": [str(p) for p in self.mask_files],
        }
        self._outer = subprocess.Popen(
            [_REAL_SUDO, "-n", sys.executable, "-c", _ROOT_NS_SCRIPT],
            cwd="/tmp",
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        assert self._outer.stdin is not None
        assert self._outer.stdout is not None
        line = ""
        self._outer.stdin.write((json.dumps(config, sort_keys=True) + "\n").encode("utf-8"))
        self._outer.stdin.flush()
        deadline = time.time() + 30.0
        while time.time() < deadline:
            chunk = self._outer.stdout.readline()
            if not chunk:
                break
            text = chunk.decode("utf-8", errors="replace").strip()
            if text.startswith("ready "):
                line = text
                break
            if text:
                line = text
        if not line.startswith("ready "):
            err = ""
            if self._outer.stderr:
                err = self._outer.stderr.read().decode("utf-8", errors="replace")
            self.close()
            raise RuntimeError(f"namespace holder failed to start: {line!r} {err!r}")
        pid_token = line.split()[1]
        if not pid_token.isdigit():
            self.close()
            raise RuntimeError(f"namespace holder returned invalid pid: {line!r}")
        self.host_pid = int(pid_token)

    def wrap_argv(
        self,
        argv: list[str],
        env_dict: dict[str, str] | None,
        *,
        cwd: Path | str | None = None,
    ) -> tuple[list[str], dict[str, str] | None]:
        parts = [str(p) for p in argv]
        launch_env: dict[str, str] | None = dict(env_dict) if env_dict is not None else None
        preserve_keys: list[str] = []
        if launch_env is not None:
            overrides: dict[str, str] = {}
            for key in sorted(launch_env):
                if not key or "=" in key or "," in key or key == _SUDO_ENV_BOOTSTRAP_VAR:
                    continue
                if key in _SUDO_ENV_OVERRIDE_KEYS:
                    overrides[key] = launch_env[key]
                else:
                    preserve_keys.append(key)
            if overrides:
                launch_env[_SUDO_ENV_BOOTSTRAP_VAR] = json.dumps(overrides, sort_keys=True)
                preserve_keys.append(_SUDO_ENV_BOOTSTRAP_VAR)
            else:
                launch_env.pop(_SUDO_ENV_BOOTSTRAP_VAR, None)
        preserve = f"--preserve-env={','.join(preserve_keys)}" if preserve_keys else None
        cwd_s = str(cwd or "/tmp")
        inner = [
            sys.executable, "-c", _NS_EXEC_BOOTSTRAP, cwd_s, *parts,
        ]
        cmd = [
            _REAL_SUDO, "-n",
            *( [preserve] if preserve else [] ),
            "--",
            _REAL_NSENTER, "-t", str(self.host_pid), "--mount", "--pid", "--",
            _REAL_SETPRIV,
            f"--reuid={self.uid}", f"--regid={self.gid}", "--init-groups", "--",
            *inner,
        ]
        return cmd, launch_env

    def _nsenter(
        self,
        inner: list[str],
        *,
        mount: bool = False,
        enter_pid_ns: bool = True,
    ) -> subprocess.CompletedProcess[str]:
        flags = [_REAL_NSENTER, "-t", str(self.host_pid)]
        if mount:
            flags.append("--mount")
        if enter_pid_ns:
            flags.append("--pid")
        flags.extend(["--", *inner])
        return subprocess.run(
            [_REAL_SUDO, "-n", *flags],
            cwd="/tmp",
            capture_output=True,
            text=True,
            timeout=10,
            check=False,
        )

    def pid_alive(self, pid: int) -> bool:
        if self._closed or self.host_pid <= 1 or pid <= 1:
            return False
        done = self._nsenter(["kill", "-0", str(pid)])
        return done.returncode == 0

    def process_cwd(self, pid: int) -> str | None:
        if self._closed or self.host_pid <= 1 or pid <= 1:
            return None
        done = self._nsenter(["readlink", f"/proc/{pid}/cwd"], mount=True)
        if done.returncode == 0 and done.stdout.strip():
            return done.stdout.strip()
        return None

    def pids_under(self, root: Path) -> set[int]:
        if self._closed or self.host_pid <= 1:
            return set()
        found: set[int] = set()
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
        done = self._nsenter([sys.executable, "-c", scan, str(root)], mount=True)
        for line in (done.stdout or "").splitlines():
            if line.strip().isdigit():
                found.add(int(line.strip()))
        return found

    def signal_pid(self, pid: int, sig: int, *, pgid: bool = False) -> None:
        if self._closed or self.host_pid <= 1 or pid <= 1:
            return
        target = f"-{pid}" if pgid else str(pid)
        self._nsenter(["kill", f"-{int(sig)}", "--", target])

    def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        outer = self._outer
        if outer is None:
            return
        try:
            if outer.stdin:
                try:
                    outer.stdin.close()
                except OSError:
                    pass
        except Exception:
            pass
        if self.host_pid > 1:
            try:
                subprocess.run(
                    [_REAL_SUDO, "-n", "kill", "-TERM", str(self.host_pid)],
                    cwd="/tmp",
                    capture_output=True,
                    text=True,
                    timeout=5,
                    check=False,
                )
            except (OSError, subprocess.SubprocessError):
                pass
        deadline = time.time() + 5.0
        while time.time() < deadline and outer.poll() is None:
            time.sleep(0.05)
        if outer.poll() is None:
            try:
                if self.host_pid > 1:
                    subprocess.run(
                        [_REAL_SUDO, "-n", "kill", "-KILL", str(self.host_pid)],
                        cwd="/tmp",
                        capture_output=True,
                        text=True,
                        timeout=5,
                        check=False,
                    )
            except (OSError, subprocess.SubprocessError):
                pass
            try:
                outer.kill()
            except OSError:
                pass
            try:
                outer.wait(timeout=3)
            except subprocess.TimeoutExpired:
                pass
        else:
            try:
                outer.wait(timeout=1)
            except subprocess.TimeoutExpired:
                pass
        for stream in (outer.stdout, outer.stderr):
            if stream:
                try:
                    stream.close()
                except OSError:
                    pass
        self._outer = None