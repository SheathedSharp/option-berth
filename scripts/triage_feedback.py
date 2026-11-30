#!/usr/bin/env python3
"""Triage filed `oberth feedback` reports into labels and GitHub Project #4.

`oberth feedback report` writes a structured issue body (see
`engine/internal/feedback/report.go`) and a title that repeats the same facts.
This script reads that structure back, decides the labels and the Project V2
field values the report should carry, and applies only the difference.

What it writes, and what it never writes:

- Labels are added, never removed.
- A `Priority` a person already set is kept; the kind default only fills a gap.
- A `Status` a person moved past `Triage` is kept; only a closed report, or a
  report still sitting at `Done` / `Won't Fix`, is moved.
- Every field edit is skipped when the project item already holds that value.

Configuration lives in `.github/feedback-project.json`. `--dry-run` reads and
prints the plan and performs no write at all.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from typing import Callable, Mapping, NamedTuple, Sequence

DEFAULT_CONFIG = Path(".github/feedback-project.json")
SCHEMA_MARKER = "<!-- oberth.feedback/v1 -->"
TITLE_PREFIX = "[feedback]"
TITLE_SEPARATOR = "·"

# The product's fixed vocabulary, from `Kind` in
# engine/internal/feedback/report.go. `load_config` refuses a config whose
# `kinds` list is not these, so the script cannot triage a kind the engine
# does not file.
KINDS = ("coarse", "misleading", "observation", "other", "slow", "stalled")
KIND_OTHER = "other"
COMMAND_OTHER = "other"

FEEDBACK_LABEL = "feedback"
FALLBACK_AREA = ("Core Engine", "area:core")
OBSERVATION_AREA = ("Observation", "area:observation")
# An `observation` report is already an attention-surface report for these
# commands, so their area is the mapped one rather than Observation.
OBSERVATION_KEEP_COMMANDS = frozenset({"attn", "feedback"})

# The Project V2 fields this script may write, in the order it writes them.
PROJECT_FIELDS = (
    "Kind", "Command", "Area", "Version", "Platform", "Error Code",
    "Observation", "Priority", "Status",
)
TEXT_FIELDS = ("Version", "Platform", "Error Code", "Observation")
STATUS_TRIAGE = "Triage"
STATUS_DONE = "Done"
STATUS_WONT_FIX = "Won't Fix"

PROJECT_TOKEN_ENV = "GH_PROJECT_TOKEN"
ISSUE_JSON_FIELDS = "number,url,title,body,state,stateReason,labels"
ISSUE_LIMIT = "500"
LABEL_LIMIT = "200"
ITEM_LIMIT = "500"

LABEL_COLORS = {"feedback": "5319e7", "kind": "d93f0b", "area": "1d76db"}
LABEL_DESCRIPTIONS = {
    "feedback": "Filed by oberth feedback report",
    "kind": "oberth feedback report kind",
    "area": "oberth feedback report area",
}

FIELD_TOKEN = re.compile(r"^\*\*([^*]+?):\*\*[ \t]*(.*)$")
COMMIT_SUFFIX = re.compile(r"\s*\(commit[^)]*\)\s*$", re.IGNORECASE)
FIELD_KEY = re.compile(r"[^a-z0-9]+")
FIELD_ALIASES = {FIELD_KEY.sub("", name.lower()): name for name in PROJECT_FIELDS}


class FeedbackMetadata(NamedTuple):
    """The structured facts a report carries, whether they came from the body or the title."""

    kind: str
    command: str
    version: str
    platform: str
    error_code: str = ""
    observation: str = ""
    elapsed: str = ""
    services: str = ""
    reported: str = ""


class IssueData(NamedTuple):
    """One issue as `gh issue view|list --json` reports it."""

    number: int
    url: str
    title: str
    body: str
    state: str
    state_reason: str
    labels: tuple[str, ...]

    @property
    def closed(self) -> bool:
        return self.state == "CLOSED"

    @property
    def not_planned(self) -> bool:
        return self.state_reason == "NOT_PLANNED"


class TriagePlan(NamedTuple):
    """What one report needs and does not have yet: labels to add, fields to set."""

    number: int
    url: str
    metadata: FeedbackMetadata
    labels: tuple[str, ...]
    fields: dict[str, str]


class ProjectField(NamedTuple):
    id: str
    single_select: bool
    options: dict[str, str]

    def option_id(self, name: str) -> str:
        """The option id for a value, matching gh's spelling exactly first."""
        if name in self.options:
            return self.options[name]
        wanted = name.strip().lower()
        for option, identifier in self.options.items():
            if option.strip().lower() == wanted:
                return identifier
        return ""


class CommandError(RuntimeError):
    def __init__(self, argv: Sequence[str], stderr: str):
        super().__init__(f"gh {' '.join(argv)} failed: {stderr.strip() or 'no stderr'}")
        self.argv = list(argv)
        self.stderr = stderr


# --------------------------------------------------------------------------
# Parsing: the report body, then the title as the fallback for anything a
# hand-edited body lost.
# --------------------------------------------------------------------------


def is_feedback_issue(title: str, body: str) -> bool:
    """Whether this issue is a filed report at all.

    The marker in the body is what `oberth feedback report` writes; the title
    prefix is what a person or an older build produces. Nothing else counts, so
    a hand-written issue is never relabelled by inference.
    """
    return SCHEMA_MARKER in (body or "") or (title or "").strip().startswith(TITLE_PREFIX)


def body_fields(body: str) -> dict[str, str]:
    """The `**Name:** value` lines of a body, keyed by lowercase name.

    Only lines that start at column zero are read. The reporter's own note is
    indented, so a note that quotes a field line cannot overwrite the fact the
    engine wrote.
    """
    fields: dict[str, str] = {}
    for line in (body or "").splitlines():
        match = FIELD_TOKEN.match(line)
        if not match:
            continue
        name = match.group(1).strip().lower()
        fields.setdefault(name, match.group(2).strip())
    return fields


def title_parts(title: str) -> list[str]:
    text = (title or "").strip()
    if not text.startswith(TITLE_PREFIX):
        return []
    return [part.strip() for part in text[len(TITLE_PREFIX):].split(TITLE_SEPARATOR)]


def clean_kind(raw: str) -> str:
    """The kind token, dropping the sentence the body carries after the em dash."""
    text = (raw or "").split("—")[0]
    parts = text.split()
    token = parts[0].lower() if parts else ""
    return token if token in KINDS else KIND_OTHER


def clean_command(raw: str) -> str:
    """The command name without backticks or the `oberth` prefix."""
    text = (raw or "").replace("`", "").strip()
    if text.lower().startswith("oberth"):
        text = text[len("oberth"):].strip()
    parts = text.split()
    return parts[0].lower() if parts else ""


def clean_version(raw: str) -> str:
    return COMMIT_SUFFIX.sub("", (raw or "").strip())


def parse_feedback_issue(title: str, body: str) -> FeedbackMetadata | None:
    """The report's facts, or None when this issue is not a feedback report."""
    if not is_feedback_issue(title, body):
        return None
    fields = body_fields(body)
    parts = title_parts(title)

    def from_title(index: int) -> str:
        return parts[index] if index < len(parts) else ""

    return FeedbackMetadata(
        kind=clean_kind(fields.get("kind") or from_title(0)),
        command=clean_command(fields.get("command") or from_title(1)),
        version=clean_version(fields.get("version") or from_title(2)),
        platform=(fields.get("platform") or from_title(3)).strip(),
        error_code=fields.get("error code", "").strip(),
        observation=fields.get("observation", "").strip(),
        elapsed=fields.get("elapsed", "").strip(),
        services=fields.get("services", "").strip(),
        reported=fields.get("reported", "").strip(),
    )


def issue_from_gh(data: Mapping) -> IssueData:
    labels: list[str] = []
    for label in data.get("labels") or ():
        name = label.get("name") if isinstance(label, Mapping) else label
        if name:
            labels.append(str(name))
    return IssueData(
        number=int(data.get("number") or 0),
        url=str(data.get("url") or ""),
        title=str(data.get("title") or ""),
        body=str(data.get("body") or ""),
        state=str(data.get("state") or "").upper(),
        state_reason=str(data.get("stateReason") or "").upper(),
        labels=tuple(labels),
    )


# --------------------------------------------------------------------------
# Planning: pure functions from (issue, config, current item) to a plan.
# --------------------------------------------------------------------------


def field_value(item: Mapping | None, name: str) -> str:
    if not item:
        return ""
    return str(item.get(name) or "").strip()


def resolve_area(kind: str, command: str, config: Mapping) -> tuple[str, str]:
    """The area name and label for one report.

    An `observation` report names the listener surface unless it is already
    about the attention commands, so it lands in Observation regardless of the
    command it was filed against.
    """
    if kind == "observation" and command not in OBSERVATION_KEEP_COMMANDS:
        return OBSERVATION_AREA
    entry = (config.get("command_area") or {}).get(command)
    if isinstance(entry, Mapping) and entry.get("area") and entry.get("label"):
        return (str(entry["area"]), str(entry["label"]))
    return FALLBACK_AREA


def desired_status(issue: IssueData, current: str) -> str:
    """The status this issue belongs in, given the one it already has.

    A closed report leaves the open pipeline: `not planned` is `Won't Fix`, and
    a `Won't Fix` that was closed as completed stays `Won't Fix` rather than
    reading as shipped. Everything else closed is `Done`.
    """
    if issue.closed:
        if issue.not_planned:
            return STATUS_WONT_FIX
        if current == STATUS_WONT_FIX:
            return STATUS_WONT_FIX
        return STATUS_DONE
    # An open report a person already accepted keeps that decision. Only the
    # unattended states — unset, or the two terminal ones left over from a
    # reopened issue — go back to Triage.
    if current and current not in (STATUS_DONE, STATUS_WONT_FIX):
        return current
    return STATUS_TRIAGE


def plan_triage(issue: IssueData, config: Mapping, current_project_item: Mapping | None) -> TriagePlan:
    """The labels to add and the fields to change; never what is already right."""
    metadata = parse_feedback_issue(issue.title, issue.body)
    if metadata is None:
        raise ValueError(f"issue #{issue.number} is not an oberth feedback report")

    options = set(config.get("command_options") or ())
    command = metadata.command if metadata.command in options else COMMAND_OTHER
    area, area_label = resolve_area(metadata.kind, metadata.command, config)

    wanted = (FEEDBACK_LABEL, f"kind:{metadata.kind}", area_label)
    present = {label.lower() for label in issue.labels}
    labels = tuple(dict.fromkeys(label for label in wanted if label.lower() not in present))

    desired: dict[str, str] = {"Kind": metadata.kind, "Command": command, "Area": area}
    for name, value in zip(TEXT_FIELDS, (
        metadata.version, metadata.platform, metadata.error_code, metadata.observation,
    )):
        if value:
            desired[name] = value

    priority = str((config.get("kind_default_priority") or {}).get(metadata.kind) or "")
    if priority and not field_value(current_project_item, "Priority"):
        desired["Priority"] = priority
    desired["Status"] = desired_status(issue, field_value(current_project_item, "Status"))

    fields = {
        name: desired[name]
        for name in PROJECT_FIELDS
        if name in desired and desired[name] != field_value(current_project_item, name)
    }
    return TriagePlan(
        number=issue.number, url=issue.url, metadata=metadata, labels=labels, fields=fields,
    )


def canonical_field(raw: str) -> str | None:
    """A Project V2 field name from any spelling gh may print for it."""
    name = FIELD_ALIASES.get(FIELD_KEY.sub("", str(raw).lower()))
    return name if name in PROJECT_FIELDS else None


def project_fields(data: Mapping | None) -> dict[str, ProjectField]:
    """`gh project field-list --format json` as field name -> id, type and options."""
    fields: dict[str, ProjectField] = {}
    for item in (data or {}).get("fields") or ():
        if not isinstance(item, Mapping):
            continue
        name = canonical_field(item.get("name") or "")
        if not name or not item.get("id"):
            continue
        options: dict[str, str] = {}
        for option in item.get("options") or ():
            if isinstance(option, Mapping) and option.get("name") and option.get("id"):
                options[str(option["name"])] = str(option["id"])
        declared = str(item.get("type") or "")
        fields[name] = ProjectField(
            id=str(item["id"]),
            single_select="SingleSelect" in declared or bool(options),
            options=options,
        )
    return fields


def item_from_gh(raw: Mapping) -> dict | None:
    """One project item as a flat record: the issue number, its id and its field values.

    The item shape differs between gh versions — some print field values as
    top-level keys, others only inside `fieldValues` — so both are read.
    """
    content = raw.get("content") if isinstance(raw.get("content"), Mapping) else {}
    number = content.get("number") or raw.get("number")
    if not isinstance(number, int) or number <= 0:
        return None
    item: dict = {
        "id": str(raw.get("id") or ""),
        "number": number,
        "url": str(content.get("url") or raw.get("url") or ""),
    }
    for key, value in raw.items():
        name = canonical_field(key)
        if name and isinstance(value, str) and value.strip():
            item.setdefault(name, value.strip())
    for entry in raw.get("fieldValues") or ():
        if not isinstance(entry, Mapping):
            continue
        field = entry.get("field") if isinstance(entry.get("field"), Mapping) else {}
        name = canonical_field(entry.get("name") or field.get("name") or "")
        value = entry.get("value")
        if value is None:
            value = entry.get("text")
        if isinstance(value, Mapping):
            value = value.get("name") or value.get("title") or value.get("text") or ""
        text = str(value or "").strip()
        if name and text:
            item.setdefault(name, text)
    return item


def project_items(data: Mapping | None) -> dict[int, dict]:
    """`gh project item-list --format json` as issue number -> item record."""
    items: dict[int, dict] = {}
    for raw in (data or {}).get("items") or ():
        if not isinstance(raw, Mapping):
            continue
        item = item_from_gh(raw)
        if item is not None:
            items[int(item["number"])] = item
    return items


def project_skip_reason(environ: Mapping[str, str]) -> str:
    """Why Project V2 writes are off, or "" when they may run.

    In Actions the workflow's own token cannot read a project, so the project
    calls need a PAT. Without that secret the labels are still worth applying:
    a missing credential the repository has not configured yet must not turn a
    triage run red.
    """
    if str(environ.get("GITHUB_ACTIONS") or "") != "true":
        return ""
    if str(environ.get(PROJECT_TOKEN_ENV) or "").strip():
        return ""
    return (
        f"{PROJECT_TOKEN_ENV} is empty: Project V2 fields are skipped, labels are still applied. "
        "Set the PROJECT_SYNC_TOKEN repository secret to enable project sync."
    )


def load_config(path: Path) -> dict:
    """Read and validate `.github/feedback-project.json`."""
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"{path} must contain a JSON object")
    required = {
        "repo": str, "project_owner": str, "project_number": int, "project_id": str,
        "kinds": list, "command_options": list, "command_area": dict,
        "kind_default_priority": dict,
    }
    for key, expected in required.items():
        value = data.get(key)
        # A bool is an int in Python; `project_number: true` is not a number.
        if not isinstance(value, expected) or (expected is int and isinstance(value, bool)):
            raise ValueError(f"{path} needs a {expected.__name__} {key!r}")
    unknown = sorted(set(data["kinds"]) - set(KINDS))
    if unknown:
        raise ValueError(f"{path} names kinds the engine does not file: {', '.join(unknown)}")
    return data


# --------------------------------------------------------------------------
# GitHub: the only code that runs `gh`. `run` is injectable so tests stay
# offline.
# --------------------------------------------------------------------------


def run_gh(argv: Sequence[str], env: Mapping[str, str] | None = None) -> str:
    result = subprocess.run(
        ["gh", *argv],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env={**os.environ, **env} if env else None,
    )
    if result.returncode != 0:
        raise CommandError(argv, result.stderr)
    return result.stdout


class GitHub:
    def __init__(
        self,
        repo: str,
        *,
        run: Callable[..., str] = run_gh,
        environ: Mapping[str, str] | None = None,
    ):
        self.repo = repo
        self.environ = dict(os.environ if environ is None else environ)
        self._run = run

    def _call(self, argv: Sequence[str], *, project: bool = False) -> str:
        token = str(self.environ.get(PROJECT_TOKEN_ENV) or "").strip()
        env = {"GH_TOKEN": token} if project and token else None
        return self._run(list(argv), env=env)

    def _json(self, argv: Sequence[str], *, project: bool = False):
        text = self._call(argv, project=project)
        return json.loads(text) if text.strip() else None

    def project_skip_reason(self) -> str:
        return project_skip_reason(self.environ)

    def issue(self, number: int) -> IssueData:
        data = self._json(
            ["issue", "view", str(number), "--repo", self.repo, "--json", ISSUE_JSON_FIELDS]
        ) or {}
        return issue_from_gh(data)

    def issues(self, state: str) -> list[IssueData]:
        data = self._json([
            "issue", "list", "--repo", self.repo, "--state", state,
            "--limit", ISSUE_LIMIT, "--json", ISSUE_JSON_FIELDS,
        ]) or []
        return [issue_from_gh(item) for item in data]

    def label_names(self) -> set[str]:
        data = self._json([
            "label", "list", "--repo", self.repo, "--limit", LABEL_LIMIT, "--json", "name",
        ]) or []
        return {str(item.get("name")) for item in data if isinstance(item, Mapping) and item.get("name")}

    def create_label(self, name: str) -> None:
        prefix = name.split(":", 1)[0]
        self._call([
            "label", "create", name, "--repo", self.repo,
            "--force",
            "--color", LABEL_COLORS.get(prefix, "ededed"),
            "--description", LABEL_DESCRIPTIONS.get(prefix, "oberth feedback triage"),
        ])

    def add_labels(self, number: int, labels: Sequence[str]) -> None:
        self._call([
            "issue", "edit", str(number), "--repo", self.repo, "--add-label", ",".join(labels),
        ])

    def project_fields(self, owner: str, number: int) -> dict[str, ProjectField]:
        return project_fields(self._json([
            "project", "field-list", str(number), "--owner", owner, "--format", "json",
        ], project=True))

    def project_items(self, owner: str, number: int) -> dict[int, dict]:
        return project_items(self._json([
            "project", "item-list", str(number), "--owner", owner,
            "--limit", ITEM_LIMIT, "--format", "json",
        ], project=True))

    def add_item(self, owner: str, number: int, url: str) -> str:
        data = self._json([
            "project", "item-add", str(number), "--owner", owner, "--url", url, "--format", "json",
        ], project=True) or {}
        return str(data.get("id") or "")

    def edit_item(
        self,
        project_id: str,
        item_id: str,
        field_id: str,
        *,
        option_id: str = "",
        text: str = "",
    ) -> None:
        argv = [
            "project", "item-edit", "--project-id", project_id, "--id", item_id,
            "--field-id", field_id,
        ]
        if option_id:
            argv += ["--single-select-option-id", option_id]
        else:
            argv += ["--text", text]
        self._call(argv, project=True)


# --------------------------------------------------------------------------
# Applying a plan.
# --------------------------------------------------------------------------


def apply_labels(github: GitHub, plans: Sequence[TriagePlan], *, dry_run: bool, log) -> None:
    """Add every missing label, creating a label the repository does not define yet."""
    wanted = sorted({label for plan in plans for label in plan.labels})
    if not wanted:
        return
    existing = {name.lower() for name in github.label_names()}
    missing = [label for label in wanted if label.lower() not in existing]
    for label in missing:
        if dry_run:
            log(f"[dry-run] would create label {label}")
            continue
        github.create_label(label)
        log(f"[apply] created label {label}")
    for plan in plans:
        if not plan.labels:
            continue
        joined = ", ".join(plan.labels)
        if dry_run:
            log(f"[dry-run] #{plan.number} would add labels {joined}")
            continue
        github.add_labels(plan.number, plan.labels)
        log(f"[apply] #{plan.number} added labels {joined}")


class FieldEdit(NamedTuple):
    """One field write: a single-select option id, or the text to store."""

    name: str
    field_id: str
    value: str
    option_id: str = ""


def resolve_edits(
    plan: TriagePlan, fields: Mapping[str, ProjectField]
) -> tuple[list[FieldEdit], list[str]]:
    """The edits this plan can make, and one sentence per field it has to leave alone.

    A field or option the project does not define is reported, never guessed at:
    writing `--text` into a single-select fails the whole run, and inventing an
    option is the maintainer's decision, not this script's.
    """
    edits: list[FieldEdit] = []
    problems: list[str] = []
    for name in PROJECT_FIELDS:
        value = plan.fields.get(name)
        if value is None:
            continue
        field = fields.get(name)
        if field is None:
            problems.append(f"#{plan.number}: the project has no field {name!r}; {name} stays unset")
            continue
        if not field.single_select:
            edits.append(FieldEdit(name, field.id, value))
            continue
        option = field.option_id(value)
        if not option:
            problems.append(
                f"#{plan.number}: the project field {name!r} has no option {value!r}; {name} stays unset"
            )
            continue
        edits.append(FieldEdit(name, field.id, value, option))
    return edits, problems


def apply_project(
    github: GitHub,
    plan: TriagePlan,
    *,
    config: Mapping,
    fields: Mapping[str, ProjectField],
    items: Mapping[int, dict],
    dry_run: bool,
    log,
    notice,
) -> str:
    """One issue's field changes: `unchanged`, `added`, `updated` or `skipped`."""
    if not plan.fields:
        return "unchanged"
    edits, problems = resolve_edits(plan, fields)
    for problem in problems:
        notice(problem)
    if not edits:
        return "skipped"
    owner = str(config["project_owner"])
    number = int(config["project_number"])
    project_id = str(config["project_id"])
    item_id = str((items.get(plan.number) or {}).get("id") or "")
    outcome = "updated"

    if dry_run:
        if not item_id:
            log(f"[dry-run] #{plan.number} would be added to project #{number}")
            outcome = "added"
        for edit in edits:
            log(f"[dry-run] #{plan.number} would set {edit.name}={edit.value}")
        return outcome

    if not item_id:
        item_id = github.add_item(owner, number, plan.url)
        if not item_id:
            raise CommandError(["project", "item-add"], f"no item id returned for #{plan.number}")
        outcome = "added"
    for edit in edits:
        if edit.option_id:
            github.edit_item(project_id, item_id, edit.field_id, option_id=edit.option_id)
        else:
            github.edit_item(project_id, item_id, edit.field_id, text=edit.value)
        log(f"[apply] #{plan.number} set {edit.name}={edit.value}")
    return outcome


# --------------------------------------------------------------------------
# CLI.
# --------------------------------------------------------------------------


def log_to(stream) -> Callable[[str], None]:
    def log(message: str) -> None:
        print(message, file=stream)

    return log


def notice(message: str) -> None:
    """A diagnostic: what the run could not do, and why. Never on the JSON stream."""
    print(message, file=sys.stderr)


def collect_issues(github: GitHub, args: argparse.Namespace) -> list[IssueData]:
    if args.issue is not None:
        return [github.issue(args.issue)]
    return github.issues(args.state)


def triage(args: argparse.Namespace) -> int:
    config = load_config(args.config)
    repo = args.repo or str(config["repo"])
    # `--json` keeps stdout machine-readable: every diagnostic goes to stderr.
    log = log_to(sys.stderr if args.json else sys.stdout)
    github = GitHub(repo)
    owner = str(config["project_owner"])
    project_number = int(config["project_number"])

    issues = collect_issues(github, args)
    reports = [issue for issue in issues if parse_feedback_issue(issue.title, issue.body) is not None]
    if not reports:
        log(f"no oberth feedback report to triage in {repo}")
        if args.json:
            print(json.dumps({
                "dry_run": bool(args.dry_run), "issues": [], "labels": not args.project_only,
                "project": "not_requested", "repo": repo,
            }, sort_keys=True))
        return 0

    want_labels = not args.project_only
    want_project = not args.labels_only
    skip = github.project_skip_reason() if want_project else ""
    if skip:
        notice(skip)
        want_project = False

    fields: dict[str, ProjectField] = {}
    items: dict[int, dict] = {}
    if want_project:
        fields = github.project_fields(owner, project_number)
        items = github.project_items(owner, project_number)

    plans = [plan_triage(issue, config, items.get(issue.number)) for issue in reports]
    for plan in plans:
        log(_plan_line(plan))

    if want_labels:
        apply_labels(github, plans, dry_run=args.dry_run, log=log)

    outcomes: dict[int, str] = {}
    for plan in plans:
        if not want_project:
            continue
        outcomes[plan.number] = apply_project(
            github, plan, config=config, fields=fields, items=items,
            dry_run=args.dry_run, log=log, notice=notice,
        )

    if args.json:
        print(json.dumps({
            "repo": repo,
            "dry_run": bool(args.dry_run),
            "labels": want_labels,
            "project": _project_state(args, want_project),
            "issues": [
                {
                    "number": plan.number,
                    "url": plan.url,
                    "kind": plan.metadata.kind,
                    "command": plan.metadata.command,
                    "labels": list(plan.labels),
                    "fields": dict(plan.fields),
                    "project": outcomes.get(plan.number, "not_requested"),
                }
                for plan in plans
            ],
        }, sort_keys=True, ensure_ascii=False))
    return 0


def _project_state(args: argparse.Namespace, want_project: bool) -> str:
    if args.labels_only:
        return "labels-only"
    return "applied" if want_project else "skipped"


def _plan_line(plan: TriagePlan) -> str:
    parts = []
    if plan.labels:
        parts.append("labels +" + " +".join(plan.labels))
    if plan.fields:
        parts.append("fields " + ", ".join(f"{name}={plan.fields[name]}" for name in plan.fields))
    detail = "; ".join(parts) or "nothing to change"
    kind, command = plan.metadata.kind, plan.metadata.command or "?"
    return f"#{plan.number} {kind} · {command}: {detail}"


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--config", type=Path, default=DEFAULT_CONFIG,
                        help="triage configuration (default: .github/feedback-project.json)")
    parser.add_argument("--repo", help="owner/name; overrides the config's repo")
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--issue", type=int, help="triage one issue by number")
    target.add_argument("--sync-all", action="store_true", help="triage every feedback issue in the repo")
    parser.add_argument("--state", choices=("open", "closed", "all"), default="all",
                        help="which issues --sync-all reads (default: all)")
    scope = parser.add_mutually_exclusive_group()
    scope.add_argument("--labels-only", action="store_true", help="apply labels, skip Project V2")
    scope.add_argument("--project-only", action="store_true", help="sync Project V2, skip labels")
    parser.add_argument("--dry-run", action="store_true", help="print the plan and write nothing")
    parser.add_argument("--json", action="store_true", help="emit the summary as JSON on stdout")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        return triage(args)
    except (OSError, ValueError, CommandError, json.JSONDecodeError) as error:
        print(f"triage failed: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
