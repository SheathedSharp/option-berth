"""Selection evidence and arm-specific outcomes for the wild report."""

import json
from pathlib import Path
import tempfile
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from oberth_eval.sample_report import render_samples, sample_distribution, selection_summary


class SampleReportTests(unittest.TestCase):
    def row(self, arm="native", status="ok", repeat=1):
        return {
            "agent": "test", "arm": arm, "scenario": "wild-cold-boot", "repeat": repeat,
            "status": status, "completed": status == "ok", "seed": 41 + repeat,
            "repo_meta": {
                "repo_full_name": "sample/app", "commit_sha": "b" * 40, "mode": "zero-prep",
                "topology": {"languages": ["Python", "Go"], "file_count": 7, "loc": 500, "service_count": 2},
            },
        }

    def test_checkout_differences_and_errors_remain_visible(self):
        runs = [self.row(), self.row(status="agent_error", repeat=2), self.row(arm="oberth")]
        runs[-1]["repo_meta"]["commit_sha"] = "a" * 40
        runs.append(self.row(status="harness_error", repeat=3))
        runs[-1].pop("repo_meta")
        runs.extend([dict(self.row(), agent="reference"), dict(self.row(), scenario="smoke")])
        native, treated, unknown = sample_distribution(runs)
        self.assertEqual((native["completed"], native["valid_runs"], native["agent_errors"]), (1, 2, 1))
        self.assertEqual(native["languages"], ["Go", "Python"])
        self.assertEqual((unknown["loc"], unknown["valid_runs"], unknown["harness_errors"]), (None, 0, 1))
        text = "\n".join(render_samples({"runs": runs}))
        for label in (native["commit_sha"], treated["commit_sha"], "1 / 2", "n/a (n=0)",
                      "1 reference", "1 other fixture", "not recorded"):
            self.assertIn(label, text)

    def test_strategy_size_and_stack_are_not_pooled(self):
        rows = [self.row(repeat=i) for i in range(1, 5)]
        rows[1]["repo_meta"]["mode"] = "pre-adopt"
        rows[2]["repo_meta"]["topology"]["loc"] = 1500
        rows[3]["repo_meta"]["topology"]["languages"] = ["Go"]
        self.assertEqual(len(sample_distribution(rows)), 4)

    def test_shared_manifest_exclusions_are_counted_once_across_shards(self):
        from oberth_eval.runner import merge_reports

        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            selection = {"frozen_slots": 4, "exclusions": {"HTTP health failed": 2}}
            shards = []
            for name in ("wild-cold-boot", "wild-commit-replay"):
                path = root / (name + ".json")
                path.write_text(json.dumps({
                    "build": {"sha256": "b" * 64}, "repeat": 2, "scenarios": [name],
                    "wild_manifest_sha256": "c" * 64, "wild_selection": selection, "runs": [],
                }))
                shards.append(str(path))
            self.assertEqual(merge_reports(shards, root, require_comparable=False), 0)
            merged = json.loads((root / "report.json").read_text())
            self.assertEqual(merged["wild_selection"], selection)
            self.assertIn("2 exclusion records", (root / "report.md").read_text())
            changed = json.loads(path.read_text())
            changed["wild_selection"]["exclusions"] = {}
            path.write_text(json.dumps(changed))
            self.assertEqual(merge_reports(shards, root, require_comparable=False), 1)

    def test_selection_never_copies_free_text_or_recipes(self):
        data = selection_summary({
            "entries": {"slot": {"setup_recipe": "private"}},
            "skipped_candidates": [
                {"reason": "no healthy HTTP stack: private"},
                {"reason": "curator rejected candidate: private"},
                {"reason": "unknown private diagnostic"},
            ],
        })
        self.assertEqual(data, {
            "frozen_slots": 1,
            "exclusions": {"HTTP health failed": 1, "curator rejected": 1, "unclassified": 1},
        })
        self.assertIsNone(selection_summary(None))
        self.assertIsNone(selection_summary({})["exclusions"])
        self.assertEqual(selection_summary({"skipped_candidates": []})["exclusions"], {})
