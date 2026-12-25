"""Map changed paths and labels to the CI areas that must run for them."""
import importlib.util
from pathlib import Path
import unittest

ROOT = Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location("berth_changed_areas", Path(__file__).with_name("changed_areas.py"))
areas = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(areas)

TIER1 = set(areas.TIER1_AREAS)


def needed(result):
    return {name for name, required in result.items() if required}


class AreasTests(unittest.TestCase):
    def test_docs_and_skill_changes_stay_in_fast_docs_skill_lane(self):
        for path in (
            "docs/product.md",
            "docs/cli.zh.md",
            "docs/cli/facts.md",
            "README.md",
            "README.zh.md",
            "CONTRIBUTING.md",
            "skills/option-berth/SKILL.md",
            "skills/option-berth/references/operations.md",
            "engine/internal/skill/bundle/SKILL.md",
            "engine/internal/skill/bundle/references/operations.md",
            ".claude-plugin/marketplace.json",
        ):
            with self.subTest(path=path):
                self.assertEqual(needed(areas.areas_for([path])), {"docs_skill"})

    def test_engine_skill_go_code_still_triggers_engine(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/skill/skill.go"])),
            {"engine", "examples", "readiness"},
        )

    def test_ordinary_engine_change_runs_linux_core_without_platform_or_statebranch(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/ports/listen.go"])),
            {"engine", "examples", "readiness"},
        )

    def test_statebranch_change_adds_statebranch_integration(self):
        for path in (
            "engine/internal/statebranch/manager.go",
            "engine/internal/groups/state_resource.go",
        ):
            with self.subTest(path=path):
                got = needed(areas.areas_for([path]))
                self.assertIn("engine", got)
                self.assertIn("statebranch", got)
                self.assertNotIn("macos", got)
                self.assertNotIn("windows", got)

    def test_platform_specific_go_files_trigger_only_their_target_os(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/statebranch/lock_windows.go"])),
            {"engine", "statebranch", "examples", "readiness", "windows"},
        )
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/cmd/kill_isolation_group_windows_test.go"])),
            {"engine", "examples", "readiness", "windows"},
        )
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/display/theme_darwin.go"])),
            {"engine", "examples", "readiness", "macos"},
        )
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/usersvc/usersvc_darwin_test.go"])),
            {"engine", "examples", "readiness", "macos"},
        )

    def test_install_scripts_route_to_scripts_and_their_os(self):
        self.assertEqual(needed(areas.areas_for(["install.sh"])), {"scripts", "macos"})
        self.assertEqual(needed(areas.areas_for(["uninstall.sh"])), {"scripts", "macos"})
        self.assertEqual(needed(areas.areas_for(["install.ps1"])), {"scripts", "windows"})
        self.assertEqual(needed(areas.areas_for(["uninstall.ps1"])), {"scripts", "windows"})
        self.assertEqual(
            needed(areas.areas_for(["scripts/verify_service_lifecycle.py"])),
            {"scripts", "windows"},
        )

    def test_eval_change_only_runs_eval_lane(self):
        self.assertEqual(needed(areas.areas_for(["eval/oberth_eval/runner.py"])), {"eval"})

    def test_git_change_adds_git_area_on_top_of_linux_core(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/git/worktree.go"])),
            {"engine", "git", "examples", "readiness"},
        )

    def test_examples_and_platform_bench_routing(self):
        self.assertEqual(needed(areas.areas_for(["examples/custom-sample/README.md"])), {"examples"})
        self.assertEqual(
            needed(areas.areas_for(["examples/platform-bench/oberth.yaml"])),
            {"examples", "eval", "scripts"},
        )

    def test_scripts_and_packaging_routing(self):
        self.assertEqual(needed(areas.areas_for(["scripts/check_docs.py"])), {"scripts"})
        self.assertEqual(
            needed(areas.areas_for(["scripts/verify-reused-readiness.py"])),
            {"scripts", "readiness"},
        )
        for path in ("VERSION", "LICENSE", "third_party/README.md", "scripts/package_linux.py"):
            with self.subTest(path=path):
                self.assertEqual(needed(areas.areas_for([path])), {"scripts", "packaging"})

    def test_schema_and_observation_changes_trigger_engine_and_docs_skill(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/docs/schema/manifest.schema.json"])),
            {"docs_skill", "engine", "examples", "readiness"},
        )
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/state/observation.go"])),
            {"docs_skill", "engine", "examples", "readiness"},
        )

    def test_ci_change_proves_tier1_linux_pipeline_without_forcing_platform_queues(self):
        for path in (
            ".github/workflows/ci.yml",
            "scripts/changed_areas.py",
            ".github/actions/setup-engine/action.yml",
            ".github/actions/setup-site/action.yml",
        ):
            with self.subTest(path=path):
                self.assertEqual(needed(areas.areas_for([path])), TIER1)

    def test_windows_workflow_change_also_runs_windows(self):
        self.assertEqual(
            needed(areas.areas_for([".github/workflows/windows.yml"])),
            TIER1 | {"windows"},
        )

    def test_pr_labels_opt_into_platform_or_full_matrix(self):
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/ports/listen.go"], labels=["ci:macos"])),
            {"engine", "examples", "readiness", "macos"},
        )
        self.assertEqual(
            needed(areas.areas_for(["engine/internal/ports/listen.go"], labels=["ci:windows"])),
            {"engine", "examples", "readiness", "windows"},
        )
        self.assertEqual(
            needed(areas.areas_for(["docs/product.md"], labels=["ci:full"])),
            set(areas.AREAS),
        )

    def test_site_change_only_runs_the_site_area(self):
        self.assertEqual(needed(areas.areas_for(["site/index.html"])), {"site"})

    def test_file_rules_match_exactly_not_by_prefix(self):
        self.assertEqual(needed(areas.areas_for(["install.sh.bak", "engine_darwin.go"])), set())

    def test_output_names_match_ci_workflow_changes_outputs(self):
        result = areas.areas_for([])
        self.assertEqual(set(result), set(areas.AREAS))

        lines = (ROOT / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8").splitlines()
        in_changes = False
        in_outputs = False
        declared = set()
        for line in lines:
            if line == "  changes:":
                in_changes = True
                continue
            if in_changes and line.startswith("  ") and not line.startswith("   ") and line.strip():
                break
            if in_changes and line == "    outputs:":
                in_outputs = True
                continue
            if in_outputs:
                if line.startswith("      ") and ":" in line:
                    declared.add(line.strip().split(":", 1)[0])
                elif line.strip():
                    break
        self.assertEqual(declared, set(areas.AREAS))


if __name__ == "__main__":
    unittest.main()
