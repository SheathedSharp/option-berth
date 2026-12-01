# Feedback triage

`oberth feedback report` turns one report into one issue. `.github/workflows/feedback-triage.yml` and `scripts/triage_feedback.py` turn that issue into the labels and the GitHub Project #4 fields a maintainer sorts from. This page is the triage half; the command itself belongs to the [CLI reference](../cli/infrastructure.md), the report format to `engine/internal/feedback/report.go`, and the delivery path to [architecture](architecture.md).

## What counts as a report

The engine writes the title `[feedback] <kind> · <command> · <version> · <platform>`, and a body that opens with `<!-- oberth.feedback/v1 -->` followed by one `**Name:** value` line each for `Kind`, `Command`, `Version` and `Platform`, plus `Elapsed`, `Services`, `Error code`, `Observation` and `Reported` when they apply. The reporter's own words come last as a note indented by four spaces, so a note that quotes `**Kind:** misleading` cannot restate the facts the engine wrote.

`parse_feedback_issue` accepts an issue only when the marker is in the body or the title starts with `[feedback]`. Every other issue is left alone; nothing is inferred from a hand-written report. The body wins for every field it states, and the title fills only what the body lost, so an issue whose body a maintainer trimmed is still triaged from its title.

A `Kind` outside the engine's vocabulary becomes `other`.

## Labels

Labels are added, never removed. A label the repository does not define yet is created before it is used, because `gh issue edit --add-label` fails on an unknown name.

| Label | Set from |
| --- | --- |
| `feedback` | every filed report |
| `kind:<kind>` | the report's kind: `slow`, `stalled`, `coarse`, `misleading`, `observation` or `other` |
| `area:core` | `status`, `logs`, `events`, `worktrees`, `workplace`, `init`, `git`, `config`, `runtime`, and any command the rows below do not name |
| `area:lifecycle` | `up`, `down`, `restart`, `start`, `kill` |
| `area:attn` | `attn`, `agent` |
| `area:observation` | `doctor` |
| `area:feedback` | `feedback` |

An `observation` report lands in the Observation area whatever command it names, except `attn` and `feedback`, whose own areas already are the surface it reports.

The `command_area` table in [`.github/feedback-project.json`](../../.github/feedback-project.json) is the only place that mapping lives; the label and the project field are read from the same row.

## Project fields

The board is project #4 under `SheathedSharp`. Its owner, number, node id, option lists and default priorities live in [`.github/feedback-project.json`](../../.github/feedback-project.json); the script reads that file rather than carrying a second copy.

| Field | Written from |
| --- | --- |
| `Kind` | the report's kind |
| `Command` | the reported command, or `other` when the config's `command_options` does not list it |
| `Area` | the row the command maps to, `Observation` for an `observation` report, `Core Engine` for anything unmapped |
| `Version`, `Platform`, `Error Code`, `Observation` | the matching line, written only when it is not empty |
| `Priority` | the kind default, and only when the item has none: `P1` for `misleading`, `observation` and `stalled`, `P2` for `coarse`, `slow` and `other` |
| `Status` | the lifecycle below |

Only a field whose value differs from the item's current value is written, so running the script twice over the same report performs no `gh project item-edit` the second time.

The script never creates, deletes or renames a project field or option. A field or option the board does not define is named on stderr and left unset; adding it is a decision made on the board.

## Status lifecycle

| Issue state | Status before | Status after |
| --- | --- | --- |
| open | unset, `Done` or `Won't Fix` | `Triage` |
| open | `Triage`, `Planned`, `In Progress` or `In Review` | unchanged |
| closed as completed | anything but `Won't Fix` | `Done` |
| closed as completed | `Won't Fix` | unchanged |
| closed as not planned | anything | `Won't Fix` |

`Priority` follows the same rule: a value a person set is kept, and the kind default only fills a gap. The script writes no comment and closes no issue, so every state change it makes is one a person can reverse on the board.

## Running it

The workflow starts on `issues: [opened, edited, reopened, closed]` for a report, and on `workflow_dispatch` with `issue_number`, `sync_all` and `dry_run` inputs. A manual run is a dry run unless `dry_run` is false.

```sh
python3 scripts/triage_feedback.py --issue 436 --dry-run
python3 scripts/triage_feedback.py --sync-all --state all --dry-run
python3 scripts/triage_feedback.py --sync-all
python3 scripts/triage_feedback.py --sync-all --json
```

`--sync-all` reads `open`, `closed` or `all` (the default) and triages every issue in the listing that passes `parse_feedback_issue`. `--labels-only` and `--project-only` split the two halves. `--dry-run` reads and prints the plan and performs no write. `--json` puts one summary object on stdout and every diagnostic on stderr, so a caller can parse the stream without filtering prose.

The two halves use different credentials. Labels go through `GH_TOKEN`; project calls go through `GH_PROJECT_TOKEN`. Without the second one the script still applies the labels, says why on stderr and exits 0.

## Enabling Project V2 in Actions

The workflow's own `github.token` can write issues, but it cannot read a project owned by a person. Project sync stays off until a token is stored:

1. Create a personal access token with the `project` scope for an account that can edit project #4.
2. Store it as the repository secret `PROJECT_SYNC_TOKEN`. The workflow passes it to the script as `GH_PROJECT_TOKEN`.
3. Add the project's built-in Auto-add workflow with the filter `is:issue label:feedback`, so a report reaches the board even before any run has touched it.

Until the secret exists, a run applies the labels and prints `GH_PROJECT_TOKEN is empty` on stderr. That is deliberate: a missing setup step is not a failed triage, and a red run for it would train everyone to ignore the check.

## Verification

`scripts/triage_feedback_test.py` proves the parsing, the label and field mapping, the status matrix and the credential split without touching GitHub: the `gh` calls go through an injected runner, and one test drives the real process boundary against a stub `gh` on `PATH`.

```sh
python3 -m unittest scripts.triage_feedback_test
```
