"""Unit tests for the agent gateway protocol check. No network calls."""

from __future__ import annotations

import json
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import check_agent_gateway as gateway  # noqa: E402


def fake_post(status: int, content_type: str, body: bytes):
    def post(url, headers, payload, timeout):
        post.seen = (url, headers, payload)
        return status, content_type, body
    post.seen = None
    return post


class BaseTests(unittest.TestCase):
    def test_normalize_base_adds_v1_once(self):
        self.assertEqual(gateway.normalize_base("https://example.test"), "https://example.test/v1")
        self.assertEqual(gateway.normalize_base("https://example.test/v1/"), "https://example.test/v1")

    def test_endpoints_follow_selected_agents(self):
        self.assertEqual(gateway.endpoints_for_agents(["claude"]), ["anthropic"])
        self.assertEqual(gateway.endpoints_for_agents(["codex"]), ["responses", "responses_tools"])
        self.assertEqual(gateway.endpoints_for_agents(["opencode", "pi"]), ["chat"])
        self.assertEqual(gateway.endpoints_for_agents(["claude", "codex", "opencode", "pi"]),
                         ["anthropic", "responses", "responses_tools", "chat"])


class DecisionsTests(unittest.TestCase):
    def test_url_joins_the_base_with_or_without_v1(self):
        for base in ("https://llms.zayju.de", "https://llms.zayju.de/v1", "https://llms.zayju.de/v1/"):
            with self.subTest(base=base):
                self.assertEqual(gateway.decisions_url(base), "https://llms.zayju.de/v1/decisions")
        self.assertEqual(
            gateway.decisions_url("https://openrouter.ai", "/api/alpha/decisions"),
            "https://openrouter.ai/api/alpha/decisions",
        )

    def test_the_score_question_carries_an_array_of_points(self):
        payload = gateway.decisions_payload("m")
        urgency = payload["questions"]["urgency"]
        self.assertEqual(urgency["type"], "score")
        self.assertIsInstance(urgency["criteria"], list)
        self.assertEqual([point["score"] for point in urgency["criteria"]], [0, 1])
        for point in urgency["criteria"]:
            self.assertTrue(point["description"])

    def test_a_results_array_passes_and_the_bearer_header_is_sent(self):
        post = fake_post(200, "application/json",
                         json.dumps({"results": [{"next_option": "inspect_logs"}]}).encode())
        message = gateway.check_decisions("https://example.test", "k", "m", post=post)
        self.assertIn("decisions: ok", message)
        url, headers, payload = post.seen
        self.assertEqual(url, "https://example.test/v1/decisions")
        self.assertEqual(headers["Authorization"], "Bearer k")
        self.assertEqual(payload["model"], "m")
        self.assertIsInstance(payload["questions"]["urgency"]["criteria"], list)

    def test_a_real_answers_object_passes(self):
        post = fake_post(
            200,
            "application/json",
            json.dumps({
                "model": "typesafe/jev-1.14",
                "answers": {
                    "task_relevant": {"type": "noul", "noul": 0.8},
                    "urgency": {"type": "score", "score": 0.9},
                },
            }).encode(),
        )
        self.assertIn("decisions: ok", gateway.check_decisions("https://example.test", "k", "m", post=post))

    def test_a_decisions_array_also_passes(self):
        post = fake_post(200, "application/json", json.dumps({"decisions": [{"choice": "x"}]}).encode())
        self.assertIn("ok", gateway.check_decisions("https://example.test", "k", "m", post=post))

    def test_an_empty_or_missing_result_fails(self):
        for body in (b'{"results": []}', b'{"answers": {}}', b'{"model": "x"}'):
            with self.subTest(body=body):
                post = fake_post(200, "application/json", body)
                with self.assertRaises(gateway.CheckError) as caught:
                    gateway.check_decisions("https://example.test", "k", "m", post=post)
                self.assertIn("answers", str(caught.exception))

    def test_an_http_error_is_reported(self):
        post = fake_post(400, "application/json", b'{"error": "expected array, received object"}')
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_decisions("https://example.test", "k", "m", post=post)
        self.assertIn("HTTP 400", str(caught.exception))


class DecisionsRunChecksTests(unittest.TestCase):
    def test_the_decisions_endpoint_is_checked_only_when_a_model_is_named(self):
        def post(url, headers, payload, timeout):
            if url.endswith("/messages"):
                return 200, "application/json", b'{"type":"message","content":[]}'
            return 200, "application/json", b'{"results":[{"ok":true}]}'

        models = {"anthropic": "a", "chat": "c", "responses": "r", "responses_tools": "r"}
        passed, failed = gateway.run_checks(
            "https://example.test/v1", "k", ["claude"], models, post=post,
        )
        self.assertEqual(failed, [])
        self.assertFalse(any("decisions" in line for line in passed))

        passed, failed = gateway.run_checks(
            "https://example.test/v1", "k", ["claude"], {**models, "decisions": "d"}, post=post,
        )
        self.assertEqual(failed, [])
        self.assertTrue(any("decisions: ok" in line for line in passed))

    def test_the_decisions_path_is_honoured_under_concurrency(self):
        urls = []

        def post(url, headers, payload, timeout):
            urls.append(url)
            return 200, "application/json", b'{"results":[{"ok":true}]}'

        passed, failed = gateway.run_checks(
            "https://example.test", "k", [], {"decisions": "d"}, post=post,
            concurrency=3, decisions_path="/v1/decisions",
        )
        self.assertEqual(failed, [])
        self.assertEqual(urls, ["https://example.test/v1/decisions"] * 3)
        self.assertIn("3/3", passed[0])


class RunChecksTests(unittest.TestCase):
    def test_all_selected_endpoints_are_checked_and_failures_are_collected(self):
        def post(url, headers, payload, timeout):
            if url.endswith("/messages"):
                return 200, "application/json", b'{"type":"message","content":[]}'
            if url.endswith("/chat/completions"):
                return 200, "text/event-stream", b'data: {"choices":[]}\n\n'
            return 200, "application/json", b'{"object":"response"}'

        passed, failed = gateway.run_checks(
            "https://example.test/v1", "k", ["claude", "codex", "opencode"],
            {"anthropic": "a", "chat": "c", "responses": "r", "responses_tools": "r"}, post=post,
        )
        self.assertEqual(len(passed), 2)
        self.assertEqual(len(failed), 2)
        self.assertTrue(any("responses:" in line for line in failed))
        self.assertTrue(any("responses_tools:" in line for line in failed))
        self.assertIn("text/event-stream", failed[0])


class ConcurrencyTests(unittest.TestCase):
    def test_every_concurrency_slot_probes_the_endpoint(self):
        calls = []

        def post(url, headers, payload, timeout):
            calls.append(url)
            return 200, "application/json", b'{"type":"message","content":[]}'

        passed, failed = gateway.run_checks(
            "https://example.test/v1", "key", ["claude"], {"anthropic": "model"},
            post=post, concurrency=4,
        )
        self.assertEqual(failed, [])
        self.assertEqual(len(calls), 4)
        self.assertIn("4/4", passed[0])

    def test_a_failed_concurrent_probe_is_reported_with_the_count(self):
        def post(url, headers, payload, timeout):
            return 503, "text/plain", b"overloaded"

        passed, failed = gateway.run_checks(
            "https://example.test/v1", "key", ["claude"], {"anthropic": "model"},
            post=post, concurrency=2,
        )
        self.assertEqual(passed, [])
        self.assertIn("2/2", failed[0])

    def test_zero_concurrency_is_rejected(self):
        with self.assertRaises(ValueError):
            gateway.run_checks(
                "https://example.test/v1", "key", ["claude"], {"anthropic": "model"},
                concurrency=0,
            )


class AnthropicTests(unittest.TestCase):
    def test_json_message_passes(self):
        post = fake_post(200, "application/json", b'{"type":"message","content":[{"type":"text","text":"ok"}]}')
        self.assertIn("ok", gateway.check_anthropic("https://example.test", "k", "m", post=post))
        self.assertEqual(post.seen[0], "https://example.test/v1/messages")
        self.assertEqual(post.seen[1]["x-api-key"], "k")

    def test_error_status_is_reported(self):
        post = fake_post(401, "application/json", b'{"error":{"message":"bad key"}}')
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_anthropic("https://example.test", "k", "m", post=post)
        self.assertIn("HTTP 401", str(caught.exception))


class ChatTests(unittest.TestCase):
    def test_sse_stream_passes(self):
        body = b'data: {"choices":[{"delta":{"content":"ok"}}]}\n\ndata: [DONE]\n'
        post = fake_post(200, "text/event-stream; charset=utf-8", body)
        self.assertIn("ok", gateway.check_chat("https://example.test", "k", "m", post=post))

    def test_json_body_fails(self):
        post = fake_post(200, "application/json", b'{"choices":[]}')
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_chat("https://example.test", "k", "m", post=post)
        self.assertIn("text/event-stream", str(caught.exception))


class ResponsesTests(unittest.TestCase):
    def test_sse_with_completed_passes(self):
        body = (b'data: {"type":"response.created","response":{"id":"resp_1"}}\n\n'
                b'data: {"type":"response.completed","response":{"id":"resp_1"}}\n\n')
        post = fake_post(200, "text/event-stream", body)
        self.assertIn("responses SSE", gateway.check_responses("https://example.test", "k", "m", post=post))
        self.assertEqual(post.seen[0], "https://example.test/v1/responses")
        self.assertEqual(post.seen[2]["stream"], True)

    def test_non_streaming_json_fails_with_the_observed_shape(self):
        # This is the gateway behavior the check exists to catch: /responses
        # accepts stream=true but answers with one JSON object.
        body = json.dumps({"object": "response", "status": "completed", "output_text": "ok"}).encode()
        post = fake_post(200, "application/json; charset=utf-8", body)
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_responses("https://example.test", "k", "m", post=post)
        message = str(caught.exception)
        self.assertIn("text/event-stream", message)
        self.assertIn("application/json", message)

    def test_sse_without_completed_fails(self):
        body = b'data: {"type":"response.created","response":{"id":"resp_1"}}\n\n'
        post = fake_post(200, "text/event-stream", body)
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_responses("https://example.test", "k", "m", post=post)
        self.assertIn("response.completed", str(caught.exception))


class ResponsesToolTests(unittest.TestCase):
    def test_function_call_event_passes(self):
        body = (b'data: {"type":"response.output_item.added","item":{"type":"function_call",'
                b'"name":"exec_command"}}\n\n'
                b'data: {"type":"response.completed","response":{"id":"resp_1"}}\n\n')
        post = fake_post(200, "text/event-stream", body)
        result = gateway.check_responses_tools("https://example.test", "k", "m", post=post)
        self.assertIn("responses tool call: ok", result)
        self.assertEqual(post.seen[2]["tool_choice"],
                         {"type": "function", "name": "exec_command"})

    def test_text_only_stream_fails(self):
        body = (b'data: {"type":"response.output_text.delta","delta":"ok"}\n\n'
                b'data: {"type":"response.completed","response":{"id":"resp_1"}}\n\n')
        post = fake_post(200, "text/event-stream", body)
        with self.assertRaises(gateway.CheckError) as caught:
            gateway.check_responses_tools("https://example.test", "k", "m", post=post)
        self.assertIn("function_call", str(caught.exception))


if __name__ == "__main__":
    unittest.main()
