"""Check the v5 skill-contract extractor, size budget, and retired-flag ban."""
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location(
    "berth_skill_contract", Path(__file__).with_name("check_skill_contract.py")
)
contract = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(contract)

CLI = contract.read_contract(ROOT / "docs" / "cli.md")
MCP_SCHEMA = json.loads((ROOT / "engine" / "docs" / "schema" / "mcp.schema.json").read_text())
OBSERVATION = (ROOT / "engine" / "internal" / "state" / "observation.go").read_text()


class ExtractionTests(unittest.TestCase):
    def test_mcp_anchors_extract_three_primitives_and_actions(self):
        anchors = set(contract.mcp_anchors(MCP_SCHEMA))
        for tool in ("berth_sense", "berth_apply", "berth_verify"):
            self.assertIn(("mcp tool", tool), anchors)
        for action in ("up", "fork", "restart", "checkpoint", "reset", "down"):
            self.assertIn(("berth_apply action", action), anchors)

    def test_reference_tokens_match_the_contract_table(self):
        self.assertEqual(
            set(contract.reference_tokens(CLI)),
            {
                "${port}",
                "${url}",
                "${<name>.port}",
                "${<name>.url}",
                "${worktree}",
                "${state.<name>.<field>}",
            },
        )

    def test_observation_states_come_from_the_constants(self):
        self.assertEqual(
            set(contract.observation_states(OBSERVATION)),
            {"observable", "partial", "blind", "bind_denied"},
        )


class GuardTests(unittest.TestCase):
    def test_missing_anchors_are_reported(self):
        anchors = [("mcp tool", "berth_sense"), ("v5 capability", "remapped_subnets")]
        self.assertEqual(contract.missing_anchors(anchors, "berth_sense only"), [("v5 capability", "remapped_subnets")])

    def test_forbidden_v4_tokens_are_rejected(self):
        self.assertEqual(contract.forbidden_tokens_found("run oberth status --brief"), ["--brief"])
        self.assertEqual(contract.forbidden_tokens_found("run oberth logs api --once"), ["--once"])
        self.assertEqual(contract.forbidden_tokens_found("berth_sense and oberth sense"), [])

    def test_read_skill_requires_skill_and_references(self):
        with tempfile.TemporaryDirectory(prefix="berth-skill-") as temporary:
            root = Path(temporary)
            with self.assertRaises(ValueError):
                contract.read_skill(root)
            (root / "SKILL.md").write_text("# skill")
            with self.assertRaises(ValueError):
                contract.read_skill(root)
            (root / "references").mkdir()
            (root / "references" / "berth-v5.md").write_text("# ref")
            text, files = contract.read_skill(root)
            self.assertIn("# ref", text)
            self.assertEqual(len(files), 2)

    def test_size_budget_flags_bloated_skill(self):
        with tempfile.TemporaryDirectory(prefix="berth-skill-") as temporary:
            root = Path(temporary)
            (root / "references").mkdir()
            (root / "SKILL.md").write_text("x" * (contract.MAX_SKILL_MD_BYTES + 10))
            (root / "references" / "berth-v5.md").write_text("ok")
            _, files = contract.read_skill(root)
            errors = contract.check_size_budget(root, files)
            self.assertTrue(any("SKILL.md" in e for e in errors))


class CurrentContractTests(unittest.TestCase):
    def test_default_skill_directory_passes_v5_contract_and_size_budget(self):
        self.assertEqual(contract.DEFAULT_SKILL, ROOT / "skills" / "option-berth")
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            self.assertEqual(contract.main([]), 0)
        self.assertIn("skills/option-berth", output.getvalue())
        text, files = contract.read_skill(contract.DEFAULT_SKILL)
        self.assertEqual(contract.missing_anchors(contract.build_anchors(CLI, MCP_SCHEMA, OBSERVATION), text), [])
        self.assertEqual(contract.forbidden_tokens_found(text), [])
        self.assertEqual(contract.check_size_budget(contract.DEFAULT_SKILL, files), [])
        self.assertEqual(len(files), 2)


if __name__ == "__main__":
    unittest.main()
