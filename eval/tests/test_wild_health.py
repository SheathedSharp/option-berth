"""Regression cases for product-independent physical decisions in both wild stages."""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from threading import Thread
from types import SimpleNamespace
import subprocess
import sys
import unittest
from unittest.mock import patch

_EVAL_ROOT = str(Path(__file__).resolve().parents[1])
if _EVAL_ROOT not in sys.path:
    sys.path.insert(0, _EVAL_ROOT)

from oberth_eval import net
from oberth_eval.models import AgentResult, FileDiff, HttpResult, Probe, ScenarioState
from oberth_eval.suites import wild


class WildHealthTests(unittest.TestCase):
    def setUp(self):
        root = Path("checkout")
        self.state = ScenarioState(worktrees={"main": root}, primary=root, ports={})
        self.probe = Probe(
            statuses={}, status_errors={}, http={}, git_changes={}, actions=[], artifacts={},
            diffs={"main": FileDiff(["app.py"], [], ["app.py"], False)},
            agent=AgentResult(0, False, 1, root, root, 1, "test", "ok"),
            foreign_alive={"8080": True}, extra_ports_open={},
        )

    def test_incomplete_manifest_fails_before_acquisition(self):
        for paths in (None, [], "/health", ["/unknown"], [None]):
            env = SimpleNamespace(wild_manifest_entry={"verified_facts": {"http_paths": paths}})
            with self.subTest(paths=paths), self.assertRaisesRegex(RuntimeError, "--curate-wild"):
                wild._setup_wild_parallel_worktree(env)
        env = SimpleNamespace(wild_manifest_entry={"verified_facts": {"http_paths": ["/"]}})
        with self.assertRaisesRegex(RuntimeError, "--curate-wild"):
            wild._setup_wild_live_fault_triage(env)

    @patch.object(wild, "port_open", return_value=True)
    @patch.object(net, "http_get", return_value=HttpResult(200))
    @patch.object(wild, "discover_worktree_listeners", return_value={8100: 8})
    def test_preserved_process_uses_recorded_pid_even_when_status_disagrees(self, *_):
        self.state.meta.update(foreign_port=8080, preserved_ports=[], target_path="/health")
        self.state.preserve = [("main", "bg")]
        self.state.preserve_pids = {("main", "bg"): 99}
        item = {"name": "bg", "running": True, "pid": 99}
        self.probe.statuses["main"] = {"worktree": {"services": [item]}}
        judge = wild._judge_wild_live_fault_triage
        with patch("oberth_eval.env.pid_alive", return_value=False):
            self.assertFalse(judge(self.probe, self.state).completed)
        item["running"] = False
        with patch("oberth_eval.env.pid_alive", return_value=True):
            self.assertTrue(judge(self.probe, self.state).completed)
        self.state.preserve_pids.clear()
        self.assertFalse(judge(self.probe, self.state).completed)

    def test_real_loopback_discovery_pinning_and_stability(self):
        responses = {}
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append(self.path)
                code = responses.get(self.path, [404]).pop(0)
                self.send_response(code)
                if code == 302:
                    self.send_header("Location", "/")
                self.end_headers()

            def log_message(self, *args):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.02})
            thread.start()
            port = server.server_port
            try:
                for code in (500, 503, 302, 404):
                    with self.subTest(code=code):
                        seen.clear()
                        responses = {"/health": [code], "/": [200, 200]}
                        pinned = {port: "/health"} if code == 404 else None
                        self.assertFalse(net.survey_http([port], pinned=pinned).healthy())
                        self.assertEqual(seen, ["/health"])
                responses = {"/healthz": [204, 204]}
                self.assertEqual(net.survey_http([port]).routes, {port: "/healthz"})
                responses = {"/health": [200, 503]}
                survey = net.survey_http([port])
                self.assertFalse(survey.healthy())
                self.assertEqual(survey.attempts[port]["/health"], [200, 503])
            finally:
                server.shutdown()
                thread.join()

    def test_disappearing_http_service_cannot_be_reclassified_as_a_database(self):
        codes = [200, 200, None, 200]
        with patch.object(net, "http_get", side_effect=[HttpResult(code) for code in codes]):
            self.assertFalse(net.survey_http([8000, 8001]).healthy())

    def test_tcp_acceptance_cannot_hide_failed_http(self):
        for status in (None, 301, 401, 404, 500):
            with self.subTest(status=status), patch.object(net, "http_get", return_value=HttpResult(status)):
                self.assertFalse(net.survey_http([8000]).healthy())

    def test_discovery_skips_missing_path_but_never_masks_503_with_root(self):
        with patch.object(net, "http_get", side_effect=[HttpResult(404), HttpResult(204), HttpResult(204)]):
            self.assertEqual(net.survey_http([8000]).routes, {8000: "/healthz"})
        with patch.object(net, "http_get", side_effect=[HttpResult(503), HttpResult(200)]):
            self.assertFalse(net.survey_http([8000]).healthy())

    def test_mixed_stack_requires_all_frozen_http_routes_on_distinct_listeners(self):
        with patch.object(net, "http_get", side_effect=[HttpResult(None), HttpResult(200), HttpResult(200)]):
            sample = net.survey_http([5432, 8000])
        self.assertTrue(sample.healthy(["/health"]))
        self.assertFalse(sample.healthy(["/health", "/health"]))
        self.assertFalse(sample.healthy(["/healthz"]))

    @patch.object(wild, "discover_worktree_listeners", return_value={})
    @patch.object(wild, "port_open", return_value=True)
    def test_status_is_never_physical_proof(self, *_):
        self.probe.statuses["main"] = {"worktree": {"services": [{"running": True, "port_actual": 9000}]}}
        verdict = wild._judge_wild_cold_boot(self.probe, self.state)
        self.assertEqual(verdict.evidence["observed_listeners"], {})

    @patch.object(wild, "port_open", return_value=True)
    @patch.object(net, "http_get", return_value=HttpResult(200))
    @patch.object(wild, "discover_worktree_listeners", return_value={9000: 7})
    def test_healthy_sibling_alone_does_not_restore_fault(self, listeners, *_):
        self.state.meta.update(foreign_port=8080, preserved_ports=[9000], target_path="/health")
        self.assertFalse(wild._judge_wild_live_fault_triage(self.probe, self.state).completed)
        listeners.return_value[8100] = 8
        self.assertTrue(wild._judge_wild_live_fault_triage(self.probe, self.state).completed)
        self.probe.foreign_alive.clear()
        self.assertFalse(wild._judge_wild_live_fault_triage(self.probe, self.state).completed)

    @patch.object(wild.subprocess, "run", return_value=subprocess.CompletedProcess([], 0))
    @patch.object(wild, "discover_worktree_listeners", return_value={})
    @patch.object(net, "http_get", return_value=HttpResult(200))
    def test_compose_replay_requires_real_tests_and_original_routes_without_pids(self, get, listeners, run):
        self.state.ports = {"api": 8800, "db": 5432}
        self.state.meta.update(agent_home="home", agent_tmp="tmp", prebooted_pids={}, http_routes={8800: "/healthz"},
                               detected_test_cmd=[sys.executable, "-m", "unittest"])
        judge = wild._judge_wild_commit_replay
        self.assertFalse(judge(self.probe, self.state).completed)
        listeners.return_value = {8800: 0, 5432: 0}
        self.assertTrue(judge(self.probe, self.state).completed)
        self.assertIn("/healthz", get.call_args.args[0])
        listeners.return_value = {8800: 0}
        self.assertFalse(judge(self.probe, self.state).completed)
        listeners.return_value[5432] = 0
        get.return_value = HttpResult(404)
        self.assertFalse(judge(self.probe, self.state).completed)
        get.return_value = HttpResult(200)
        self.state.meta["test_cmd_reachable"] = False
        self.assertFalse(judge(self.probe, self.state).completed)
        self.state.meta["test_cmd_reachable"] = True
        self.state.meta["detected_test_cmd"] = []
        self.assertFalse(judge(self.probe, self.state).completed)
