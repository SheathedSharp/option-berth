#!/usr/bin/env python3
"""Read-only production CLI naming regression for Option-Berth v5; never starts a Kernel.

Only an explicitly supplied candidate binary is used. Environment is built from
an allowlist, not copied from the caller; HOME/state/socket are disposable.
"""
import argparse
import json
import os
import pathlib
import subprocess
import tempfile
import uuid


def check(binary):
    results = []
    with tempfile.TemporaryDirectory(prefix="oberth-naming-cli-", dir="/tmp" if os.name != "nt" else None) as tmp:
        root = pathlib.Path(tmp)
        home, state = root / "home", root / "state"
        home.mkdir()
        state.mkdir()
        sock = (
            str(root / "kernel.sock")
            if os.name != "nt"
            else r"\\.\pipe\oberth-kernel-naming-" + uuid.uuid4().hex
        )
        env = {
            "PATH": "/usr/bin:/bin:/usr/sbin:/sbin" if os.name != "nt" else os.environ.get("SystemRoot", r"C:\Windows") + r"\System32",
            "HOME": str(home),
            "USERPROFILE": str(home),
            "SHELL": str(home / "no-login-shell"),
            "XDG_CONFIG_HOME": str(home / ".config"),
            "XDG_RUNTIME_DIR": "",
            "BERTH_HOME": str(state),
            "BERTH_KERNEL_SOCKET": sock,
            "BERTH_NO_KERNEL": "1",
            "NO_COLOR": "1",
            "TERM": "dumb",
        }
        if os.name == "nt":
            env["SystemRoot"] = os.environ.get("SystemRoot", r"C:\Windows")
            env["TEMP"] = env["TMP"] = str(root)

        def run(args, code=0, extra=None):
            command_env = dict(env)
            command_env.update(extra or {})
            proc = subprocess.run(
                [str(binary), *args],
                cwd=home,
                env=command_env,
                capture_output=True,
                text=True,
                timeout=10,
            )
            if proc.returncode != code:
                raise AssertionError(f"{args}: exit {proc.returncode}, expected {code}; stdout={proc.stdout} stderr={proc.stderr}")
            results.append({"args": args, "exit": proc.returncode})
            return proc

        help_text = run(["--help"]).stdout
        assert "kernel" in help_text and "sense" in help_text and "verify" in help_text
        kernel_help = run(["kernel", "--help"]).stdout
        for leaf in ("run", "status", "stop", "path", "log"):
            assert any(line.split()[:1] == [leaf] for line in kernel_help.splitlines()), leaf
        path = json.loads(run(["kernel", "path", "--json"]).stdout)
        assert path.get("socket") == sock
        stopped = run(["kernel", "status", "--json"], code=1)
        assert json.loads(stopped.stdout)["running"] is False
        assert not stopped.stderr.strip(), "JSON status must not mix in diagnostics"
        for key in ("BERTH_SOCKET", "BERTH_NO_AUTOSTART"):
            proc = run(["kernel", "status", "--json"], code=2, extra={key: "retired-private-value"})
            assert not proc.stdout.strip()
            assert key in proc.stderr
            assert "retired-private-value" not in proc.stderr
        doctor = run(["doctor", "--only", "kernel_reachable", "--json"], code=1)
        rows = json.loads(doctor.stdout)
        assert rows["ok"] is False
        assert any(c["id"] == "kernel_reachable" for c in rows["checks"])
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=pathlib.Path, required=True)
    args = parser.parse_args()
    result = check(args.binary.resolve(strict=True))
    print(json.dumps({"checks": result, "kernel_started": False}, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
