---
name: option-berth
description: Start, stop, restart, inspect, or debug local development services, background servers, port conflicts, or parallel Git worktrees with oberth — including repositories without an existing oberth.yaml (use oberth start -d for detached servers that survive tool/agent exit, or oberth up/status/logs/runtime inspect when a manifest exists).
metadata:
  version: "0.18.0"
  source: "github.com/SheathedSharp/option-berth"
---

# option-berth

`oberth` gives you a single reality-first view of local services, listeners,
Docker Compose containers (running and exited), declared port conflicts,
Compose hazards, and Git worktrees via MCP (`oberth_*`) or CLI (`oberth ... --json`).

## Decision Card (pick the smallest path)

1. **Docker Compose repo without `oberth.yaml`**: Call `oberth_inspect` once
   (and `oberth_inspect(scope="worktrees")` in parallel worktrees). It reports
   live and exited `external_containers`, `port_conflicts` (with `holder_pid`,
   `holder_cmd`, `holder_scope`), `compose_hazards`, and Git worktrees. Then
   operate directly with isolated `docker compose -p <project>` / untracked
   override files. **Do not create `oberth.yaml` just to wrap Compose, and do
   not read `references/` unless you actually author a manifest.**
2. **External or sibling port conflict**: Never kill `external_host`,
   `sibling_worktree`, or container holders (`pid <= 0`), and never edit
   tracked Compose files. Recover using an isolated Compose project (`-p`) and
   an untracked override on an alternate host port (or `port: auto` in a
   manifest).
3. **Native background server without `oberth.yaml`**: Plain `&` or `nohup`
   processes are often reaped when an agent shell exits. Launch detached via
   `oberth start -d --name <name> [--port <port>] -- <cmd> [args...]`, then
   verify with `oberth_inspect` or `oberth status --json --brief`.
4. **Repo with `oberth.yaml`**: Loop `oberth_inspect` → `oberth_logs`
   (`mode="first_error"`) on failure → `oberth_up` / `oberth_restart` /
   `oberth_down` → `oberth_inspect(detail="delta")`.
5. **Pure code/test task** (no runtime work): Skip `oberth` until you need live
   runtime facts.

## MCP vs CLI

| Need | Prefer | Notes |
| --- | --- | --- |
| Observe worktrees, containers, port conflicts, diagnosis | `oberth_inspect` (`scope="worktree"` or `"worktrees"`, `detail="compact"|"delta"|"full"`) | Accepts absolute paths or unique basename / branch / `wt_*` identity; `since_revision` skips unchanged payloads |
| Read bounded logs | `oberth_logs` (`mode="first_error"` or `"tail"`) | Reads managed runs and observed worktree Compose containers; CLI: `oberth logs <svc> --once --json --run current --first-error` |
| Start a bound revision | Check `oberth blueprint show --json` and inspect first. Use `oberth_up` with `blueprint=true` or `oberth up --blueprint --wait --json` | Supply referenced variables in the caller environment. Never put secret values in arguments. Check `services[].blueprint.status` separately from readiness. For `different` or `unknown`, inspect the binding before acting. Without a service row, check `blueprint_runs[]` by `run_id`. Never infer readiness from a binding. Plain `restart` uses the manifest. |
| Start / restart / stop manifest services | `oberth_up`, `oberth_restart`, `oberth_down` | CLI equivalents: `oberth up --wait --json`, `oberth restart`, `oberth down` |
| Ad-hoc detached server, single-run restart, explicit port takeover | CLI: `oberth start -d`, `oberth restart --run <id\|name>`, `oberth up --replace` | Only use `--replace` on a stale process owned by this project after inspecting `port_holder` |
| Setup, state branches, doctor, hooks, feedback | CLI: `init`, `state`, `doctor`, `hooks`, `runtime inspect --json`, `feedback` | Never run `oberth hooks` or edit agent settings without user confirmation |

## Hard Boundaries

- **Observation honesty**: Read `observation` before trusting `ports: []`.
  `observation.state` of `blind`, `bind_denied`, or `partial` means this process
  cannot see listeners—never treat it as "nothing is running", do not retry the
  identical sandboxed call, and do not start a runtime service inside a sandbox.
  Use `oberth runtime service run --detach` from a normal terminal or
  `oberth doctor --only listener_observation`.
- **Ownership & safety**: `machine:` and `workspace:` entries are read-only
  dependencies (`up`/`down`/`restart` never touch other checkouts). To stop a
  deleted checkout, use `oberth down --identity <wt_…>`. Never delete a user's
  database, volume, data directory, or checkout.
- **Manifest integrity**: Humans own existing `oberth.yaml` files; `oberth hook
  pre-tool` requires human diff confirmation before modifying or deleting one.
  Never edit a manifest to hide a failure.
- **Engine feedback**: Only file `oberth feedback report` when `oberth` itself
  stalls or misreports facts—never include paths, logs, commands, or secrets.

## References (load only when needed)

- Troubleshooting `oberth` `exit_reason` codes, `observation_*` sandbox errors,
  or deleted-worktree cleanup (not needed for normal `oberth start -d` or
  Compose workflows):
  [references/operations.md](references/operations.md)
- Writing or editing `oberth.yaml` (`prepare:`, `sources:`, `env_file:`,
  `${worktree}`, `${state.<name>.<field>}`, `machine:`, `workspace:`):
  [references/manifest.md](references/manifest.md)
- Cross-worktree coordination: [references/cross-worktree.md](references/cross-worktree.md)
- Built-in Attention notes & hooks: [references/attention.md](references/attention.md)
- Engine bug reports: [references/feedback.md](references/feedback.md)
