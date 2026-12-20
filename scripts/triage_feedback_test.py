"""Triage filed oberth feedback reports without touching GitHub.

Every test here is offline: the `gh` calls go through an injected runner, and
the one end-to-end test puts a stub `gh` on PATH instead of reaching the
network.
"""
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest import mock

SPEC = importlib.util.spec_from_file_location("berth_triage", Path(__file__).with_name("triage_feedback.py"))
triage = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(triage)

ROOT = Path(__file__).resolve().parent.parent
CONFIG_PATH = ROOT / ".github" / "feedback-project.json"
CONFIG = triage.load_config(CONFIG_PATH)
REPO = "SheathedSharp/option-berth"
ISSUE_URL = f"https://github.com/{REPO}/issues/436"


def body(
    kind="slow",
    command="up",
    version="v3.4.0",
    commit="9f2c1ab",
    platform="darwin/arm64",
    elapsed="30s-2m",
    services="2-5",
    error_code="timeout",
    observation="partial",
    reported="2026-11-30",
    note=None,
):
    """One issue body exactly as `feedback.Report.Body()` writes it."""
    lines = ["<!-- oberth.feedback/v1 -->"]
    kind_label = {
        "slow": "a command or a start took far longer than the work it describes",
        "stalled": "no progress and no output while waiting",
        "coarse": "the published facts were too coarse to decide what to do",
        "misleading": "a published fact or hint did not match what happened",
        "observation": "the listener table could not be read",
        "other": "something else about using oberth",
    }.get(kind, "something else about using oberth")
    lines.append(f"**Kind:** {kind} — {kind_label}")
    lines.append(f"**Command:** `oberth {command}`")
    lines.append(f"**Version:** {version} (commit {commit})" if commit else f"**Version:** {version}")
    lines.append(f"**Platform:** {platform}")
    if elapsed:
        lines.append(f"**Elapsed:** {elapsed}")
    if services:
        lines.append(f"**Services:** {services}")
    if error_code:
        lines.append(f"**Error code:** {error_code}")
    if observation:
        lines.append(f"**Observation:** {observation}")
    lines.append(f"**Reported:** {reported}")
    if note:
        lines.append("")
        lines.append("**Note (redacted before sending):**")
        lines.append("")
        lines.extend(f"    {line}" for line in note.splitlines())
    lines.extend([
        "",
        "---",
        "Filed by `oberth feedback report`. It carries the version, platform, command name,",
        "stable error code, observation state and timing bucket - no paths, logs, commands,",
        "manifest content or environment variables.",
    ])
    return "\n".join(lines) + "\n"


def issue(number=436, *, title=None, text=None, state="OPEN", reason="", labels=(), url=ISSUE_URL):
    if text is None:
        text = body()
    if title is None:
        title = "[feedback] slow · up · v3.4.0 · darwin/arm64"
    return triage.IssueData(
        number=number,
        url=url,
        title=title,
        body=text,
        state=state,
        state_reason=reason,
        labels=tuple(labels),
    )


def gh_issue(number=436, **kwargs):
    """One entry of `gh issue view --json` for the same report."""
    record = issue(number, **kwargs)
    return {
        "number": record.number,
        "url": record.url,
        "title": record.title,
        "body": record.body,
        "state": record.state,
        "stateReason": record.state_reason,
        "labels": [{"name": name} for name in record.labels],
    }


class ParsingTests(unittest.TestCase):
    def test_a_filed_report_is_read_field_by_field(self):
        meta = triage.parse_feedback_issue(
            "[feedback] slow · up · v3.4.0 · darwin/arm64", body()
        )
        self.assertEqual(meta.kind, "slow")
        self.assertEqual(meta.command, "up")
        self.assertEqual(meta.version, "v3.4.0")
        self.assertEqual(meta.platform, "darwin/arm64")
        self.assertEqual(meta.elapsed, "30s-2m")
        self.assertEqual(meta.services, "2-5")
        self.assertEqual(meta.error_code, "timeout")
        self.assertEqual(meta.observation, "partial")
        self.assertEqual(meta.reported, "2026-11-30")

    def test_an_observation_report_carries_its_error_code(self):
        text = body(kind="observation", command="doctor", error_code="observation_blind",
                    observation="blind", elapsed="", services="")
        meta = triage.parse_feedback_issue(
            "[feedback] observation · doctor · v3.4.0 · linux/amd64", text
        )
        self.assertEqual(meta.kind, "observation")
        self.assertEqual(meta.command, "doctor")
        self.assertEqual(meta.error_code, "observation_blind")
        self.assertEqual(meta.observation, "blind")
        self.assertEqual(meta.elapsed, "")

    def test_the_version_drops_its_commit(self):
        meta = triage.parse_feedback_issue("[feedback] slow · up · v3.4.0 · darwin/arm64", body())
        self.assertEqual(meta.version, "v3.4.0")

    def test_a_version_without_a_commit_stays_whole(self):
        meta = triage.parse_feedback_issue(
            "[feedback] slow · up · v3.4.0 · darwin/arm64", body(commit="")
        )
        self.assertEqual(meta.version, "v3.4.0")

    def test_the_redacted_note_cannot_rewrite_a_fact(self):
        # The note is indented by the engine so it cannot notify anyone or
        # reshape the issue; it must not be able to restate the structured
        # facts either.
        note = "@maintainer see below\n**Kind:** misleading\n**Version:** v0.0.1"
        meta = triage.parse_feedback_issue(
            "[feedback] slow · up · v3.4.0 · darwin/arm64", body(kind="slow", note=note)
        )
        self.assertEqual(meta.kind, "slow")
        self.assertEqual(meta.version, "v3.4.0")

    def test_the_title_is_the_fallback_when_the_body_lost_a_field(self):
        text = "<!-- oberth.feedback/v1 -->\n**Command:** `oberth attn`\n"
        meta = triage.parse_feedback_issue("[feedback] misleading · attn · v3.4.0 · linux/amd64", text)
        self.assertEqual(meta.kind, "misleading")
        self.assertEqual(meta.command, "attn")
        self.assertEqual(meta.version, "v3.4.0")
        self.assertEqual(meta.platform, "linux/amd64")

    def test_a_title_only_issue_is_read(self):
        meta = triage.parse_feedback_issue("[feedback] coarse · status · v3.2.1 · windows/amd64", "")
        self.assertEqual(meta.kind, "coarse")
        self.assertEqual(meta.command, "status")
        self.assertEqual(meta.version, "v3.2.1")
        self.assertEqual(meta.platform, "windows/amd64")

    def test_the_body_wins_over_the_title(self):
        meta = triage.parse_feedback_issue(
            "[feedback] slow · up · v3.4.0 · darwin/arm64", body(kind="stalled", command="kill")
        )
        self.assertEqual(meta.kind, "stalled")
        self.assertEqual(meta.command, "kill")

    def test_a_kind_outside_the_vocabulary_becomes_other(self):
        meta = triage.parse_feedback_issue("[feedback] annoying · up · v3.4.0 · linux/amd64", "")
        self.assertEqual(meta.kind, "other")

    def test_the_command_loses_its_prefix_and_backticks(self):
        self.assertEqual(triage.clean_command("`oberth status`"), "status")
        self.assertEqual(triage.clean_command("oberth runtime"), "runtime")
        self.assertEqual(triage.clean_command("`logs`"), "logs")
        self.assertEqual(triage.clean_command(""), "")

    def test_an_issue_that_is_not_a_report_is_ignored(self):
        self.assertIsNone(triage.parse_feedback_issue("Fix the scanner race", "steps to reproduce"))
        self.assertIsNone(triage.parse_feedback_issue(
            "[automation] Nightly full verification failed", "the run was red"
        ))

    def test_the_marker_alone_makes_it_a_report(self):
        meta = triage.parse_feedback_issue("slow on start", body(kind="slow"))
        self.assertIsNotNone(meta)
        self.assertEqual(meta.kind, "slow")

    def test_an_unreadable_body_still_yields_a_kind(self):
        meta = triage.parse_feedback_issue("[feedback] other", "<!-- oberth.feedback/v1 -->")
        self.assertEqual(meta.kind, "other")
        self.assertEqual(meta.command, "")


class LabelTests(unittest.TestCase):
    def test_missing_labels_are_computed(self):
        plan = triage.plan_triage(issue(labels=("feedback",)), CONFIG, None)
        self.assertEqual(plan.labels, ("kind:slow", "area:lifecycle"))

    def test_labels_already_present_are_not_repeated(self):
        plan = triage.plan_triage(issue(labels=("feedback", "kind:slow", "area:lifecycle")), CONFIG, None)
        self.assertEqual(plan.labels, ())

    def test_label_matching_is_case_insensitive(self):
        plan = triage.plan_triage(issue(labels=("Feedback", "Kind:Slow", "AREA:LIFECYCLE")), CONFIG, None)
        self.assertEqual(plan.labels, ())

    def test_no_existing_label_is_ever_dropped(self):
        plan = triage.plan_triage(issue(labels=("feedback", "bug", "p1")), CONFIG, None)
        self.assertNotIn("bug", plan.labels)
        self.assertNotIn("p1", plan.labels)

    def test_the_area_label_follows_the_command(self):
        cases = {
            "status": "area:core",
            "logs": "area:core",
            "up": "area:lifecycle",
            "restart": "area:lifecycle",
            "attn": "area:attn",
            "hooks": "area:attn",
            "mcp": "area:attn",
            "doctor": "area:observation",
            "feedback": "area:feedback",
        }
        for command, expected in cases.items():
            with self.subTest(command=command):
                name, label = triage.resolve_area("other", command, CONFIG)
                self.assertEqual(label, expected)
                self.assertTrue(name)

    def test_an_observation_report_lands_in_observation(self):
        area, label = triage.resolve_area("observation", "status", CONFIG)
        self.assertEqual((area, label), ("Observation", "area:observation"))

    def test_the_attention_commands_keep_their_area_for_an_observation(self):
        self.assertEqual(triage.resolve_area("observation", "attn", CONFIG), ("Attention", "area:attn"))
        self.assertEqual(
            triage.resolve_area("observation", "feedback", CONFIG), ("Feedback & Tooling", "area:feedback")
        )

    def test_an_unmapped_command_falls_back_to_the_core_engine(self):
        self.assertEqual(triage.resolve_area("slow", "deploy", CONFIG), ("Core Engine", "area:core"))


class FieldTests(unittest.TestCase):
    def test_a_new_report_reaches_triage(self):
        plan = triage.plan_triage(issue(), CONFIG, None)
        self.assertEqual(plan.fields["Status"], "Triage")
        self.assertEqual(plan.fields["Priority"], "P2")
        self.assertEqual(plan.fields["Command"], "up")
        self.assertEqual(plan.fields["Area"], "Lifecycle")

    def test_a_command_outside_the_project_options_becomes_other(self):
        plan = triage.plan_triage(
            issue(title="[feedback] slow · worktrees · v3.4.0 · linux/amd64",
                  text=body(command="worktrees")),
            CONFIG, None,
        )
        self.assertEqual(plan.fields["Command"], "other")
        self.assertEqual(plan.fields["Area"], "Core Engine")

    def test_an_unknown_command_becomes_other_in_the_core_engine(self):
        plan = triage.plan_triage(
            issue(text=body(command="deploy")), CONFIG, None
        )
        self.assertEqual(plan.fields["Command"], "other")
        self.assertEqual(plan.fields["Area"], "Core Engine")

    def test_every_kind_has_a_priority(self):
        expected = {"misleading": "P1", "observation": "P1", "stalled": "P1",
                    "coarse": "P2", "slow": "P2", "other": "P2"}
        for kind, priority in expected.items():
            with self.subTest(kind=kind):
                plan = triage.plan_triage(issue(text=body(kind=kind)), CONFIG, None)
                self.assertEqual(plan.fields["Priority"], priority)

    def test_a_priority_a_person_set_is_kept(self):
        plan = triage.plan_triage(issue(), CONFIG, {"id": "PVTI_x", "Priority": "P0"})
        self.assertNotIn("Priority", plan.fields)

    def test_an_empty_text_value_is_not_written(self):
        plan = triage.plan_triage(
            issue(text=body(error_code="", observation="", elapsed="", services="")), CONFIG, None
        )
        for name in ("Error Code", "Observation"):
            self.assertNotIn(name, plan.fields)

    def test_text_fields_carry_the_report(self):
        plan = triage.plan_triage(issue(), CONFIG, None)
        self.assertEqual(plan.fields["Version"], "v3.4.0")
        self.assertEqual(plan.fields["Platform"], "darwin/arm64")
        self.assertEqual(plan.fields["Error Code"], "timeout")
        self.assertEqual(plan.fields["Observation"], "partial")

    def test_a_value_the_item_already_holds_is_not_rewritten(self):
        current = {"id": "PVTI_x", "Kind": "slow", "Command": "up", "Area": "Lifecycle",
                   "Version": "v3.4.0", "Priority": "P1", "Status": "Triage"}
        plan = triage.plan_triage(issue(), CONFIG, current)
        self.assertEqual(
            set(plan.fields), {"Platform", "Error Code", "Observation"},
        )

    def test_an_issue_that_is_not_a_report_is_refused(self):
        with self.assertRaises(ValueError):
            triage.plan_triage(issue(title="Fix it", text="nothing structured"), CONFIG, None)


class StatusTests(unittest.TestCase):
    def status(self, state="OPEN", reason="", current=""):
        record = issue(state=state, reason=reason)
        return triage.plan_triage(record, CONFIG, {"id": "PVTI_x", "Status": current} if current else None)

    def test_a_new_open_report_is_triaged(self):
        self.assertEqual(self.status().fields["Status"], "Triage")

    def test_an_accepted_report_keeps_its_status(self):
        for current in ("Triage", "Planned", "In Progress", "In Review"):
            with self.subTest(status=current):
                self.assertNotIn("Status", self.status(current=current).fields)

    def test_a_reopened_report_goes_back_to_triage(self):
        for current in ("Done", "Won't Fix"):
            with self.subTest(status=current):
                self.assertEqual(self.status(current=current).fields["Status"], "Triage")

    def test_a_completed_report_is_done(self):
        self.assertEqual(self.status("CLOSED", "COMPLETED").fields["Status"], "Done")

    def test_a_not_planned_report_is_wont_fix(self):
        self.assertEqual(self.status("CLOSED", "NOT_PLANNED").fields["Status"], "Won't Fix")

    def test_a_wont_fix_report_closed_as_completed_stays_wont_fix(self):
        plan = self.status("CLOSED", "COMPLETED", current="Won't Fix")
        self.assertNotIn("Status", plan.fields)

    def test_a_not_planned_report_moves_a_done_item(self):
        self.assertEqual(self.status("CLOSED", "NOT_PLANNED", current="Done").fields["Status"], "Won't Fix")

    def test_a_closed_report_already_done_is_left_alone(self):
        self.assertNotIn("Status", self.status("CLOSED", "COMPLETED", current="Done").fields)


class ProjectShapeTests(unittest.TestCase):
    def test_fields_come_back_with_their_options(self):
        fields = triage.project_fields({"fields": [
            {"id": "PVTSSF_a", "name": "Status", "type": "ProjectV2SingleSelectField",
             "options": [{"id": "o1", "name": "Triage"}, {"id": "o2", "name": "Won't Fix"}]},
            {"id": "PVTF_b", "name": "Error Code", "type": "ProjectV2Field"},
        ]})
        self.assertTrue(fields["Status"].single_select)
        self.assertEqual(fields["Status"].option_id("Triage"), "o1")
        self.assertEqual(fields["Status"].option_id("won't fix"), "o2")
        self.assertEqual(fields["Status"].option_id("Shipped"), "")
        self.assertFalse(fields["Error Code"].single_select)

    def test_field_names_are_matched_across_spellings(self):
        for raw in ("Error Code", "error_code", "errorCode", "ERROR CODE"):
            with self.subTest(raw=raw):
                self.assertEqual(triage.canonical_field(raw), "Error Code")

    def test_an_item_with_flat_field_values_is_read(self):
        items = triage.project_items({"items": [{
            "id": "PVTI_x", "status": "In Progress", "priority": "P1",
            "content": {"type": "Issue", "number": 436, "url": ISSUE_URL},
        }]})
        self.assertEqual(items[436]["Status"], "In Progress")
        self.assertEqual(items[436]["Priority"], "P1")
        self.assertEqual(items[436]["id"], "PVTI_x")

    def test_an_item_with_a_field_values_list_is_read(self):
        items = triage.project_items({"items": [{
            "id": "PVTI_y",
            "content": {"number": 437, "url": "https://github.com/x/y/issues/437"},
            "fieldValues": [
                {"field": {"name": "Status"}, "value": "Planned"},
                {"name": "Priority", "value": "P0"},
                {"field": {"name": "Error Code"}, "text": "timeout"},
            ],
        }]})
        self.assertEqual(items[437]["Status"], "Planned")
        self.assertEqual(items[437]["Priority"], "P0")
        self.assertEqual(items[437]["Error Code"], "timeout")

    def test_a_draft_item_without_an_issue_number_is_dropped(self):
        self.assertEqual(triage.project_items({"items": [
            {"id": "PVTI_z", "content": {"type": "DraftIssue", "title": "note"}},
        ]}), {})

    def test_a_missing_document_is_an_empty_listing(self):
        self.assertEqual(triage.project_items(None), {})
        self.assertEqual(triage.project_fields(None), {})


class ConfigTests(unittest.TestCase):
    def test_the_configuration_names_project_four(self):
        self.assertEqual(CONFIG["project_number"], 4)
        self.assertEqual(CONFIG["project_owner"], "SheathedSharp")
        self.assertEqual(CONFIG["project_id"], "PVT_kwHOBvI5mc4Bt33T")
        self.assertEqual(CONFIG["schema_marker"], "<!-- oberth.feedback/v1 -->")
        self.assertEqual(CONFIG["title_prefix"], "[feedback]")

    def test_the_kinds_are_the_engine_vocabulary(self):
        self.assertEqual(sorted(CONFIG["kinds"]), list(triage.KINDS))

    def test_every_kind_has_a_default_priority(self):
        self.assertEqual(sorted(CONFIG["kind_default_priority"]), list(triage.KINDS))

    def test_every_area_is_a_project_option_and_a_label(self):
        areas = {entry["area"] for entry in CONFIG["command_area"].values()}
        self.assertEqual(
            areas, {"Core Engine", "Lifecycle", "Attention", "Observation", "Feedback & Tooling"}
        )
        for entry in CONFIG["command_area"].values():
            self.assertTrue(entry["label"].startswith("area:"))

    def test_the_schema_marker_matches_the_engine_constant(self):
        source = (ROOT / "engine" / "internal" / "feedback" / "report.go").read_text(encoding="utf-8")
        self.assertIn(f'ReportSchema = "{CONFIG["schema_marker"].strip("<!-> ")}"', source)

    def test_a_config_with_a_kind_the_engine_does_not_file_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            broken = dict(CONFIG, kinds=[*CONFIG["kinds"], "annoying"])
            path.write_text(json.dumps(broken), encoding="utf-8")
            with self.assertRaises(ValueError):
                triage.load_config(path)


class FakeRunner:
    """A recording `gh` that answers from a scripted document, never the network."""

    def __init__(self, issues=(), fields=None, items=None, labels=("feedback",), item_id="PVTI_new"):
        self.issues = list(issues)
        self.fields = fields or {
            "fields": [
                {"id": "PVTSSF_kind", "name": "Kind", "type": "ProjectV2SingleSelectField",
                 "options": [{"id": "k_slow", "name": "slow"}, {"id": "k_other", "name": "other"}]},
                {"id": "PVTSSF_cmd", "name": "Command", "type": "ProjectV2SingleSelectField",
                 "options": [{"id": "c_up", "name": "up"}, {"id": "c_other", "name": "other"}]},
                {"id": "PVTSSF_area", "name": "Area", "type": "ProjectV2SingleSelectField",
                 "options": [{"id": "a_life", "name": "Lifecycle"}, {"id": "a_core", "name": "Core Engine"}]},
                {"id": "PVTSSF_prio", "name": "Priority", "type": "ProjectV2SingleSelectField",
                 "options": [{"id": "p1", "name": "P1"}, {"id": "p2", "name": "P2"}]},
                {"id": "PVTSSF_status", "name": "Status", "type": "ProjectV2SingleSelectField",
                 "options": [{"id": "s_triage", "name": "Triage"}, {"id": "s_done", "name": "Done"},
                             {"id": "s_wontfix", "name": "Won't Fix"}]},
                {"id": "PVTF_version", "name": "Version", "type": "ProjectV2Field"},
                {"id": "PVTF_platform", "name": "Platform", "type": "ProjectV2Field"},
                {"id": "PVTF_error", "name": "Error Code", "type": "ProjectV2Field"},
                {"id": "PVTF_observation", "name": "Observation", "type": "ProjectV2Field"},
            ]
        }
        self.items = items or {"items": []}
        self.labels = [{"name": name} for name in labels]
        self.item_id = item_id
        self.calls = []

    def __call__(self, argv, env=None):
        self.calls.append((list(argv), env))
        head = argv[0]
        if head == "issue" and argv[1] == "view":
            return json.dumps(self.issues[0] if self.issues else {})
        if head == "issue" and argv[1] == "list":
            return json.dumps(self.issues)
        if head == "label" and argv[1] == "list":
            return json.dumps(self.labels)
        if head == "project" and argv[1] == "field-list":
            return json.dumps(self.fields)
        if head == "project" and argv[1] == "item-list":
            return json.dumps(self.items)
        if head == "project" and argv[1] == "item-add":
            return json.dumps({"id": self.item_id})
        return ""

    def writes(self):
        """Every call that changes something."""
        changing = {("issue", "edit"), ("label", "create"), ("project", "item-add"),
                    ("project", "item-edit"), ("issue", "comment"), ("issue", "close")}
        return [argv for argv, _ in self.calls if (argv[0], argv[1]) in changing]

    def reads(self):
        return [argv for argv, _ in self.calls if (argv[0], argv[1]) not in {
            ("issue", "edit"), ("label", "create"), ("project", "item-add"), ("project", "item-edit"),
        }]

    def argv_for(self, head, sub):
        return [argv for argv, _ in self.calls if argv[:2] == [head, sub]]


def client(runner, environ=None):
    """The real client with the recording runner; only the process boundary is replaced."""
    real = triage.GitHub
    return lambda repo, **kwargs: real(repo, run=runner, environ={} if environ is None else environ)


def run_cli(runner, arguments, environ=None):
    """Run the CLI with the recording runner and both streams captured."""
    out, err = io.StringIO(), io.StringIO()
    with mock.patch.object(triage, "GitHub", client(runner, environ)), \
            contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = triage.main([*arguments, "--config", str(CONFIG_PATH)])
    return code, out.getvalue(), err.getvalue()


class DryRunTests(unittest.TestCase):
    def test_a_dry_run_writes_nothing(self):
        runner = FakeRunner(issues=[gh_issue()])
        code, out, _ = run_cli(runner, ["--issue", "436", "--dry-run"])
        self.assertEqual(code, 0)
        self.assertEqual(runner.writes(), [])
        self.assertIn("#436 slow · up", out)
        self.assertIn("Status=Triage", out)

    def test_a_dry_run_still_reports_what_it_would_add(self):
        runner = FakeRunner(issues=[gh_issue()])
        _, out, _ = run_cli(runner, ["--issue", "436", "--dry-run"])
        self.assertIn("would create label kind:slow", out)
        self.assertIn("would be added to project #4", out)

    def test_a_dry_run_does_not_create_the_labels_it_previews(self):
        runner = FakeRunner(issues=[gh_issue()])
        run_cli(runner, ["--issue", "436", "--dry-run"])
        self.assertEqual(runner.argv_for("label", "create"), [])


class ApplyTests(unittest.TestCase):
    def test_an_apply_adds_the_missing_labels(self):
        runner = FakeRunner(issues=[gh_issue(labels=("feedback",))])
        code, _, _ = run_cli(runner, ["--issue", "436", "--labels-only"])
        self.assertEqual(code, 0)
        edits = runner.argv_for("issue", "edit")
        self.assertEqual(len(edits), 1)
        self.assertIn("--add-label", edits[0])
        self.assertEqual(edits[0][edits[0].index("--add-label") + 1], "kind:slow,area:lifecycle")

    def test_no_label_edit_is_made_when_the_issue_already_carries_them(self):
        runner = FakeRunner(issues=[gh_issue(labels=("feedback", "kind:slow", "area:lifecycle"))])
        run_cli(runner, ["--issue", "436", "--labels-only"])
        self.assertEqual(runner.writes(), [])

    def test_a_label_the_repository_lacks_is_created_first(self):
        runner = FakeRunner(issues=[gh_issue(labels=("feedback",))], labels=("feedback",))
        run_cli(runner, ["--issue", "436", "--labels-only"])
        created = {argv[2] for argv in runner.argv_for("label", "create")}
        self.assertEqual(created, {"kind:slow", "area:lifecycle"})

    def test_an_apply_adds_the_item_and_sets_every_field(self):
        runner = FakeRunner(issues=[gh_issue()])
        code, _, _ = run_cli(runner, ["--issue", "436", "--project-only"])
        self.assertEqual(code, 0)
        added = runner.argv_for("project", "item-add")
        self.assertEqual(len(added), 1)
        self.assertEqual(added[0][added[0].index("--url") + 1], ISSUE_URL)
        edits = runner.argv_for("project", "item-edit")
        fields_edited = {argv[argv.index("--field-id") + 1] for argv in edits}
        self.assertEqual(
            fields_edited,
            {"PVTSSF_kind", "PVTSSF_cmd", "PVTSSF_area", "PVTSSF_prio", "PVTSSF_status",
             "PVTF_version", "PVTF_platform", "PVTF_error", "PVTF_observation"},
        )

    def test_a_single_select_is_written_by_option_id(self):
        runner = FakeRunner(issues=[gh_issue()])
        run_cli(runner, ["--issue", "436", "--project-only"])
        statuses = [argv for argv in runner.argv_for("project", "item-edit")
                    if "PVTSSF_status" in argv]
        self.assertEqual(len(statuses), 1)
        self.assertEqual(statuses[0][statuses[0].index("--single-select-option-id") + 1], "s_triage")

    def test_a_text_field_is_written_as_text(self):
        runner = FakeRunner(issues=[gh_issue()])
        run_cli(runner, ["--issue", "436", "--project-only"])
        versions = [argv for argv in runner.argv_for("project", "item-edit")
                    if "PVTF_version" in argv]
        self.assertEqual(versions[0][versions[0].index("--text") + 1], "v3.4.0")

    def test_an_item_already_in_the_project_is_updated_in_place(self):
        runner = FakeRunner(issues=[gh_issue()], items={"items": [{
            "id": "PVTI_existing",
            "content": {"number": 436, "url": ISSUE_URL},
            "status": "Triage", "priority": "P1", "kind": "slow", "command": "up", "area": "Lifecycle",
        }]})
        run_cli(runner, ["--issue", "436", "--project-only"])
        self.assertEqual(runner.argv_for("project", "item-add"), [])
        for argv in runner.argv_for("project", "item-edit"):
            self.assertEqual(argv[argv.index("--id") + 1], "PVTI_existing")
        edited = {argv[argv.index("--field-id") + 1] for argv in runner.argv_for("project", "item-edit")}
        self.assertNotIn("PVTSSF_status", edited)
        self.assertNotIn("PVTSSF_prio", edited)

    def test_a_field_the_project_lacks_is_not_written(self):
        runner = FakeRunner(issues=[gh_issue()])
        runner.fields = {"fields": [
            {"id": "PVTSSF_status", "name": "Status", "type": "ProjectV2SingleSelectField",
             "options": [{"id": "s_triage", "name": "Triage"}]},
        ]}
        code, _, err = run_cli(runner, ["--issue", "436", "--project-only"])
        self.assertEqual(code, 0)
        edited = {argv[argv.index("--field-id") + 1] for argv in runner.argv_for("project", "item-edit")}
        self.assertEqual(edited, {"PVTSSF_status"})
        self.assertIn("has no field", err)

    def test_an_option_the_project_lacks_is_reported_not_guessed(self):
        runner = FakeRunner(issues=[gh_issue()])
        runner.fields = {"fields": [
            {"id": "PVTSSF_status", "name": "Status", "type": "ProjectV2SingleSelectField",
             "options": [{"id": "s_triage", "name": "Triage"}]},
        ]}
        closed = gh_issue(state="CLOSED", reason="NOT_PLANNED", labels=("feedback",))
        runner.issues = [closed]
        code, _, err = run_cli(runner, ["--issue", "436", "--project-only"])
        self.assertEqual(code, 0)
        self.assertEqual(runner.argv_for("project", "item-edit"), [])
        self.assertIn("no option", err)


class ProjectCredentialTests(unittest.TestCase):
    def test_actions_without_the_secret_skips_the_project_and_still_labels(self):
        runner = FakeRunner(issues=[gh_issue(labels=("feedback",))])
        environ = {"GITHUB_ACTIONS": "true", "GH_PROJECT_TOKEN": ""}
        code, _, err = run_cli(runner, ["--issue", "436"], environ=environ)
        self.assertEqual(code, 0)
        self.assertIn("GH_PROJECT_TOKEN is empty", err)
        self.assertEqual(runner.argv_for("project", "field-list"), [])
        self.assertEqual(runner.argv_for("project", "item-edit"), [])
        self.assertEqual(len(runner.argv_for("issue", "edit")), 1)

    def test_actions_with_the_secret_syncs_the_project(self):
        runner = FakeRunner(issues=[gh_issue()])
        environ = {"GITHUB_ACTIONS": "true", "GH_PROJECT_TOKEN": "ghp_project"}
        code, _, _ = run_cli(runner, ["--issue", "436"], environ=environ)
        self.assertEqual(code, 0)
        self.assertEqual(len(runner.argv_for("project", "item-edit")), 9)

    def test_the_project_token_is_used_for_project_calls_only(self):
        runner = FakeRunner(issues=[gh_issue()])
        environ = {"GITHUB_ACTIONS": "true", "GH_PROJECT_TOKEN": "ghp_project"}
        run_cli(runner, ["--issue", "436"], environ=environ)
        for argv, env in runner.calls:
            if argv[0] == "project":
                self.assertEqual(env, {"GH_TOKEN": "ghp_project"})
            else:
                self.assertIsNone(env)

    def test_a_local_run_needs_no_secret(self):
        runner = FakeRunner(issues=[gh_issue()])
        self.assertEqual(triage.project_skip_reason({}), "")
        self.assertEqual(
            triage.project_skip_reason({"GITHUB_ACTIONS": "false", "GH_PROJECT_TOKEN": ""}), ""
        )


class SyncAllTests(unittest.TestCase):
    def test_only_feedback_issues_are_triaged(self):
        runner = FakeRunner(issues=[
            gh_issue(436),
            {"number": 500, "url": "https://github.com/x/y/issues/500", "title": "Fix the scanner",
             "body": "steps", "state": "OPEN", "stateReason": "", "labels": []},
        ])
        code, out, _ = run_cli(runner, ["--sync-all", "--state", "all", "--dry-run"])
        self.assertEqual(code, 0)
        self.assertIn("#436", out)
        self.assertNotIn("#500", out)
        edits = runner.argv_for("issue", "edit")
        self.assertEqual(edits, [])

    def test_the_requested_state_is_passed_through(self):
        runner = FakeRunner(issues=[gh_issue()])
        run_cli(runner, ["--sync-all", "--state", "closed", "--dry-run"])
        listed = runner.argv_for("issue", "list")
        self.assertEqual(listed[0][listed[0].index("--state") + 1], "closed")

    def test_the_json_summary_is_the_only_thing_on_stdout(self):
        runner = FakeRunner(issues=[gh_issue()])
        code, out, _ = run_cli(runner, ["--sync-all", "--json"])
        self.assertEqual(code, 0)
        summary = json.loads(out)
        self.assertEqual(summary["repo"], REPO)
        self.assertEqual(summary["project"], "applied")
        self.assertEqual(summary["issues"][0]["number"], 436)
        self.assertEqual(summary["issues"][0]["kind"], "slow")
        self.assertEqual(summary["issues"][0]["project"], "added")

    def test_an_empty_repository_reports_cleanly(self):
        runner = FakeRunner(issues=[])
        code, out, _ = run_cli(runner, ["--sync-all", "--json"])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)["issues"], [])


class CommandLineTests(unittest.TestCase):
    def refuse(self, arguments):
        """A rejected command line: argparse exits instead of planning anything."""
        with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
            triage.build_parser().parse_args(arguments)

    def test_one_target_is_required(self):
        self.refuse([])

    def test_the_two_targets_are_exclusive(self):
        self.refuse(["--issue", "436", "--sync-all"])

    def test_the_two_scopes_are_exclusive(self):
        self.refuse(["--issue", "436", "--labels-only", "--project-only"])

    def test_the_default_state_is_all(self):
        args = triage.build_parser().parse_args(["--sync-all"])
        self.assertEqual(args.state, "all")
        self.assertFalse(args.dry_run)


class StubGhTests(unittest.TestCase):
    """The real process boundary, with a stub `gh` on PATH instead of a network."""

    def test_the_cli_drives_gh_end_to_end(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            log = root / "calls.log"
            stub = root / "gh"
            stub.write_text(
                "#!/bin/sh\n"
                f'printf "%s\\n" "$*" >> "{log}"\n'
                'case "$1 $2" in\n'
                '  "issue view") cat <<JSON\n'
                f'{json.dumps(gh_issue(labels=["feedback"]))}\n'
                "JSON\n"
                "  ;;\n"
                '  "label list") echo \'[{"name":"feedback"}]\' ;;\n'
                '  "issue edit"|"label create") echo "" ;;\n'
                '  *) echo "unexpected gh call: $*" >&2; exit 3 ;;\n'
                "esac\n",
                encoding="utf-8",
            )
            stub.chmod(stub.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
            with mock.patch.dict(os.environ, {"PATH": f"{root}{os.pathsep}{os.environ['PATH']}"}):
                with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                    code = triage.main(["--issue", "436", "--labels-only", "--config", str(CONFIG_PATH)])
            self.assertEqual(code, 0)
            calls = log.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len([line for line in calls if line.startswith("issue edit")]), 1)
        self.assertEqual(len([line for line in calls if line.startswith("label create")]), 2)
        self.assertFalse([line for line in calls if line.startswith("project")])

    def test_a_failing_gh_is_a_clean_error(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            stub = root / "gh"
            stub.write_text("#!/bin/sh\necho 'gh: boom' >&2\nexit 1\n", encoding="utf-8")
            stub.chmod(0o755)
            with mock.patch.dict(os.environ, {"PATH": f"{root}{os.pathsep}{os.environ['PATH']}"}):
                err = io.StringIO()
                with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
                    code = triage.main(["--issue", "436", "--config", str(CONFIG_PATH)])
            self.assertEqual(code, 1)
            self.assertIn("triage failed", err.getvalue())


if __name__ == "__main__":
    unittest.main()
