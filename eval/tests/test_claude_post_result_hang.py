"""Claude post-result hang reaping — real subprocesses, no LLM calls."""

from __future__ import annotations

import dataclasses
import json
import os
import signal
import sys
import tempfile
import time
import unittest
from pathlib import Path

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
_TESTS_ROOT = str(Path(__file__).resolve().parent)
for _path in (_EVAL_ROOT, _TESTS_ROOT):
    if _path not in sys.path:
        sys.path.insert(0, _path)

import lib_compat as lib  # noqa: E402
import oberth_eval.agents as agents_mod  # noqa: E402


def _kill_pid(pid: int | None) -> None:
    if pid is None or not lib.pid_alive(pid):
        return
    try:
        os.kill(pid, signal.SIGKILL)
    except OSError:
        pass
    deadline = time.monotonic() + 3.0
    while lib.pid_alive(pid) and time.monotonic() < deadline:
        time.sleep(0.05)


class ClaudePostResultHangTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.root = Path(self._tmpdir.name)
        self.binary = self.root / "fake-oberth"
        self.binary.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        self.binary.chmod(0o755)
        self.env = lib.ScenarioEnv(self.root / "run", self.binary, os.environ.get("PATH", ""))
        self.out_dir = self.root / "agent-out"
        self._original_claude = agents_mod.AGENTS["claude"]

    def tearDown(self) -> None:
        agents_mod.AGENTS["claude"] = self._original_claude
        try:
            self.env.cleanup()
        finally:
            self._tmpdir.cleanup()

    def _write_fake_claude(self, body: str) -> Path:
        script = self.root / "fake-claude.py"
        script.write_text(body, encoding="utf-8")
        script.chmod(0o755)
        agents_mod.AGENTS["claude"] = dataclasses.replace(
            self._original_claude,
            command=str(script),
            base_argv=lambda cwd, prompt, skill: [str(script)],
        )
        return script

    def _run(self, **kwargs: float) -> lib.AgentResult:
        timeout = kwargs.pop("timeout", 20.0)
        grace = kwargs.pop("post_result_grace_s", 0.25)
        started = time.monotonic()
        result = lib.run_agent(
            agents_mod.AGENTS["claude"],
            cwd=self.env.home,
            prompt="task",
            skill=None,
            env=self.env,
            out_dir=self.out_dir,
            timeout=timeout,
            post_result_grace_s=grace,
            **kwargs,
        )
        self._last_duration = time.monotonic() - started
        return result

    def test_hung_claude_after_valid_result_reaped_promptly(self) -> None:
        self._write_fake_claude(
            "#!/usr/bin/env python3\n"
            "import json, sys, time\n"
            "sys.stdout.write(json.dumps({"
            "'type': 'assistant', 'message': {'content': ["
            "{'type': 'tool_use', 'name': 'Bash', 'input': {}}"
            "]}}) + '\\n')\n"
            "sys.stdout.write(json.dumps({"
            "'type': 'result', 'subtype': 'success', 'result': 'all healthy'"
            "}) + '\\n')\n"
            "sys.stdout.flush()\n"
            "time.sleep(60)\n"
        )
        result = self._run(timeout=20, post_result_grace_s=0.25)
        self.assertLess(self._last_duration, 6.0)
        self.assertFalse(result.timed_out)
        self.assertIsNone(result.error)
        self.assertEqual(result.steps, 1)
        self.assertEqual(result.final_message, "all healthy")
        self.assertIn("claude_post_result_hang_reaped", result.notes)

    def test_detached_services_survive_reaping(self) -> None:
        setsid_pid_file = self.root / "setsid.pid"
        nohup_pid_file = self.root / "nohup.pid"
        self._write_fake_claude(
            "#!/usr/bin/env python3\n"
            "import json, os, subprocess, sys, time\n"
            f"setsid_pid = {json.dumps(str(setsid_pid_file))}\n"
            f"nohup_pid = {json.dumps(str(nohup_pid_file))}\n"
            "setsid_code = (\n"
            "    'import os, time, sys\\n'\n"
            "    'open(sys.argv[1], \"w\").write(str(os.getpid()))\\n'\n"
            "    'time.sleep(300)\\n'\n"
            ")\n"
            "if os.fork() == 0:\n"
            "    os.setsid()\n"
            "    if os.fork() == 0:\n"
            "        devnull = os.open(os.devnull, os.O_RDWR)\n"
            "        for fd in (0, 1, 2):\n"
            "            os.dup2(devnull, fd)\n"
            "        if devnull > 2:\n"
            "            os.close(devnull)\n"
            "        os.execl(sys.executable, sys.executable, '-c', setsid_code, setsid_pid)\n"
            "    os._exit(0)\n"
            "os.waitpid(-1, 0)\n"
            "subprocess.Popen(\n"
            "    ['nohup', sys.executable, '-c',\n"
            "     'import os, time, sys\\nopen(sys.argv[1], \"w\").write(str(os.getpid()))\\n"
            "time.sleep(300)', nohup_pid],\n"
            "    stdin=subprocess.DEVNULL,\n"
            "    stdout=subprocess.DEVNULL,\n"
            "    stderr=subprocess.DEVNULL,\n"
            ")\n"
            "wait_until = time.monotonic() + 5.0\n"
            "while time.monotonic() < wait_until:\n"
            "    if (os.path.isfile(setsid_pid) and os.path.getsize(setsid_pid) > 0\n"
            "            and os.path.isfile(nohup_pid) and os.path.getsize(nohup_pid) > 0):\n"
            "        break\n"
            "    time.sleep(0.05)\n"
            "sys.stdout.write(json.dumps({"
            "'type': 'result', 'subtype': 'success', 'result': 'ok'"
            "}) + '\\n')\n"
            "sys.stdout.flush()\n"
            "time.sleep(60)\n"
        )
        detached: list[int] = []
        try:
            result = self._run(timeout=20, post_result_grace_s=0.25)
            self.assertLess(self._last_duration, 6.0)
            self.assertIn("claude_post_result_hang_reaped", result.notes)
            for path in (setsid_pid_file, nohup_pid_file):
                if path.is_file():
                    raw = path.read_text(encoding="utf-8").strip()
                    if raw.isdigit():
                        detached.append(int(raw))
            self.assertGreaterEqual(len(detached), 2, "expected both detached child PIDs")
            for pid in detached:
                self.assertTrue(lib.pid_alive(pid), f"detached pid {pid} should survive reaping")
        finally:
            for pid in detached:
                _kill_pid(pid)

    def test_hung_claude_without_result_still_times_out(self) -> None:
        self._write_fake_claude(
            "#!/usr/bin/env python3\n"
            "import json, sys, time\n"
            "sys.stdout.write(json.dumps({"
            "'type': 'assistant', 'message': {'content': []}"
            "}) + '\\n')\n"
            "sys.stdout.flush()\n"
            "time.sleep(60)\n"
        )
        result = self._run(timeout=1.0, post_result_grace_s=0.2)
        self.assertTrue(result.timed_out)
        self.assertIsNotNone(result.error)
        self.assertIn("timed out", result.error or "")

    def test_hung_claude_after_error_result_preserves_error(self) -> None:
        self._write_fake_claude(
            "#!/usr/bin/env python3\n"
            "import json, sys, time\n"
            "sys.stdout.write(json.dumps({"
            "'type': 'result', 'is_error': True, 'result': 'API Error: 500'"
            "}) + '\\n')\n"
            "sys.stdout.flush()\n"
            "time.sleep(60)\n"
        )
        result = self._run(timeout=20, post_result_grace_s=0.25)
        self.assertFalse(result.timed_out)
        self.assertEqual(result.error, "API Error: 500")
        self.assertIn("claude_post_result_hang_reaped", result.notes)


if __name__ == "__main__":
    unittest.main()
