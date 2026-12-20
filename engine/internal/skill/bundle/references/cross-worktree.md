# Cross-worktree observation

Use this guide when the task explicitly names another local checkout,
repository, or integration workspace. The agent owns the subscription; the
person does not need to start a watcher for the agent.

`workspace:` in `oberth.yaml` is a read-only address reference to another
checkout's service ([manifest.md](manifest.md)). `--workspace NAME` on
`oberth events` is an ephemeral subscription label. They are different things;
do not infer one from the other. `oberth worktrees` (and MCP resource
`oberth://worktrees`) is the read-only bird's-eye overview over the identity
ledger—joined at read time with branch, `running_services` / `declared_services`,
active `ports`, and persisted Attention `health` / `open_alerts` when available—it
is not an events subscription and does not start or stop anything.

## Select and subscribe

Only use relationships stated by the task or the person. Never infer a member
from a port, process name, branch, or model guess. Selectors are additive.
The following names and paths are synthetic placeholders; replace them only
with the worktrees explicitly authorized for the task:

```sh
oberth events --workspace example-integration --worktree /path/to/example-api
oberth events --workspace example-integration --worktree /path/to/example-worker
oberth events --worktree /path/to/example-api --worktree /path/to/example-worker
oberth events --repository <repo-id>
```

Each participating agent supplies its own worktree or repository selector and
the same workspace label. If the task gives no label, derive a stable label
from the explicitly selected roots; the label coordinates members but does not
discover them. Keep the streaming process or session owned by the task, and stop
it when the relation is no longer needed.

The first NDJSON record is a redacted `state.snapshot`; later records are
`state.changed` summaries. A worktree selector follows the runtime service's
existing repository relation and includes sibling worktrees. A workspace is an
ephemeral runtime service relation: the first live member must include a
worktree or repository, and later members may join by workspace name. `--once`
reads a snapshot without registering membership.

If the runtime service lacks `state.scope`, report that limitation and use
bounded worktree-local status reads instead. Do not automatically restart the
runtime service or broaden the selector to make a stream available. If the
stream ends, emits `resync_required`, or reports `workspace_changed`, read a
fresh snapshot with `oberth events --once` before interpreting later changes.

A blind runtime service is not an empty machine. `oberth runtime service status
--json` and `runtime.service.hello` carry the same `observation`; when its
`state` is not `observable`, do not read missing services or ports from a
snapshot as stopped or free. See [operations.md](operations.md).

A change can report a failure kind such as `service_failed`. On one, refresh the
current worktree status and use [operations.md](operations.md) to read the
reason and next step. If the change blocks the task and status publishes
`attn_path`, read [attention.md](attention.md) only for that decision; do
not follow an artifact merely because it exists. Arm a task-scoped
`oberth attn assess --follow` runner when enabled for a relevant ongoing task; bind it to the exact worktree and
reuse only that task's own handle. The runner watches the same handoffs and records local quality
telemetry without starting, stopping, or restarting a service. Do not add a
second events watcher for that same follow task: current engines already own
the change feed, with exact-task filtering and polling fallback. A broader
integration relation remains a separate, explicitly selected observation need.

The stream contains runtime facts only: no commands, working directories,
logs, or environment values. It never starts, stops, or restarts a service.
