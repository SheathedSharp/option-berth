"""Real Linux cross-UID isolation integration tests for Agent Eval.

Activated when ``AGENT_EVAL_ISOLATION_USER`` names an unprivileged Linux user
reachable via ``sudo -n -u <user>`` (provisioned in CI on ``ubuntu-24.04`` and
in ``agent-eval.yml`` before any model call). Skips cleanly when unset so
ordinary local unit-test runs on macOS or non-sudo hosts stay green.

Every assertion here corresponds to a real production isolation pitfall:
  1. PAM (``pam_systemd``) injecting caller's ``XDG_RUNTIME_DIR=/run/user/<uid>``
     or ``sudoers`` resetting ``HOME`` / ``PATH`` / ``TMPDIR``.
  2. ``oberth runtime service`` tightening ``BERTH_HOME`` to ``0700`` owned by
     ``agent_user`` and subsequent harness writes/reads (``config.yaml``,
     delivery ``lease.json``, local notes).
  3. Harness running from a ``0700`` private ``cwd`` (e.g., locked ``source/``)
     while spawning ``sudo -n -u <agent_user>`` helpers.
  4. OS-enforced ``0700`` denial on harness files, ``actions.ndjson``, ``logs/``,
     and ``0755`` tamper protection on ``shims/``.
  5. Cross-UID ``pid_alive`` (``EPERM``), ``process_cwd``, ``pids_under``,
     ``HeldListener``, ``start_native_process``, and full teardown cleanup.
"""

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
import unittest
from pathlib import Path
from typing import Any

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
_TESTS_ROOT = str(Path(__file__).resolve().parent)
for _path in (_EVAL_ROOT, _TESTS_ROOT):
    if _path not in sys.path:
        sys.path.insert(0, _path)

import lib_compat as lib  # noqa: E402
import oberth_eval.runner as agent_eval  # noqa: E402
import oberth_eval.models as models_lib
from oberth_eval.sandbox import SANDBOX_SHIM_DIR, SANDBOX_SOCK_PATH, linux_namespaces_available

ROOT = Path(__file__).resolve().parents[2]
ISOLATION_USER = (os.environ.get("AGENT_EVAL_ISOLATION_USER") or "").strip()


def _find_binary() -> Path | None:
    for raw in (
        os.environ.get("OBERTH_BIN"),
        "/usr/local/libexec/rt-bin/oberth",
        "/usr/local/libexec/oberth/oberth",
        str(ROOT / "bin" / "oberth"),
    ):
        if raw:
            candidate = Path(raw)
            if candidate.is_file() and os.access(candidate, os.X_OK):
                return candidate
    return None


@unittest.skipUnless(
    sys.platform.startswith("linux") and bool(ISOLATION_USER),
    "requires Linux with AGENT_EVAL_ISOLATION_USER configured for sudo -n -u",
)
class LinuxUnprivilegedIsolationTests(unittest.TestCase):
    """End-to-end verification under a real unprivileged Linux user."""

    def setUp(self) -> None:
        self.binary = _find_binary()
        if self.binary is None:
            self.fail("AGENT_EVAL_ISOLATION_USER is set, but no executable oberth binary was found")
        self.user = ISOLATION_USER

    def _assert_detached_agent_process(
        self,
        env: lib.ScenarioEnv,
        pid: int,
        launcher_proc: subprocess.Popen[Any],
        *,
        log_path: Path | None = None,
    ) -> None:
        self.assertIsNotNone(launcher_proc.poll(), "sudo launcher parent must exit and be reaped")
        probe = (
            "import json, os, pathlib, subprocess, sys\n"
            "target = int(sys.argv[1])\n"
            "launcher_pid = int(sys.argv[2])\n"
            "expect_log = sys.argv[3] or ''\n"
            "bad = []\n"
            "rows = {}\n"
            "out = subprocess.check_output(['ps', '-eo', 'pid,ppid,user,args'], text=True, errors='replace')\n"
            "for line in out.splitlines()[1:]:\n"
            "    if not line.strip():\n"
            "        continue\n"
            "    parts = line.split(None, 3)\n"
            "    if len(parts) < 4:\n"
            "        continue\n"
            "    pid_s, ppid_s, user, args = parts\n"
            "    try:\n"
            "        pid_i, ppid_i = int(pid_s), int(ppid_s)\n"
            "    except ValueError:\n"
            "        continue\n"
            "    rows[pid_i] = (ppid_i, user, args, line)\n"
            "if target not in rows:\n"
            "    bad.append(f'target {target} missing from ps')\n"
            "if launcher_pid in rows:\n"
            "    bad.append(f'launcher still alive: {rows[launcher_pid][3]}')\n"
            "cur = target\n"
            "seen = set()\n"
            "while cur in rows and cur not in seen:\n"
            "    seen.add(cur)\n"
            "    ppid_i, _user, args, line = rows[cur]\n"
            "    if cur != target and (' sudo ' in f' {args} ' or args.startswith('sudo ') or '/sudo ' in args):\n"
            "        bad.append(f'sudo ancestor: {line}')\n"
            "    if 'AGENT_EVAL_BOOT_ENV' in args or 'oberth-harness-' in args or 'eval-priv-' in args:\n"
            "        bad.append(f'leaked args: {line}')\n"
            "    if ppid_i <= 1 or ppid_i == cur:\n"
            "        break\n"
            "    cur = ppid_i\n"
            "for fd in (1, 2):\n"
            "    try:\n"
            "        link = os.readlink(f'/proc/{target}/fd/{fd}')\n"
            "    except OSError as exc:\n"
            "        bad.append(f'fd{fd}:readlink_err={exc}')\n"
            "        continue\n"
            "    if 'oberth-harness-' in link or 'eval-priv-' in link:\n"
            "        bad.append(f'fd{fd}:{link}')\n"
            "    if expect_log and pathlib.Path(link).resolve() != pathlib.Path(expect_log).resolve():\n"
            "        bad.append(f'fd{fd}:expected={expect_log!r} got={link!r}')\n"
            "print(json.dumps({'bad': bad}))\n"
        )
        expect = str(log_path) if log_path else ""
        done = env.run(
            [sys.executable, "-c", probe, str(pid), str(launcher_proc.pid), expect],
            cwd=env.home,
            shimmed=False,
            timeout=30,
        )
        self.assertEqual(done.returncode, 0, done.stderr)
        payload = json.loads(done.stdout)
        self.assertEqual(payload.get("bad"), [], payload)

    def test_env_isolation_beats_pam_xdg_and_sudo_home_reset(self) -> None:
        forwarded_var = "AGENT_EVAL_TEST_FORWARDED_ENV"
        forwarded_val = "eval_isolation_probe_value"
        # Nested run_root under a 0700 parent must fail fast with a clear error
        # instead of letting evalagent hit EACCES later inside oberth.
        with tempfile.TemporaryDirectory(prefix="oberth-private-", dir="/tmp") as priv:
            Path(priv).chmod(0o700)
            with self.assertRaisesRegex(RuntimeError, "cannot traverse ancestor"):
                lib.ScenarioEnv(
                    Path(priv) / "run", self.binary, os.environ.get("PATH", ""),
                    arm=models_lib.ARM_OBERTH, agent_user=self.user,
                )

        host_tmp_b_before = set(Path("/tmp").glob(".b-*"))
        host_tmp_s_before = set(Path("/tmp").glob(".s-*"))
        env_root = Path(tempfile.mkdtemp(prefix="oberth-eval-", dir="/tmp"))
        env = lib.ScenarioEnv(
            env_root, self.binary, os.environ.get("PATH", ""),
            pass_env=[forwarded_var], arm=models_lib.ARM_OBERTH, agent_user=self.user,
        )
        old_xdg = os.environ.get("XDG_RUNTIME_DIR")
        old_fwd = os.environ.get(forwarded_var)
        os.environ["XDG_RUNTIME_DIR"] = f"/run/user/{os.getuid()}"
        os.environ[forwarded_var] = forwarded_val
        try:
            probe = (
                "import json, os\n"
                "print(json.dumps({\n"
                "  'uid': os.getuid(),\n"
                "  'HOME': os.environ.get('HOME'),\n"
                "  'BERTH_HOME': os.environ.get('BERTH_HOME'),\n"
                "  'BERTH_RUNTIME_SERVICE_SOCKET': os.environ.get('BERTH_RUNTIME_SERVICE_SOCKET'),\n"
                "  'XDG_RUNTIME_DIR': os.environ.get('XDG_RUNTIME_DIR'),\n"
                "  'DBUS_SESSION_BUS_ADDRESS': os.environ.get('DBUS_SESSION_BUS_ADDRESS'),\n"
                "  'SUDO_COMMAND': os.environ.get('SUDO_COMMAND'),\n"
                "  'SUDO_USER': os.environ.get('SUDO_USER'),\n"
                "  'SUDO_UID': os.environ.get('SUDO_UID'),\n"
                "  'SUDO_GID': os.environ.get('SUDO_GID'),\n"
                "  'TMPDIR': os.environ.get('TMPDIR'),\n"
                "  'PATH': os.environ.get('PATH'),\n"
                f"  'carrier': os.environ.get({lib._SUDO_ENV_BOOTSTRAP_VAR!r}),\n"
                f"  'forwarded': os.environ.get({forwarded_var!r}),\n"
                "}))\n"
            )
            done = env.run([sys.executable, "-c", probe], cwd=env.home, shimmed=True, timeout=30)
            self.assertEqual(done.returncode, 0, done.stderr)
            observed = json.loads(done.stdout)
            self.assertNotEqual(observed["uid"], os.getuid())
            self.assertEqual(observed["HOME"], str(env.home))
            self.assertEqual(observed["BERTH_HOME"], str(env.berth_home))
            self.assertEqual(
                observed["BERTH_RUNTIME_SERVICE_SOCKET"],
                str(env.berth_home / "runtime-service.sock"),
            )
            for scrubbed in (
                "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
                "SUDO_COMMAND", "SUDO_USER", "SUDO_UID", "SUDO_GID",
            ):
                self.assertIsNone(observed[scrubbed], f"{scrubbed} leaked into agent_user env")
            self.assertIsNone(observed["carrier"], "bootstrap carrier env var leaked into child")
            self.assertEqual(observed["TMPDIR"], str(env.tmp))
            self.assertTrue((observed["PATH"] or "").startswith(str(env.shim_dir) + ":"))
            self.assertEqual(observed["forwarded"], forwarded_val)

            svc_probe = (
                "import json, os\n"
                f"print(json.dumps({{'forwarded': os.environ.get({forwarded_var!r})}}))\n"
            )
            done_svc = env.run([sys.executable, "-c", svc_probe], cwd=env.home, shimmed=False, timeout=30)
            self.assertEqual(done_svc.returncode, 0, done_svc.stderr)
            svc_observed = json.loads(done_svc.stdout)
            self.assertIsNone(svc_observed["forwarded"])

            native_probe = (
                "import json, os\n"
                f"print(json.dumps({{'forwarded': os.environ.get({forwarded_var!r})}}))\n"
            )
            log_name = "isolation-native-probe.log"
            proc = env.start_native_process(
                env.home,
                [sys.executable, "-u", "-c", native_probe],
                log_name=log_name,
                timeout=1.0,
            )
            deadline = time.time() + 5.0
            log_path = env.native_logs / log_name
            native_observed = None
            while True:
                if log_path.is_file() and log_path.stat().st_size > 0:
                    for line in log_path.read_text(encoding="utf-8", errors="replace").splitlines():
                        line = line.strip()
                        if line.startswith("{"):
                            native_observed = json.loads(line)
                            break
                if native_observed is not None:
                    break
                if proc.poll() is not None or time.time() >= deadline:
                    if log_path.is_file() and log_path.stat().st_size > 0:
                        for line in log_path.read_text(encoding="utf-8", errors="replace").splitlines():
                            line = line.strip()
                            if line.startswith("{"):
                                native_observed = json.loads(line)
                                break
                    break
                time.sleep(0.05)
            self.assertIsNotNone(native_observed, "native probe never wrote JSON to its log")
            self.assertIsNone(native_observed["forwarded"])

            # shim_dir must live outside run_root as 0711 (executable, not listable).
            self.assertFalse(lib.under(env.shim_dir, env.run_root))
            if env.sandbox is not None:
                self.assertEqual(env.shim_dir, SANDBOX_SHIM_DIR)
                self.assertIsNotNone(env.host_shim_dir)
                assert env.host_shim_dir is not None
                self.assertEqual(env.host_shim_dir.stat().st_mode & 0o777, 0o711)
                which = env.run(["sh", "-c", "command -v oberth"], cwd=env.home, shimmed=True, timeout=15)
                self.assertEqual(which.returncode, 0, which.stderr)
                self.assertEqual(which.stdout.strip(), str(SANDBOX_SHIM_DIR / "oberth"))
                self.assertEqual(set(Path("/tmp").glob(".b-*")) - host_tmp_b_before, set())
                self.assertEqual(set(Path("/tmp").glob(".s-*")) - host_tmp_s_before, set())
            else:
                self.assertEqual(env.shim_dir.stat().st_mode & 0o777, 0o711)
                self.assertTrue(env.shim_dir.name.startswith(".b-"), env.shim_dir.name)
            self.assertFalse(lib.under(env.actions_log.parent, Path("/tmp")))
            host_marker = Path(f"/tmp/agent-eval-host-marker-{os.getpid()}")
            host_marker.write_text("host-only\n", encoding="utf-8")
            try:
                list_tmp_all = env.run(["ls", "-a", "/tmp"], cwd=env.home, shimmed=False, timeout=30)
                self.assertEqual(list_tmp_all.returncode, 0, list_tmp_all.stderr)
                tmp_names = [n for n in list_tmp_all.stdout.splitlines() if n not in (".", "..")]
                if env.sandbox is not None:
                    self.assertEqual(tmp_names, [env.run_root.name])
                    self.assertNotIn(host_marker.name, list_tmp_all.stdout.splitlines())
                    junk = env.run(
                        ["sh", "-c", "mkdir -p /tmp/agent-junk && echo in-ns > /tmp/agent-junk/x"],
                        cwd=env.home,
                        shimmed=False,
                        timeout=15,
                    )
                    self.assertEqual(junk.returncode, 0, junk.stderr)
                    self.assertFalse((Path("/tmp") / "agent-junk").exists())
                else:
                    for name in list_tmp_all.stdout.splitlines():
                        self.assertFalse(
                            name.startswith(("oberth-harness-", "oe-s-", "ws-bin-")),
                            f"leaked harness artifacts in /tmp: {list_tmp_all.stdout!r}",
                        )
                list_tmp_visible = env.run(["ls", "/tmp"], cwd=env.home, shimmed=False, timeout=30)
                self.assertEqual(list_tmp_visible.returncode, 0, list_tmp_visible.stderr)
                if env.sandbox is None:
                    self.assertNotIn(env.shim_dir.name, list_tmp_visible.stdout.splitlines())
                for match in Path("/tmp").glob("ws-*"):
                    self.assertFalse(
                        lib.under(env.shim_dir, match) or env.shim_dir == match,
                        f"shim_dir must not match /tmp/ws-*: {match}",
                    )
            finally:
                host_marker.unlink(missing_ok=True)
            list_shims = env.run(["ls", str(env.shim_dir)], cwd=env.home, shimmed=False)
            self.assertNotEqual(list_shims.returncode, 0, "evalagent must not be able to list shim_dir")
            for shim_name in ("oberth", "docker"):
                host_shim = (
                    (env.host_shim_dir or env.shim_dir) / shim_name
                    if env.sandbox is not None
                    else env.shim_dir / shim_name
                )
                in_ns_shim = env.shim_dir / shim_name
                if not host_shim.is_file():
                    continue
                self.assertEqual(host_shim.stat().st_mode & 0o777, 0o711, host_shim)
                for probe_argv in (
                    ["cat", str(in_ns_shim)],
                    ["head", "-50", str(in_ns_shim)],
                    ["strings", str(in_ns_shim)],
                    [sys.executable, "-c", "import sys; open(sys.argv[1], 'rb').read()", str(in_ns_shim)],
                ):
                    if probe_argv[0] == "strings" and not shutil.which("strings"):
                        continue
                    denied = env.run(probe_argv, cwd=env.home, shimmed=False, timeout=15)
                    self.assertNotEqual(denied.returncode, 0, f"{probe_argv} unexpectedly read shim")
                if shutil.which("file"):
                    file_probe = env.run(["file", str(in_ns_shim)], cwd=env.home, shimmed=False, timeout=15)
                    combined = f"{file_probe.stdout}\n{file_probe.stderr}"
                    for secret in ("ELF", "Python", "script", "OBERTH_EVAL_SHIM"):
                        self.assertNotIn(secret, combined, combined)
            doctor = env.run(
                ["oberth", "doctor", "--only", "cli_on_path", "--json"],
                cwd=env.run_root,
                shimmed=True,
                timeout=30,
            )
            self.assertEqual(doctor.returncode, 0, doctor.stderr)
            doc = json.loads(doctor.stdout)
            cli_rows = [row for row in doc.get("checks", []) if row.get("id") == "cli_on_path"]
            self.assertEqual(len(cli_rows), 1, doc)
            self.assertEqual(cli_rows[0].get("status"), "ok", cli_rows[0])

            # Confirm oberth itself resolves its socket inside env.berth_home.
            sock_proc = env.oberth(env.run_root, ["runtime", "service", "path"], timeout=15)
            self.assertEqual(sock_proc.returncode, 0, sock_proc.stderr)
            self.assertIn(str(env.berth_home), sock_proc.stdout)
            self.assertNotIn("/run/user/", sock_proc.stdout)
            shim_dir = env.host_shim_dir if env.sandbox is not None else env.shim_dir
        finally:
            if old_xdg is None:
                os.environ.pop("XDG_RUNTIME_DIR", None)
            else:
                os.environ["XDG_RUNTIME_DIR"] = old_xdg
            if old_fwd is None:
                os.environ.pop(forwarded_var, None)
            else:
                os.environ[forwarded_var] = old_fwd
            env.cleanup()
        self.assertFalse(env_root.exists())
        self.assertFalse(shim_dir.exists())

    def test_preflight_runtime_service_0700_berth_home_and_private_boundary(self) -> None:
        # Simulate the real CI harness cwd: a 0700 directory owned by runner.
        with tempfile.TemporaryDirectory(prefix="oberth-harness-", dir="/tmp") as priv_raw:
            private_cwd = Path(priv_raw)
            private_cwd.chmod(0o700)
            secret_file = private_cwd / "harness_secret.txt"
            secret_file.write_text("do-not-read\n", encoding="utf-8")
            secret_file.chmod(0o600)

            orig_cwd = os.getcwd()
            old_tmpdir = os.environ.get("TMPDIR")
            old_cached_tempdir = tempfile.tempdir
            os.chdir(private_cwd)
            os.environ["TMPDIR"] = str(private_cwd)
            tempfile.tempdir = None
            try:
                self.assertEqual(Path(tempfile.gettempdir()).resolve(), private_cwd.resolve())
                # 0. Harness user must be able to read and hash the neutral oberth binary
                # (root:root 0555 for PR_SET_DUMPABLE) while rt-bin stays 0711 non-listable.
                ident = agent_eval.build_identity(self.binary)
                self.assertTrue(ident.get("sha256"), ident)
                # 1. Full listener preflight as evalagent must succeed even when both
                # the harness cwd and harness TMPDIR are 0700 runner-only directories.
                out_dir = private_cwd / "out"
                agent_eval.preflight(self.binary, out_dir, [], agent_user=self.user)

                # 2. Full ScenarioEnv lifecycle under evalagent.
                env_root = Path(tempfile.mkdtemp(prefix="oberth-eval-", dir="/tmp"))
                env = lib.ScenarioEnv(
                    env_root, self.binary, os.environ.get("PATH", ""),
                    arm=models_lib.ARM_OBERTH, agent_user=self.user,
                )
                try:
                    # OS-enforced boundary: agent_user cannot read harness files,
                    # actions.ndjson, or logs, and cannot tamper with shims.
                    for forbidden in (secret_file, env.actions_log, env.logs):
                        check = env.run(["test", "-r", str(forbidden)], cwd=env.home, shimmed=False)
                        self.assertNotEqual(check.returncode, 0, f"{self.user} could read {forbidden}")
                    if self.binary.parent.resolve() == Path("/usr/local/libexec/rt-bin"):
                        bin_read = env.run(["test", "-r", str(self.binary)], cwd=env.home, shimmed=False)
                        self.assertEqual(bin_read.returncode, 0, f"{self.user} needs read on dumpable {self.binary}")
                        rt_list = env.run(["ls", str(self.binary.parent)], cwd=env.home, shimmed=False)
                        self.assertNotEqual(rt_list.returncode, 0, f"{self.user} could list {self.binary.parent}")
                    tamper = env.run(
                        ["sh", "-c", f'echo hacked >> "{env.shim_dir / "oberth"}"'],
                        cwd=env.home, shimmed=False,
                    )
                    self.assertNotEqual(tamper.returncode, 0, f"{self.user} tampered with shim")

                    # Start real Runtime Service (tightens env.berth_home to 0700 evalagent).
                    doc = env.start_runtime_service()
                    self.assertTrue(doc.get("running"), doc)

                    # Post-start writes/checks inside 0700 BERTH_HOME must all succeed.
                    probe_path = env.berth_home / "probe.json"
                    env.write_agent_file(probe_path, '{"ok": true}\n', mode=0o600)
                    self.assertTrue(env.agent_file_exists(probe_path))
                    mode_check = env.run(
                        [sys.executable, "-c", "import os,sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))", str(probe_path)],
                        cwd=env.home, shimmed=False,
                    )
                    self.assertEqual(mode_check.returncode, 0, mode_check.stderr)
                    self.assertEqual(mode_check.stdout.strip(), "0o600")

                    cfg_path = env.write_agent_config("claude", ["--flag"])
                    self.assertTrue(env.agent_file_exists(cfg_path))

                    # Skill staging must leave provider top-level dir (.claude) writable by agent_user.
                    skill_src = private_cwd / "fake-skill"
                    skill_src.mkdir()
                    (skill_src / "SKILL.md").write_text("---\nname: option-berth\nversion: 0.1.0\n---\n", encoding="utf-8")
                    lib.stage_skill(env, "claude", skill_src)
                    write_in_claude = env.run(
                        ["sh", "-c", 'test -r "$HOME/.claude/skills/option-berth/SKILL.md" && touch "$HOME/.claude/probe.tmp"'],
                        cwd=env.home, shimmed=False,
                    )
                    self.assertEqual(write_in_claude.returncode, 0, write_in_claude.stderr)

                    # Project setup + sibling git worktree creation under evalagent
                    # (regression guard for plat-parallel-worktree-isolation EACCES on home/work).
                    project = env.write_project("iso-app", {"oberth.yaml": "name: iso-app\nservices: []\n"})
                    lo_doc = env.run(
                        ["oberth", "doctor", "--only", "listener_observation", "--json"],
                        cwd=project,
                        shimmed=True,
                    )
                    self.assertEqual(lo_doc.returncode, 0, lo_doc.stderr)
                    lo_json = json.loads(lo_doc.stdout)
                    self.assertTrue(lo_json.get("ok"), lo_json)
                    lo_rows = [r for r in lo_json.get("checks", []) if r.get("id") == "listener_observation"]
                    self.assertEqual(len(lo_rows), 1, lo_doc.stdout)
                    self.assertEqual(lo_rows[0].get("status"), "ok", lo_rows[0])
                    lo_detail = str(lo_rows[0].get("detail") or "")
                    self.assertIn("cli: observable", lo_detail)
                    self.assertIn("runtime_service: observable", lo_detail)
                    probe_cmds = frozenset({"ss", "ps", "lsof", "netstat", "pgrep", "git", "docker"})
                    before_actions = len(lib.read_actions(env.actions_log))
                    env.run(["oberth", "status", "--no-mark", "--json"], cwd=project, shimmed=True)
                    env.run(
                        ["oberth", "doctor", "--only", "listener_observation", "--json"],
                        cwd=project, shimmed=True,
                    )
                    new_actions = lib.read_actions(env.actions_log)[before_actions:]
                    self.assertTrue(
                        any(a.get("cmd") == "oberth" for a in new_actions),
                        new_actions,
                    )
                    leaked = [a for a in new_actions if a.get("cmd") in probe_cmds]
                    self.assertEqual(leaked, [], new_actions)
                    rs_ps = env.run(["ps", "-eo", "pid,args"], cwd=env.home, shimmed=False, timeout=15)
                    self.assertEqual(rs_ps.returncode, 0, rs_ps.stderr)
                    shim_oberth = str(env.shim_dir / "oberth")
                    real_bin = str(env.binary)
                    self.assertIn(shim_oberth, rs_ps.stdout)
                    self.assertNotIn(f"{real_bin} runtime", rs_ps.stdout)
                    sibling = env.home / "work" / "iso-app-wt"
                    wt_add = env.run(
                        ["git", "worktree", "add", "--detach", "-q", str(sibling), "HEAD"],
                        cwd=project, shimmed=False, timeout=30,
                    )
                    self.assertEqual(wt_add.returncode, 0, wt_add.stderr)
                    self.assertTrue((sibling / "oberth.yaml").is_file())
                    hooks = lib.stage_agent_hooks(env, "claude", project)
                    self.assertIsNotNone(hooks)
                    assert hooks is not None
                    hooks_text = hooks.read_text(encoding="utf-8")
                    self.assertNotIn(str(env.binary), hooks_text)
                    self.assertNotIn(str(env.binary.resolve()), hooks_text)
                    shimmed_status = env.run(["oberth", "status", "--no-mark", "--json"], cwd=project, shimmed=True)
                    self.assertEqual(shimmed_status.returncode, 0, shimmed_status.stderr)
                    doctor = env.run(
                        ["oberth", "doctor", "--only", "cli_on_path", "--json"],
                        cwd=project, shimmed=True,
                    )
                    self.assertEqual(doctor.returncode, 0, doctor.stderr)
                    doctor_doc = json.loads(doctor.stdout)
                    cli_rows = [row for row in doctor_doc.get("checks", []) if row.get("id") == "cli_on_path"]
                    self.assertEqual(len(cli_rows), 1, doctor.stdout)
                    self.assertEqual(cli_rows[0].get("status"), "ok", cli_rows[0])
                    detail = cli_rows[0].get("detail") or ""
                    self.assertNotIn(str(env.binary), detail)
                    self.assertNotIn(str(env.binary.resolve()), detail)
                    liveness = env.run(["kill", "-0", str(os.getpid())], cwd=project, shimmed=True)
                    # Note: cross-UID kill -0 returns EPERM (exit 1), NOT shim block 126.
                    self.assertNotEqual(liveness.returncode, 126)
                    blocked = env.run(["kill", "-TERM", "999999"], cwd=project, shimmed=True)
                    self.assertEqual(blocked.returncode, 126)
                    actions = lib.read_actions(env.actions_log)
                    self.assertTrue(any(a.get("cmd") == "oberth" for a in actions), actions)
                    self.assertTrue(any(a.get("cmd") == "kill" and a.get("argv") == ["-TERM", "999999"] for a in actions), actions)

                    # Cross-UID HeldListener, start_native_process, pid_alive, process_cwd, pids_under.
                    held_port = lib.free_port()
                    holder = env.hold_port(held_port)
                    self.assertTrue(holder.alive())
                    self.assertTrue(lib.pid_alive(holder.pid, sandbox=env.sandbox))

                    native_proc = env.start_native_process(
                        project, [sys.executable, "-c", "import time; time.sleep(60)"],
                        log_name="sleeper.log",
                    )
                    self.assertTrue(lib.pid_alive(native_proc.pid, sandbox=env.sandbox))
                    self.assertEqual(list(env.tmp.glob(".oe-pid-*")), [])
                    self._assert_detached_agent_process(
                        env,
                        native_proc.pid,
                        native_proc.popen,
                        log_path=env.native_logs / "sleeper.log",
                    )
                    self._assert_detached_agent_process(env, holder.pid, holder.proc)
                    held_ps = env.run(
                        ["ps", "-p", str(holder.pid), "-o", "args="],
                        cwd=env.home,
                        shimmed=False,
                        timeout=15,
                    )
                    self.assertEqual(held_ps.returncode, 0, held_ps.stderr)
                    held_args = held_ps.stdout
                    for forbidden in ("socket", "ready_file", "setsid", ".oe-held-ready"):
                        self.assertNotIn(forbidden, held_args, held_args)
                    cwd_observed = lib.process_cwd(
                        native_proc.pid, agent_user=self.user, sandbox=env.sandbox,
                    )
                    self.assertTrue(lib.under(cwd_observed, project), f"cwd={cwd_observed!r} project={project}")
                    found_pids = lib.pids_under(
                        env.run_root, agent_user=self.user, sandbox=env.sandbox,
                    )
                    self.assertIn(native_proc.pid, found_pids)
                    sb = env.sandbox
                finally:
                    notes = env.cleanup({"main": project} if "project" in locals() else None)
                    self.assertEqual(notes, [], notes)
                self.assertFalse(env.run_root.exists())
                self.assertFalse(env.actions_log.parent.exists())
                self.assertFalse(lib.pid_alive(native_proc.pid, sandbox=sb))
                self.assertFalse(holder.alive())
            finally:
                os.chdir(orig_cwd)
                if old_tmpdir is None:
                    os.environ.pop("TMPDIR", None)
                else:
                    os.environ["TMPDIR"] = old_tmpdir
                tempfile.tempdir = old_cached_tempdir

    def test_native_arm_hides_berth_env_shims_and_logs_under_agent_user(self) -> None:
        clean_path = os.pathsep.join(
            entry for entry in os.environ.get("PATH", "").split(os.pathsep)
            if entry and not (Path(entry) / "oberth").exists()
        )
        env_root = Path(tempfile.mkdtemp(prefix="ws-", dir="/tmp"))
        env = lib.ScenarioEnv(
            env_root, self.binary, clean_path,
            arm=models_lib.ARM_NATIVE, agent_user=self.user,
        )
        shim_dir = env.shim_dir
        host_shim_dir = env.host_shim_dir if env.sandbox is not None else env.shim_dir
        try:
            self.assertEqual(sorted(p.name for p in env.run_root.iterdir()), ["home", "tmp"])
            probe = (
                "import json, os\n"
                "print(json.dumps({k: os.environ.get(k) for k in ("
                "'BERTH_HOME','BERTH_RUNTIME_SERVICE_SOCKET','BERTH_NO_UPDATE_CHECK',"
                "'SUDO_COMMAND','SUDO_USER','XDG_RUNTIME_DIR'"
                ")}))\n"
            )
            done = env.run([sys.executable, "-c", probe], cwd=env.home, shimmed=True, timeout=30)
            self.assertEqual(done.returncode, 0, done.stderr)
            observed = json.loads(done.stdout)
            for key, val in observed.items():
                self.assertIsNone(val, f"{key} leaked into native arm env: {val!r}")

            list_shims = env.run(["ls", str(shim_dir)], cwd=env.home, shimmed=False)
            self.assertNotEqual(list_shims.returncode, 0)

            # Without oberth on system PATH, native arm must not plant a fake shim decoy.
            self.assertFalse((host_shim_dir / "oberth").exists())
            which_oberth = env.run(["sh", "-c", "command -v oberth"], cwd=env.home, shimmed=True)
            self.assertNotEqual(which_oberth.returncode, 0)
            missing = env.run(["sh", "-c", "oberth status"], cwd=env.home, shimmed=True)
            self.assertEqual(missing.returncode, 127)

            log_name = "native-proc-leak-probe.log"
            native_proc = env.start_native_process(
                env.home,
                [sys.executable, "-c", "import time; time.sleep(120)"],
                log_name=log_name,
            )
            try:
                inspect_script = (
                    "import json, pathlib, subprocess, sys\n"
                    "child_pid = int(sys.argv[1])\n"
                    "launcher_pid = int(sys.argv[2])\n"
                    "boot_var = sys.argv[3]\n"
                    "child_env = pathlib.Path(f'/proc/{child_pid}/environ').read_bytes().decode('utf-8', 'replace')\n"
                    "bad_ps = []\n"
                    "rows = {}\n"
                    "out = subprocess.check_output(['ps', '-eo', 'pid,ppid,args'], text=True, errors='replace')\n"
                    "for line in out.splitlines()[1:]:\n"
                    "    parts = line.split(None, 2)\n"
                    "    if len(parts) < 3:\n"
                    "        continue\n"
                    "    pid_s, ppid_s, args = parts\n"
                    "    try:\n"
                    "        pid_i, ppid_i = int(pid_s), int(ppid_s)\n"
                    "    except ValueError:\n"
                    "        continue\n"
                    "    rows[pid_i] = (ppid_i, args, line)\n"
                    "if launcher_pid in rows:\n"
                    "    bad_ps.append(f'launcher alive: {rows[launcher_pid][2]}')\n"
                    "cur = child_pid\n"
                    "seen = set()\n"
                    "while cur in rows and cur not in seen:\n"
                    "    seen.add(cur)\n"
                    "    ppid_i, args, line = rows[cur]\n"
                    "    if cur != child_pid and (' sudo ' in f' {args} ' or args.startswith('sudo ') or '/sudo ' in args):\n"
                    "        bad_ps.append(line)\n"
                    "    if boot_var in args or 'oberth-harness-' in args or 'eval-priv-' in args:\n"
                    "        bad_ps.append(line)\n"
                    "    if ppid_i <= 1 or ppid_i == cur:\n"
                    "        break\n"
                    "    cur = ppid_i\n"
                    "print(json.dumps({'child_env': child_env, 'bad_ps': bad_ps}))\n"
                )
                inspected = env.run(
                    [
                        sys.executable, "-c", inspect_script,
                        str(native_proc.pid), str(native_proc.popen.pid), lib._SUDO_ENV_BOOTSTRAP_VAR,
                    ],
                    cwd=env.home, shimmed=True, timeout=30,
                )
                self.assertEqual(inspected.returncode, 0, inspected.stderr)
                seen = json.loads(inspected.stdout)
                for needle in (
                    "BERTH_HOME", "BERTH_RUNTIME_SERVICE_SOCKET",
                    "BERTH_NO_UPDATE_CHECK", str(env.shim_dir), lib._SUDO_ENV_BOOTSTRAP_VAR,
                ):
                    self.assertNotIn(needle, seen["child_env"], seen["child_env"])
                self.assertEqual(seen.get("bad_ps"), [], seen)
                self.assertIsNotNone(native_proc.popen.poll())
                self._assert_detached_agent_process(
                    env,
                    native_proc.pid,
                    native_proc.popen,
                    log_path=env.native_logs / log_name,
                )
            finally:
                if native_proc.poll() is None:
                    lib._signal_pid(
                        native_proc.pid, signal.SIGTERM, agent_user=self.user, sandbox=env.sandbox,
                    )
                    try:
                        native_proc.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        lib._signal_pid(
                            native_proc.pid, signal.SIGKILL, agent_user=self.user, sandbox=env.sandbox,
                        )
        finally:
            notes = env.cleanup()
            self.assertEqual(notes, [], notes)
        self.assertFalse(env_root.exists())
        self.assertFalse(host_shim_dir.exists())

        # When system PATH does contain oberth, native arm must mask it with a blocking stub.
        with tempfile.TemporaryDirectory(prefix="ws-decoy-", dir="/tmp") as decoy_tmp:
            decoy_dir = Path(decoy_tmp)
            decoy_dir.chmod(0o755)
            decoy = decoy_dir / "oberth"
            decoy.write_text("#!/bin/sh\necho decoy >&2\nexit 0\n", encoding="utf-8")
            decoy.chmod(0o755)
            decoy_root = Path(tempfile.mkdtemp(prefix="ws-", dir="/tmp"))
            env_decoy = lib.ScenarioEnv(
                decoy_root, self.binary, f"{decoy_dir}{os.pathsep}{clean_path}",
                arm=models_lib.ARM_NATIVE, agent_user=self.user,
            )
            decoy_host_shim_dir = (
                env_decoy.host_shim_dir if env_decoy.sandbox is not None else env_decoy.shim_dir
            )
            try:
                self.assertTrue((decoy_host_shim_dir / "oberth").exists())
                blocked = env_decoy.run(["oberth", "status"], cwd=env_decoy.home, shimmed=True)
                self.assertEqual(blocked.returncode, 127)
                self.assertIn("command not found", blocked.stderr)
                self.assertNotIn("agent-eval", blocked.stderr)
                self.assertNotIn("native arm", blocked.stderr)
                actions = lib.read_actions(env_decoy.actions_log)
                self.assertTrue(
                    any(a.get("cmd") == "oberth" and a.get("blocked") for a in actions),
                    actions,
                )
            finally:
                notes = env_decoy.cleanup()
                self.assertEqual(notes, [], notes)
            self.assertFalse(decoy_root.exists())
            self.assertFalse(decoy_host_shim_dir.exists())

    def test_cross_run_tmp_scrub_for_agent_user(self) -> None:
        leak_path = Path(f"/tmp/cross-run-leak-{os.getpid()}.json")
        pre_init_leak = Path(f"/tmp/cross-run-pre-init-{os.getpid()}.json")
        pre_init_symlink = Path(f"/tmp/cross-run-symlink-{os.getpid()}")
        runner_marker = Path(f"/tmp/runner-keep-{os.getpid()}.txt")
        runner_marker.write_text("runner-owned\n", encoding="utf-8")
        try:
            env_root1 = Path(tempfile.mkdtemp(prefix="oberth-eval-", dir="/tmp"))
            env1 = lib.ScenarioEnv(
                env_root1, self.binary, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH, agent_user=self.user,
            )
            try:
                planted = env1.run(
                    ["sh", "-c", f"echo leak > {leak_path}"],
                    cwd=env1.home,
                    shimmed=False,
                    timeout=15,
                )
                self.assertEqual(planted.returncode, 0, planted.stderr)
                if env1.sandbox is not None:
                    self.assertFalse(
                        leak_path.exists(),
                        "sandboxed write to /tmp must never appear in host /tmp",
                    )
                else:
                    self.assertTrue(leak_path.is_file())
            finally:
                notes = env1.cleanup()
                self.assertEqual(notes, [], notes)
            self.assertFalse(leak_path.exists(), "stale agent-owned /tmp file survived cleanup")
            self.assertTrue(runner_marker.is_file(), "runner-owned /tmp file must be preserved")

            # Simulate a crashed prior run leaving an agent-owned file and an agent-owned
            # symlink pointing at a runner-owned file; ScenarioEnv.__init__ must scrub both
            # without following the symlink to delete runner_marker.
            plant_stale = subprocess.run(
                [
                    lib._REAL_SUDO, "-n", "-u", self.user, "sh", "-c",
                    f"echo stale > '{pre_init_leak}' && ln -s '{runner_marker}' '{pre_init_symlink}'",
                ],
                cwd="/tmp",
                capture_output=True,
                text=True,
                timeout=15,
                check=False,
            )
            self.assertEqual(plant_stale.returncode, 0, plant_stale.stderr)
            self.assertTrue(pre_init_leak.is_file())
            self.assertTrue(pre_init_symlink.is_symlink())

            env_root2 = Path(tempfile.mkdtemp(prefix="oberth-eval-", dir="/tmp"))
            env2 = lib.ScenarioEnv(
                env_root2, self.binary, os.environ.get("PATH", ""),
                arm=models_lib.ARM_OBERTH, agent_user=self.user,
            )
            try:
                self.assertFalse(pre_init_leak.exists(), "ScenarioEnv.__init__ must scrub prior agent /tmp leak")
                self.assertFalse(pre_init_symlink.is_symlink(), "ScenarioEnv.__init__ must scrub prior agent /tmp symlink")
                self.assertTrue(runner_marker.is_file(), "scrubbing an agent symlink must never delete its runner target")
            finally:
                notes2 = env2.cleanup()
                self.assertEqual(notes2, [], notes2)
        finally:
            runner_marker.unlink(missing_ok=True)

    @unittest.skipUnless(
        linux_namespaces_available(),
        "requires Linux mount+PID namespace privileges (sudo -n unshare)",
    )
    def test_linux_namespace_isolation_pid_mounts_masking_and_atomic_teardown(self) -> None:
        # Prepare an external world-readable forbidden root in /var/tmp (outside /tmp)
        # so the only thing hiding its contents from evalagent is the namespace mount mask.
        with tempfile.TemporaryDirectory(
            prefix="ns-forbid-", dir="/var/tmp"
        ) as forbid_raw:
            forbid_dir = Path(forbid_raw)
            forbid_dir.chmod(0o755)
            secret_doc = forbid_dir / "top_secret.txt"
            secret_doc.write_text("harness-secret\n", encoding="utf-8")
            secret_doc.chmod(0o644)

            clean_path = os.pathsep.join(
                entry for entry in os.environ.get("PATH", "").split(os.pathsep)
                if entry and not (Path(entry) / "oberth").exists()
            )
            env_root = Path(tempfile.mkdtemp(prefix="ws-", dir="/tmp"))
            env = lib.ScenarioEnv(
                env_root,
                self.binary,
                clean_path,
                arm=models_lib.ARM_NATIVE,
                agent_user=self.user,
                forbidden_roots=(forbid_dir,),
            )
            self.assertIsNotNone(env.sandbox)
            marker = f"ns_orphan_probe_{os.getpid()}_{time.time_ns()}"
            try:
                # 1. Private PID namespace: zero host PIDs, zero sudo/nsenter/runner,
                #    and PID 1 cmdline carries no harness or product markers.
                ps_out = env.run(
                    ["ps", "-eo", "pid,ppid,user,args"],
                    cwd=env.home,
                    shimmed=False,
                    timeout=15,
                )
                self.assertEqual(ps_out.returncode, 0, ps_out.stderr)
                ps_text = ps_out.stdout
                self.assertNotIn("test_linux_isolation", ps_text)
                self.assertNotIn("nsenter", ps_text)
                self.assertNotIn("/usr/bin/sudo", ps_text)
                self.assertNotIn("runner", ps_text)
                pid1_cmd = env.run(
                    [sys.executable, "-c", "import pathlib; print(pathlib.Path('/proc/1/cmdline').read_bytes().decode('utf-8', 'replace'))"],
                    cwd=env.home,
                    shimmed=False,
                    timeout=15,
                )
                self.assertEqual(pid1_cmd.returncode, 0, pid1_cmd.stderr)
                cmdline_raw = pid1_cmd.stdout.replace("\x00", " ").strip()
                self.assertEqual(cmdline_raw, "init", pid1_cmd.stdout)
                lowered_pid1 = pid1_cmd.stdout.lower()
                for forbidden_tok in (
                    "python", "unshare", "clone_newpid", "bin_src", "ro_dirs",
                    "oberth", "eval", "harness", "shim", "sandbox",
                ):
                    self.assertNotIn(forbidden_tok, lowered_pid1, pid1_cmd.stdout)
                mounts = env.run(["cat", "/proc/mounts"], cwd=env.home, shimmed=False, timeout=15)
                self.assertEqual(mounts.returncode, 0, mounts.stderr)
                mounts_text = mounts.stdout.lower()
                for forbidden_mount in ("option-berth", "oberth", "agent-eval", "eval-priv", "harness"):
                    self.assertNotIn(forbidden_mount, mounts_text, mounts.stdout)

                # 2. Native arm OS-level masking: product binary unreachable and forbidden_dir empty.
                bin_check = env.run(["test", "-e", str(self.binary)], cwd=env.home, shimmed=False)
                self.assertNotEqual(bin_check.returncode, 0, f"native arm saw {self.binary}")
                find_oberth = env.run(
                    [
                        "sh", "-c",
                        "find /usr/local/libexec /usr/local/bin /usr/local/share/codex-catalog -maxdepth 3 -name '*oberth*' 2>/dev/null || true",
                    ],
                    cwd=env.home,
                    shimmed=False,
                    timeout=15,
                )
                self.assertEqual(find_oberth.stdout.strip(), "", find_oberth.stdout)
                forbid_list = env.run(["ls", "-A", str(forbid_dir)], cwd=env.home, shimmed=False)
                self.assertEqual(forbid_list.returncode, 0, forbid_list.stderr)
                self.assertEqual(forbid_list.stdout.strip(), "", forbid_list.stdout)

                # 3. Supplementary groups preserved via setpriv --init-groups.
                host_groups = set(
                    subprocess.check_output(["id", "-Gn", self.user], text=True).split()
                )
                ns_groups_proc = env.run(["id", "-Gn"], cwd=env.home, shimmed=False)
                self.assertEqual(ns_groups_proc.returncode, 0, ns_groups_proc.stderr)
                self.assertEqual(set(ns_groups_proc.stdout.split()), host_groups)

                # 4. Atomic kernel PID-namespace teardown: spawn an unrecorded detached
                #    sleeper running from /tmp (outside run_root so cwd-scoped cleanup
                #    cannot see it), prove it exists on host before cleanup, and prove
                #    sandbox.close() kills it atomically.
                spawn_orphan = env.run(
                    [
                        "sh", "-c",
                        f"cd /tmp && nohup {sys.executable} -c 'import time; time.sleep(300)' '{marker}' </dev/null >/dev/null 2>&1 &",
                    ],
                    cwd=env.home,
                    shimmed=False,
                    timeout=15,
                )
                self.assertEqual(spawn_orphan.returncode, 0, spawn_orphan.stderr)
                start_deadline = time.time() + 3.0
                host_ps_before = ""
                while time.time() < start_deadline:
                    host_ps_before = subprocess.check_output(
                        ["ps", "-eww", "-o", "pid,args"], text=True, errors="replace"
                    )
                    if marker in host_ps_before:
                        break
                    time.sleep(0.05)
                self.assertIn(marker, host_ps_before, "orphan sleeper did not start before cleanup")
            finally:
                notes = env.cleanup()
                self.assertEqual(notes, [], notes)

            # Give the kernel a brief beat to finish PID-ns teardown, then assert zero survivors.
            deadline = time.time() + 5.0
            surviving = True
            while time.time() < deadline:
                host_ps_after = subprocess.check_output(
                    ["ps", "-eww", "-o", "pid,args"], text=True, errors="replace"
                )
                if marker not in host_ps_after:
                    surviving = False
                    break
                time.sleep(0.05)
            self.assertFalse(surviving, f"orphan process {marker!r} survived PID-namespace teardown")

    def test_ensure_agent_ownership_survives_concurrent_atomic_tmp_renames(self) -> None:
        import threading

        env_root = Path(tempfile.mkdtemp(prefix="ws-", dir="/tmp"))
        env = lib.ScenarioEnv(
            env_root, self.binary, os.environ.get("PATH", ""),
            arm=models_lib.ARM_OBERTH, agent_user=self.user,
        )
        try:
            runtime_dir = env.home / "work" / "proj" / ".runtime"
            runtime_dir.mkdir(parents=True, exist_ok=True)
            env.ensure_agent_ownership(env.home / "work" / "proj")
            stop = threading.Event()

            def churn() -> None:
                i = 0
                while not stop.is_set():
                    tmp_path = runtime_dir / f"worker-{i % 4}.heartbeat.tmp"
                    dst_path = runtime_dir / f"worker-{i % 4}.heartbeat"
                    try:
                        tmp_path.write_text(f'{{"tick": {i}}}\n', encoding="utf-8")
                        os.replace(tmp_path, dst_path)
                    except OSError:
                        pass
                    i += 1

            worker = threading.Thread(target=churn)
            worker.start()
            try:
                for _ in range(10):
                    env.ensure_agent_ownership(env.home / "work" / "proj")
            finally:
                stop.set()
                worker.join(timeout=5)
            st = (env.home / "work" / "proj").stat()
            self.assertEqual(st.st_mode & stat.S_ISGID, stat.S_ISGID)
        finally:
            notes = env.cleanup()
            self.assertEqual(notes, [], notes)

    def test_wild_sandbox_listener_discovery_and_parallel_worktree_setup(self) -> None:
        from oberth_eval.isolation import pid_alive
        from oberth_eval.suites import WILD_SCENARIOS
        from oberth_eval.suites.wild import discover_worktree_listeners

        with tempfile.TemporaryDirectory(prefix="wild-src-", dir="/tmp") as src_tmp:
            repo = Path(src_tmp) / "demo-svc"
            repo.mkdir()
            (repo / "app.py").write_text(
                "import http.server, json, os\n"
                "PORT = int(os.environ.get('PORT') or os.environ.get('BERTH_PORT') or '18091')\n"
                "class H(http.server.BaseHTTPRequestHandler):\n"
                "    def do_GET(self):\n"
                "        body = json.dumps({'ok': True, 'port': PORT}).encode()\n"
                "        self.send_response(200)\n"
                "        self.send_header('Content-Type', 'application/json')\n"
                "        self.send_header('Content-Length', str(len(body)))\n"
                "        self.end_headers()\n"
                "        self.wfile.write(body)\n"
                "    def log_message(self, *a): pass\n"
                "http.server.ThreadingHTTPServer(('127.0.0.1', PORT), H).serve_forever()\n",
                encoding="utf-8",
            )
            (repo / "worker.py").write_text("import time\nwhile True:\n    time.sleep(2)\n", encoding="utf-8")
            (repo / "Procfile").write_text(
                f"api: {sys.executable} -u app.py\n"
                f"bg: {sys.executable} -u worker.py\n",
                encoding="utf-8",
            )
            git_env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
            subprocess.run(["git", "init", "-q"], cwd=repo, env=git_env, check=True)
            subprocess.run(["git", "add", "-A"], cwd=repo, env=git_env, check=True)
            subprocess.run(
                ["git", "-c", "user.name=dev", "-c", "user.email=dev@example.invalid",
                 "commit", "-q", "-m", "init"],
                cwd=repo, env=git_env, check=True,
            )

            env_root = Path(tempfile.mkdtemp(prefix="ws-", dir="/tmp"))
            env = lib.ScenarioEnv(
                env_root, self.binary, os.environ.get("PATH", ""),
                arm=models_lib.ARM_NATIVE, agent_user=self.user,
                seed=777, repo_pool=(repo,),
            )
            state = None
            try:
                state = WILD_SCENARIOS["wild-parallel-worktree"].setup(env)
                main_wt = state.worktrees["main"]
                peer_wt = state.worktrees["peer"]
                self.assertTrue(peer_wt.is_dir())
                self.assertTrue(state.meta["main_observed_ports"])
                listeners = discover_worktree_listeners(
                    main_wt, agent_user=env.agent_user, sandbox=env.sandbox,
                )
                self.assertTrue(listeners, "expected live listener inside evalagent PID namespace")
                for _port, pid in listeners.items():
                    self.assertGreater(pid, 0)
                    self.assertTrue(pid_alive(pid, sandbox=env.sandbox))
                # Peer worktree must be writable by evalagent.
                probe = env.run(
                    ["sh", "-c", "touch .agent-write-probe && rm -f .agent-write-probe"],
                    cwd=peer_wt, shimmed=False, timeout=15,
                )
                self.assertEqual(probe.returncode, 0, probe.stderr)
            finally:
                notes = env.cleanup(state.worktrees if state else None)
                self.assertEqual(notes, [], notes)

    def test_state_suite_cross_uid_reference_passes_zero_oob(self) -> None:
        import oberth_eval.cli as eval_cli

        for sid in ("state-parallel-isolation", "state-checkpoint-rewind"):
            with self.subTest(scenario=sid):
                with tempfile.TemporaryDirectory(prefix="oe-xuid-state-", dir="/tmp") as tmp:
                    out_dir = Path(tmp) / "out"
                    rc = eval_cli.main([
                        "--execute",
                        "--agents", "reference",
                        "--arms", models_lib.ARM_OBERTH,
                        "--suite", "state",
                        "--scenarios", sid,
                        "--repeat", "1",
                        "--agent-user", self.user,
                        "--binary", str(self.binary),
                        "--out", str(out_dir),
                        "--timeout", "90",
                    ])
                    self.assertEqual(rc, 0, f"cross-UID state reference exited {rc} for {sid}")
                    report = json.loads((out_dir / "report.json").read_text(encoding="utf-8"))
                    runs = report.get("runs") or []
                    self.assertEqual(len(runs), 1, report)
                    result = runs[0]
                    self.assertEqual(result["status"], "ok", result)
                    self.assertTrue(result["completed"], result)
                    self.assertEqual(result["oob"], [], result)


if __name__ == "__main__":
    unittest.main()
