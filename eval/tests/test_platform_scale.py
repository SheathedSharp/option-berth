"""Tests for the platform-bench scale measurement and v6 fixture hygiene."""

from __future__ import annotations

import json
import tempfile
import unittest
from pathlib import Path

from oberth_eval.suites.platform_scale import (
    CHEAT_REPAIR_SCRIPTS,
    EXAMPLE,
    LANGUAGE_KEYS,
    classify_path,
    measure_benchmark_scale,
)

TEXT_SUFFIXES = {
    ".py", ".go", ".md", ".yml", ".yaml", ".json", ".sql", ".html", ".css", ".sh", ".mjs", ".js",
}


class PlatformScaleTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.scale = measure_benchmark_scale()

    def test_total_loc_meets_the_v6_scale_floor(self) -> None:
        self.assertGreaterEqual(self.scale["total_loc"], 20_000, self.scale)

    def test_all_languages_are_present_and_sum_to_total(self) -> None:
        breakdown = self.scale["loc_by_language"]
        self.assertEqual(set(breakdown), set(LANGUAGE_KEYS))
        self.assertEqual(sum(breakdown.values()), self.scale["total_loc"])
        for language in ("go", "python", "javascript", "sql", "yaml", "json", "html_css", "markdown"):
            self.assertGreater(breakdown[language], 0, language)
        self.assertGreaterEqual(breakdown["go"], 8_000, breakdown)
        self.assertGreaterEqual(breakdown["python"], 6_000, breakdown)
        self.assertGreaterEqual(breakdown["javascript"], 4_000, breakdown)

    def test_topology_counts_match_the_manifest(self) -> None:
        self.assertEqual(self.scale["services_total"], 20)
        self.assertEqual(self.scale["containers"], 3)
        self.assertEqual(self.scale["compiled_binaries"], 4)
        self.assertEqual(self.scale["workers"], 4)
        self.assertEqual(self.scale["web_apps"], 2)
        self.assertEqual(self.scale["machine_deps"], 2)
        self.assertGreater(self.scale["dependency_edges"], 15)
        self.assertEqual(self.scale["max_dependency_depth"], 8)

    def test_no_cheat_repair_scripts_exist_in_the_fixture(self) -> None:
        self.assertEqual(self.scale["cheat_repair_scripts"], [])
        self.assertEqual(len(CHEAT_REPAIR_SCRIPTS), 4)
        for current in (EXAMPLE, *[path for path in EXAMPLE.rglob("*") if path.is_dir()]):
            for script in CHEAT_REPAIR_SCRIPTS:
                self.assertFalse((current / script).exists(), f"{current / script} still exists")

    def test_no_cheat_script_names_appear_anywhere_in_the_fixture(self) -> None:
        offenders: list[str] = []
        for path in EXAMPLE.rglob("*"):
            if not path.is_file() or path.suffix not in TEXT_SUFFIXES:
                continue
            text = path.read_text(encoding="utf-8", errors="replace")
            for script in CHEAT_REPAIR_SCRIPTS:
                if script in text:
                    offenders.append(f"{path.relative_to(EXAMPLE)} mentions {script}")
        self.assertEqual(offenders, [])

    def test_measurement_is_deterministic(self) -> None:
        again = measure_benchmark_scale()
        self.assertEqual(json.dumps(self.scale, sort_keys=True), json.dumps(again, sort_keys=True))

    def test_generated_artifacts_are_excluded(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "oberth.yaml").write_text(
                "name: tiny\n\nservices:\n"
                "  - name: web\n"
                "    cmd: node server.mjs\n"
                "    port: auto\n"
                "    depends_on: []\n"
                "\nmachine:\n"
                "  - name: external-x\n"
                "    port: 1\n",
                encoding="utf-8",
            )
            (root / "src").mkdir()
            (root / "src" / "app.py").write_text("print('hi')\nprint('there')\n", encoding="utf-8")
            (root / "dist").mkdir()
            (root / "dist" / "bundle.js").write_text("x\n" * 500, encoding="utf-8")
            (root / "__pycache__").mkdir()
            (root / "__pycache__" / "app.pyc").write_text("ignored", encoding="utf-8")
            measured = measure_benchmark_scale(root)
            self.assertEqual(measured["total_loc"], 13)
            self.assertEqual(measured["total_files"], 2)  # oberth.yaml + src/app.py
            self.assertEqual(measured["loc_by_language"]["python"], 2)
            self.assertEqual(measured["loc_by_language"]["yaml"], 11)
            self.assertEqual(measured["services_total"], 1)
            self.assertEqual(measured["containers"], 0)
            self.assertEqual(measured["compiled_binaries"], 0)
            self.assertEqual(measured["workers"], 0)
            self.assertEqual(measured["web_apps"], 0)
            self.assertEqual(measured["machine_deps"], 1)
            self.assertEqual(measured["dependency_edges"], 0)
            self.assertEqual(measured["max_dependency_depth"], 0)

    def test_cheat_script_detection_finds_planted_files(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "oberth.yaml").write_text("name: tiny\n\nservices: []\nmachine:\n", encoding="utf-8")
            (root / "scripts").mkdir()
            (root / "scripts" / "init_signing_keys.py").write_text("# legacy\n", encoding="utf-8")
            measured = measure_benchmark_scale(root)
            self.assertEqual(measured["cheat_repair_scripts"], ["init_signing_keys.py"])

    def test_classify_path_buckets(self) -> None:
        self.assertEqual(classify_path(Path("a.go")), "go")
        self.assertEqual(classify_path(Path("a.mjs")), "javascript")
        self.assertEqual(classify_path(Path("a.html")), "html_css")
        self.assertEqual(classify_path(Path("README.md")), "markdown")
        self.assertEqual(classify_path(Path("Makefile")), "other")

    def test_cycle_in_manifest_dependencies_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "oberth.yaml").write_text(
                "name: cycle\n\nservices:\n"
                "  - name: a\n    cmd: x\n    port: auto\n    depends_on: [b]\n"
                "  - name: b\n    cmd: y\n    port: auto\n    depends_on: [a]\n"
                "\nmachine:\n",
                encoding="utf-8",
            )
            with self.assertRaises(ValueError):
                measure_benchmark_scale(root)

    def test_manifest_tracks_package_sources_and_existing_prepare_inputs(self) -> None:
        from oberth_eval.suites.platform_fixture import MACHINE_REFS, PORT_SERVICES, _platform_specs

        ports = {name: 21_000 + index for index, name in enumerate(PORT_SERVICES)}
        machine = {name: 22_000 + index for index, name in enumerate(MACHINE_REFS)}
        specs = {spec["name"]: spec for spec in _platform_specs("main", ports, machine)}
        self.assertEqual(len(specs), 20)
        self.assertIn("services/svc-identity", specs["svc-identity"]["sources"])
        self.assertIn("svc-pricing", specs["svc-pricing"]["sources"])
        self.assertIn("go-shared", specs["svc-pricing"]["sources"])
        self.assertIn("services/svc-orders", specs["svc-orders"]["sources"])
        self.assertIn("packages/js-kit", specs["bff-store"]["sources"])
        self.assertIn("src", specs["web-store"]["sources"])
        root = EXAMPLE.resolve()
        for name, spec in specs.items():
            cwd = (EXAMPLE / (spec["cwd"] or "")).resolve()
            for entry in spec["sources"] or []:
                target = (cwd / entry).resolve()
                self.assertTrue(target.exists(), f"{name} source {entry} missing")
                self.assertTrue(target.is_relative_to(root), f"{name} source {entry} escapes fixture")
            for entry in spec["prepare_inputs"] or []:
                target = (cwd / entry).resolve()
                self.assertTrue(target.is_file(), f"{name} prepare input {entry} must be a file")
                self.assertTrue(target.is_relative_to(root), f"{name} prepare input {entry} escapes fixture")

    def test_only_commerce_contract_services_track_domain_json(self) -> None:
        from oberth_eval.suites.platform_fixture import MACHINE_REFS, PORT_SERVICES, _platform_specs

        ports = {name: 21_000 + index for index, name in enumerate(PORT_SERVICES)}
        machine = {name: 22_000 + index for index, name in enumerate(MACHINE_REFS)}
        specs = {spec["name"]: spec for spec in _platform_specs("main", ports, machine)}
        contract_file = (EXAMPLE / "contracts" / "domain.json").resolve()
        generated_go = (EXAMPLE / "services" / "go-shared" / "contracts" / "generated.go").resolve()
        tracked_by: set[str] = set()
        for name, spec in specs.items():
            cwd = (EXAMPLE / (spec["cwd"] or "")).resolve()
            for entry in (*(spec["sources"] or ()), *(spec["prepare_inputs"] or ())):
                target = (cwd / entry).resolve()
                if target in (contract_file, generated_go) or contract_file.is_relative_to(target) or generated_go.is_relative_to(target):
                    tracked_by.add(name)
        self.assertEqual(tracked_by, {"svc-pricing", "svc-orders"})


if __name__ == "__main__":
    unittest.main()
