#!/usr/bin/env python3
"""Exercise the real v5 CLI + Berth Kernel with disposable native API & worker fixtures.

Windows uses a unique named pipe; Unix uses a private socket. Verifies:
- Berth Kernel start/status/stop/restart rehydration,
- Native API (port: auto) + no-port worker startup and identity files,
- Idempotent `oberth up` preserving running PIDs,
- Direct `oberth sense` when kernel is stopped,
- Scoped `oberth down --force` terminating owned processes while preserving unrelated listeners.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import uuid

FIXTURE_SOURCE = r'''package main
import (
 "encoding/json"
 "fmt"
 "net"
 "net/http"
 "os"
 "path/filepath"
 "time"
)
func main() {
 if len(os.Args) != 2 { os.Exit(2) }
 mode := os.Args[1]
 time.AfterFunc(90*time.Second, func(){os.Exit(124)})
 go func(){ for { if _,err:=os.Stat("stop-"+mode);err==nil {os.Exit(0)};time.Sleep(50*time.Millisecond) } }()
 identity:=map[string]any{"pid":os.Getpid(),"mode":mode}
 if mode == "api" {
  listener,err:=net.Listen("tcp","127.0.0.1:"+os.Getenv("PORT"));if err!=nil {panic(err)}
  identity["port"]=listener.Addr().(*net.TCPAddr).Port
  raw,_:=json.Marshal(identity);if err:=os.WriteFile(filepath.Join("identity-"+mode+".json"),raw,0600);err!=nil{panic(err)}
  fmt.Println("fixture API ready")
  http.Serve(listener,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){w.Write([]byte("fixture-ok"))}))
 } else if mode == "worker" {
  raw,_:=json.Marshal(identity);if err:=os.WriteFile("identity-worker.json",raw,0600);err!=nil{panic(err)}
  fmt.Println("fixture worker ready")
  select{}
 } else {os.Exit(2)}
}
'''


class WindowsFixtureHandles:
    """Hold exact kernel process handles on Windows without ever guessing PIDs."""
    def __init__(self, executable: Path, identities: dict):
        self.handles = []
        self.kernel = None
        if os.name != "nt":
            return
        import ctypes
        from ctypes import wintypes
        kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        self.kernel = kernel
        kernel.OpenProcess.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
        kernel.OpenProcess.restype = wintypes.HANDLE
        kernel.CloseHandle.argtypes = [wintypes.HANDLE]
        kernel.WaitForSingleObject.argtypes = [wintypes.HANDLE, wintypes.DWORD]
        kernel.WaitForSingleObject.restype = wintypes.DWORD
        kernel.TerminateProcess.argtypes = [wintypes.HANDLE, wintypes.UINT]
        kernel.QueryFullProcessImageNameW.argtypes = [wintypes.HANDLE, wintypes.DWORD, wintypes.LPWSTR, ctypes.POINTER(wintypes.DWORD)]
        try:
            for identity in identities.values():
                handle = kernel.OpenProcess(0x00100000 | 0x1000 | 0x0001, False, identity["pid"])
                if not handle:
                    raise OSError(ctypes.get_last_error(), "cannot hold fixture process")
                path, size = ctypes.create_unicode_buffer(32768), wintypes.DWORD(32768)
                if not kernel.QueryFullProcessImageNameW(handle, 0, path, ctypes.byref(size)) or not os.path.samefile(path.value, executable):
                    kernel.CloseHandle(handle)
                    raise RuntimeError("fixture PID does not identify our generated executable")
                self.handles.append(handle)
        except BaseException:
            self.close()
            raise

    def assert_exited(self):
        if self.kernel is not None:
            for handle in self.handles:
                if self.kernel.WaitForSingleObject(handle, 5000) != 0:
                    raise RuntimeError("scoped down did not terminate the owned Windows fixture process")

    def close(self):
        if self.kernel is not None:
            for handle in self.handles:
                if self.kernel.WaitForSingleObject(handle, 1000) == 258:
                    self.kernel.TerminateProcess(handle, 125)
                    self.kernel.WaitForSingleObject(handle, 5000)
                self.kernel.CloseHandle(handle)
        self.handles.clear()


def wait_until(label, operation, timeout=18):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            last = operation()
            if last:
                return last
        except (OSError, ValueError, subprocess.SubprocessError):
            pass
        time.sleep(0.15)
    raise RuntimeError(f"{label} did not reach its expected state (last result: {last!r})")


def verify(binary: Path, workspace: Path) -> dict:
    home = workspace / "home"
    project = home / "project with spaces"
    project.mkdir(parents=True)
    state = home / ".option-berth"
    state.mkdir(mode=0o700)
    pipe = r"\\.\pipe\oberth-kernel-" + uuid.uuid4().hex if os.name == "nt" else str(workspace / "k.sock")
    env = dict(os.environ)
    for key in list(env):
        if key.startswith("BERTH_") or key.startswith("OBERTH_"):
            env.pop(key)
    env.update(
        HOME=str(home),
        USERPROFILE=str(home),
        BERTH_HOME=str(state),
        BERTH_KERNEL_SOCKET=pipe,
        BERTH_PROXY_PORT="0",
        BERTH_NO_KERNEL="1",
        XDG_RUNTIME_DIR="",
        GIT_CONFIG_NOSYSTEM="1",
    )
    source = workspace / "fixture.go"
    source.write_text(FIXTURE_SOURCE, encoding="utf-8")
    fixture = project / ("fixture.exe" if os.name == "nt" else "fixture")
    subprocess.run(["go", "build", "-o", str(fixture), str(source)], check=True, timeout=60)
    cmd = ".\\fixture.exe" if os.name == "nt" else "./fixture"
    (project / "oberth.yaml").write_text(
        "name: native-lifecycle\nservices:\n"
        f"  - name: api\n    cmd: {cmd} api\n    port: auto\n"
        f"  - name: worker\n    cmd: {cmd} worker\n",
        encoding="utf-8",
    )
    sentinel = socket.socket()
    sentinel.bind(("127.0.0.1", 0))
    sentinel.listen()
    sentinel_port = sentinel.getsockname()[1]
    kernels = []
    owned = None
    log = (workspace / "kernel.log").open("wb")

    def cli(*arguments, cwd=project, accept_failure=False):
        result = subprocess.run([str(binary), *arguments], cwd=cwd, env=env, capture_output=True, text=True, timeout=25)
        if result.returncode and not accept_failure:
            raise RuntimeError(
                f"CLI {' '.join(arguments[:2])} failed ({result.returncode}): "
                f"stdout={result.stdout[:600]!r} stderr={result.stderr[:500]!r}"
            )
        return json.loads(result.stdout) if result.stdout.strip() else {}

    def sense():
        return cli("sense", "--json")

    def running():
        doc = sense()
        nodes = {item["name"]: item for item in doc.get("nodes", [])}
        return nodes if nodes.get("api", {}).get("ready") and nodes.get("worker", {}).get("ready") else False

    def start_kernel():
        process = subprocess.Popen([str(binary), "kernel", "run", "--idle-timeout=-1s"], cwd=home, env=env, stdout=log, stderr=log)
        kernels.append(process)
        wait_until("berth kernel readiness", lambda: cli("kernel", "status", "--json", cwd=home, accept_failure=True).get("running") is True)
        return process

    try:
        first = start_kernel()
        up = cli("up", "--wait", "--json")
        if not up.get("ok"):
            raise RuntimeError(f"up reported failure: {up}")
        nodes = wait_until("native API and no-port worker", running)
        identity = wait_until("fixture startup identity files", lambda: {
            mode: json.loads((project / f"identity-{mode}.json").read_text()) for mode in ("api", "worker")
        })
        owned = WindowsFixtureHandles(fixture, identity)
        port = identity["api"]["port"]
        nodes = wait_until("observed API port readiness", lambda: (v if (v := running()) and port in (v["api"].get("ports") or []) else False))
        if nodes["worker"].get("ports"):
            raise RuntimeError("no-port worker should not report listening ports")

        # Repeated `up` must be idempotent and preserve running PIDs.
        cli("up", "--wait", "--json")
        again = {mode: json.loads((project / f"identity-{mode}.json").read_text()) for mode in identity}
        if again != identity:
            raise RuntimeError("idempotent up restarted a running native service")

        # Stop kernel; direct in-process `sense` must still observe both running nodes.
        cli("kernel", "stop", "--json", cwd=home)
        first.wait(timeout=10)
        if not wait_until("direct sense after kernel stop", running):
            raise RuntimeError("direct sense lost native workers after kernel stop")

        # Restart kernel; live services remain untouched.
        start_kernel()
        wait_until("kernel restart rehydrates services", running)
        rehydrated = {mode: json.loads((project / f"identity-{mode}.json").read_text()) for mode in identity}
        if rehydrated != identity:
            raise RuntimeError("kernel restart replaced a running service")

        # Scoped down terminates owned processes and leaves unrelated sentinel listener alive.
        down = cli("down", "--force", "--json")
        if not down.get("ok"):
            raise RuntimeError(f"scoped native down failed: {down}")

        def stopped():
            nodes_list = sense().get("nodes", [])
            return {n.get("name") for n in nodes_list} == {"api", "worker"} and all(not n.get("ready") for n in nodes_list)

        wait_until("service stop observation", stopped)

        def port_closed():
            probe = socket.socket()
            probe.settimeout(0.2)
            try:
                return probe.connect_ex(("127.0.0.1", port)) != 0
            finally:
                probe.close()

        wait_until("real API socket closure", port_closed)
        owned.assert_exited()
        with socket.create_connection(("127.0.0.1", sentinel_port), timeout=1):
            pass
        print("PASS: native API/no-port worker, idempotent up, direct sense, kernel rehydration, scoped down and unrelated listener survival")
        return {"platform": os.name, "api_port": port, "checks": 7}
    finally:
        for mode in ("api", "worker"):
            (project / ("stop-" + mode)).touch()
        try:
            cli("down", "--force", "--json", accept_failure=True)
        except Exception:
            pass
        try:
            cli("kernel", "stop", "--json", cwd=home, accept_failure=True)
        except Exception:
            pass
        for process in kernels:
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
        if owned is not None:
            owned.close()
        sentinel.close()
        log.close()
        time.sleep(0.3)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True)
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    if not binary.is_file():
        parser.error("binary must be a built executable")
    with tempfile.TemporaryDirectory(prefix="ol-", dir=tempfile.gettempdir()) as directory:
        verify(binary, Path(directory))
