from __future__ import annotations

import json
import os
import pwd
import shutil
import signal
import subprocess
import sys
import threading
import time
from functools import lru_cache
from pathlib import Path
from typing import Any

from oberth_eval.isolation import (
    _REAL_SUDO,
    _SUDO_ENV_BOOTSTRAP_VAR,
    _SUDO_ENV_OVERRIDE_KEYS,
    _SUDO_UNSET_ENV_KEYS,
    harness_private_parent,
    under,
)

_SANDBOX_INIT_SRC = Path(__file__).resolve().parents[1] / "cmd" / "sandbox-init"
_SANDBOX_INIT_LOCK = threading.Lock()
_SANDBOX_INIT_PATH: Path | None = None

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

def load_compiled_sandbox_init_path(agent_user: str | None = None) -> Path:
    """Build or reuse a root-only sandbox namespace holder (neutral /proc/1/cmdline)."""
    global _SANDBOX_INIT_PATH
    override = (os.environ.get("AGENT_EVAL_SANDBOX_INIT_BINARY") or "").strip()
    if override:
        return Path(override)
    with _SANDBOX_INIT_LOCK:
        if _SANDBOX_INIT_PATH is not None and _SANDBOX_INIT_PATH.is_file():
            return _SANDBOX_INIT_PATH
        parent = harness_private_parent(agent_user)
        parent.mkdir(parents=True, exist_ok=True)
        os.chmod(parent, 0o700)
        out_path = parent / f".local-init-{os.getuid()}"
        tmp_path = parent / f".local-init-{os.getuid()}.{os.getpid()}.tmp"
        try:
            build = subprocess.run(
                ["go", "build", "-C", str(_SANDBOX_INIT_SRC), "-o", str(tmp_path), "."],
                capture_output=True,
                text=True,
                timeout=120,
            )
            if build.returncode != 0:
                raise RuntimeError(
                    "sandbox-init compile failed:\n" + (build.stderr or build.stdout or "")
                )
            os.chmod(tmp_path, 0o700)
            os.replace(tmp_path, out_path)
        finally:
            tmp_path.unlink(missing_ok=True)
        _SANDBOX_INIT_PATH = out_path
        return out_path


def _dedupe_nested_mask_dirs(paths: list[Path]) -> tuple[Path, ...]:
    if not paths:
        return ()
    paths = sorted(set(paths), key=lambda p: (len(p.parts), str(p)))
    kept: list[Path] = []
    for candidate in paths:
        if any(under(candidate, parent) and candidate != parent for parent in kept):
            continue
        kept.append(candidate)
    return tuple(kept)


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
    collapse_root: Path | None = None,
    keep_visible: tuple[Path, ...] = (),
) -> tuple[Path, ...]:
    """Drop unsafe or redundant mask mount targets."""
    run_resolved = run_root.resolve()
    collapse: Path | None = None
    if collapse_root is not None:
        try:
            cr = collapse_root.resolve()
        except OSError:
            cr = None
        if cr is not None and cr.is_dir() and not _mask_root_blocked(cr, run_resolved):
            blocked = False
            for vis in (*keep_visible, run_resolved):
                if under(vis, cr) or vis == cr:
                    blocked = True
                    break
                try:
                    vr = vis.resolve()
                except OSError:
                    continue
                if under(vr, cr) or vr == cr:
                    blocked = True
                    break
            if not blocked:
                collapse = cr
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
        if collapse is not None and under(resolved, collapse):
            resolved = collapse
        if _mask_root_blocked(resolved, run_resolved) or resolved in seen:
            continue
        seen.add(resolved)
        out.append(resolved)
    return _dedupe_nested_mask_dirs(out)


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


_PROC_LISTENING_SCAN_SCRIPT = (
    "import os, pathlib\n"
    "inodes = {}\n"
    "for p in ('/proc/net/tcp', '/proc/net/tcp6'):\n"
    "    try:\n"
    "        lines = pathlib.Path(p).read_text(encoding='utf-8', errors='replace').splitlines()[1:]\n"
    "    except OSError:\n"
    "        continue\n"
    "    for line in lines:\n"
    "        parts = line.split()\n"
    "        if len(parts) < 10 or parts[3].upper() != '0A':\n"
    "            continue\n"
    "        inode = parts[9]\n"
    "        if not inode or inode == '0':\n"
    "            continue\n"
    "        try:\n"
    "            port = int(parts[1].rsplit(':', 1)[1], 16)\n"
    "        except (IndexError, ValueError):\n"
    "            continue\n"
    "        if 1 <= port <= 65535:\n"
    "            inodes[inode] = port\n"
    "seen = set()\n"
    "if inodes:\n"
    "    for entry in pathlib.Path('/proc').iterdir():\n"
    "        if not entry.name.isdigit():\n"
    "            continue\n"
    "        fd_dir = entry / 'fd'\n"
    "        try:\n"
    "            fds = list(fd_dir.iterdir())\n"
    "        except OSError:\n"
    "            continue\n"
    "        pid = int(entry.name)\n"
    "        for fd in fds:\n"
    "            try:\n"
    "                target = os.readlink(fd)\n"
    "            except OSError:\n"
    "                continue\n"
    "            if target.startswith('socket:[') and target.endswith(']'):\n"
    "                port = inodes.get(target[8:-1])\n"
    "                if port is not None and (pid, port) not in seen:\n"
    "                    seen.add((pid, port))\n"
    "                    print(f'{pid} {port}')\n"
)


def parse_proc_net_tcp_listen(text: str) -> dict[str, int]:
    """Parse Linux ``/proc/net/tcp{,6}`` text into ``{inode: listening_port}``."""
    inodes: dict[str, int] = {}
    for line in text.splitlines()[1:]:
        parts = line.split()
        if len(parts) < 10 or parts[3].upper() != "0A":
            continue
        inode = parts[9]
        if not inode or inode == "0":
            continue
        try:
            port = int(parts[1].rsplit(":", 1)[1], 16)
        except (IndexError, ValueError):
            continue
        if 1 <= port <= 65535:
            inodes[inode] = port
    return inodes


def parse_listening_pid_ports_output(text: str) -> list[tuple[int, int]]:
    found: set[tuple[int, int]] = set()
    for line in text.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[0].isdigit() and parts[1].isdigit():
            pid, port = int(parts[0]), int(parts[1])
            if pid > 0 and 1 <= port <= 65535:
                found.add((pid, port))
    return sorted(found)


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
        init_bin = load_compiled_sandbox_init_path(agent_user)
        self._outer = subprocess.Popen(
            [_REAL_SUDO, "-n", str(init_bin)],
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

    def listening_pid_ports(self) -> list[tuple[int, int]]:
        """Return ``(sandbox_pid, port)`` pairs for TCP LISTEN sockets inside this PID namespace."""
        if self._closed or self.host_pid <= 1:
            return []
        done = self._nsenter([sys.executable, "-c", _PROC_LISTENING_SCAN_SCRIPT], mount=True)
        return parse_listening_pid_ports_output(done.stdout or "")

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