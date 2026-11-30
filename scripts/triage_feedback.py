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

import json
from pathlib import Path
import re
from typing import Mapping, NamedTuple, Sequence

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
ISSUE_LIMIT = "200"
LABEL_LIMIT = "200"
ITEM_LIMIT = "200"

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
    present = set(issue.labels)
    labels = tuple(dict.fromkeys(label for label in wanted if label not in present))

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
