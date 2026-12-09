"""Unit tests for Codex model catalog preparation."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import oberth_eval.codex_catalog as codex_catalog  # noqa: E402
import oberth_eval.gateway as gateway  # noqa: E402


def _sample_catalog() -> dict:
    return {
        "models": [
            {
                "slug": "gpt-5.5",
                "display_name": "GPT-5.5",
                "tool_mode": "code",
                "use_responses_lite": True,
                "apply_patch_tool_type": "freeform",
                "template_marker": "from-gpt-5.5",
            },
            {
                "slug": "gpt-6-luna",
                "display_name": "GPT-6 Luna",
                "tool_mode": "code",
                "use_responses_lite": True,
                "default_service_tier": "priority",
                "support_verbosity": True,
                "experimental_supported_tools": ["clock"],
                "upgrade": {"to": "gpt-6"},
                "availability_nux": {"title": "nux"},
            },
        ],
    }


class PrepareCatalogTests(unittest.TestCase):
    def test_patching_builtin_preserves_other_entries(self):
        catalog = _sample_catalog()
        before_other = json.loads(json.dumps(catalog["models"][0]))
        updated, mode = codex_catalog.prepare_codex_catalog(catalog, "gpt-6-luna")
        self.assertEqual(mode, "patched")
        self.assertEqual(len(updated["models"]), 2)
        self.assertEqual(updated["models"][0], before_other)
        luna = updated["models"][1]
        self.assertEqual(luna["slug"], "gpt-6-luna")
        self.assertEqual(luna["tool_mode"], "direct")
        self.assertFalse(luna["use_responses_lite"])

    def test_synthesizing_custom_model_clones_template(self):
        catalog = _sample_catalog()
        updated, mode = codex_catalog.prepare_codex_catalog(catalog, "deepseek-v4.1-flash")
        self.assertEqual(mode, "synthesized")
        self.assertEqual(len(updated["models"]), 3)
        self.assertEqual(updated["models"][0]["slug"], "gpt-5.5")
        self.assertEqual(updated["models"][1]["slug"], "gpt-6-luna")
        synth = updated["models"][2]
        self.assertEqual(synth["slug"], "deepseek-v4.1-flash")
        self.assertEqual(synth["display_name"], "deepseek-v4.1-flash")
        self.assertEqual(synth["tool_mode"], "direct")
        self.assertFalse(synth["use_responses_lite"])
        self.assertEqual(synth["apply_patch_tool_type"], "freeform")
        self.assertTrue(synth["supported_in_api"])
        self.assertFalse(synth["supports_search_tool"])
        self.assertFalse(synth["support_verbosity"])
        self.assertEqual(synth["experimental_supported_tools"], [])
        self.assertNotIn("default_service_tier", synth)
        self.assertNotIn("upgrade", synth)
        self.assertNotIn("availability_nux", synth)

    def test_synthesize_strips_provider_specific_fields_from_fallback_template(self):
        catalog = {"models": [_sample_catalog()["models"][1]]}
        updated, mode = codex_catalog.prepare_codex_catalog(catalog, "deepseek-v4.1-flash")
        self.assertEqual(mode, "synthesized")
        synth = updated["models"][-1]
        self.assertFalse(synth["support_verbosity"])
        self.assertEqual(synth["experimental_supported_tools"], [])
        self.assertNotIn("default_service_tier", synth)
        self.assertNotIn("upgrade", synth)
        self.assertNotIn("availability_nux", synth)

    def test_synthesize_prefers_gpt_5_5_template_when_present(self):
        catalog = _sample_catalog()
        _, mode = codex_catalog.prepare_codex_catalog(catalog, "vendor-model")
        self.assertEqual(mode, "synthesized")
        synth = catalog["models"][-1]
        self.assertEqual(synth["template_marker"], "from-gpt-5.5")
        self.assertEqual(synth["apply_patch_tool_type"], "freeform")
        self.assertEqual(catalog["models"][0]["apply_patch_tool_type"], "freeform")

    def test_synthesize_does_not_inject_removed_function_apply_patch_variant(self):
        catalog = {
            "models": [
                {"slug": "only-one", "tool_mode": "code", "use_responses_lite": True},
            ],
        }
        updated, mode = codex_catalog.prepare_codex_catalog(catalog, "deepseek-v4.1-flash")
        self.assertEqual(mode, "synthesized")
        self.assertNotIn("apply_patch_tool_type", updated["models"][-1])

    def test_synthesize_uses_first_entry_without_preferred_slugs(self):
        catalog = {
            "models": [
                {"slug": "only-one", "tool_mode": "code", "use_responses_lite": True},
            ],
        }
        updated, mode = codex_catalog.prepare_codex_catalog(catalog, "custom-x")
        self.assertEqual(mode, "synthesized")
        self.assertEqual(updated["models"][-1]["slug"], "custom-x")


class FailClosedTests(unittest.TestCase):
    def test_empty_model_name(self):
        with self.assertRaises(ValueError):
            codex_catalog.prepare_codex_catalog(_sample_catalog(), "   ")

    def test_missing_models_list(self):
        with self.assertRaises(ValueError):
            codex_catalog.prepare_codex_catalog({}, "gpt-6-luna")

    def test_empty_models_list(self):
        with self.assertRaises(ValueError):
            codex_catalog.prepare_codex_catalog({"models": []}, "gpt-6-luna")


class CliRoundtripTests(unittest.TestCase):
    def test_cli_writes_valid_json_atomically(self):
        root = Path(__file__).resolve().parents[1]
        with tempfile.TemporaryDirectory() as raw:
            path = Path(raw) / "models.json"
            path.write_text(json.dumps(_sample_catalog()), encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable,
                    "-m",
                    "oberth_eval.codex_catalog",
                    "--catalog",
                    str(path),
                    "--model",
                    "deepseek-v4.1-flash",
                ],
                cwd=root,
                env={**os.environ, "PYTHONPATH": str(root)},
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("synthesized", proc.stdout)
            loaded = json.loads(path.read_text(encoding="utf-8"))
            slugs = [entry["slug"] for entry in loaded["models"]]
            self.assertIn("deepseek-v4.1-flash", slugs)
            self.assertFalse(list(Path(raw).glob("*.tmp")))

    def test_cli_returns_exit_2_on_invalid_json_or_missing_file(self):
        with tempfile.TemporaryDirectory() as raw:
            bad = Path(raw) / "broken.json"
            bad.write_text("{not json", encoding="utf-8")
            self.assertEqual(
                codex_catalog.main(["--catalog", str(bad), "--model", "deepseek-v4.1-flash"]),
                2,
            )
            missing = Path(raw) / "missing.json"
            self.assertEqual(
                codex_catalog.main(["--catalog", str(missing), "--model", "deepseek-v4.1-flash"]),
                2,
            )


class GatewayCustomModelTests(unittest.TestCase):
    def test_run_checks_accepts_deepseek_codex_model_name(self):
        body = (
            b'data: {"type":"response.output_item.added","item":{"type":"function_call",'
            b'"name":"exec_command"}}\n\n'
            b'data: {"type":"response.completed","response":{"id":"resp_1"}}\n\n'
        )

        def post(url, headers, payload, timeout):
            if url.endswith("/responses"):
                if payload.get("model") == "deepseek-v4.1-flash":
                    return 200, "text/event-stream", body
                return 503, "text/plain", b"wrong model"
            return 200, "text/event-stream", body

        models = {
            "responses": "deepseek-v4.1-flash",
            "responses_tools": "deepseek-v4.1-flash",
        }
        passed, failed = gateway.run_checks(
            "https://example.test/v1", "k", ["codex"], models, post=post,
        )
        self.assertEqual(failed, [])
        self.assertEqual(len(passed), 2)


if __name__ == "__main__":
    unittest.main()
