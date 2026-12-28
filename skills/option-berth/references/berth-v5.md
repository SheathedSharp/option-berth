# option-berth v5 Reference

## MCP Primitives

- **`berth_sense(worktree?, all?, since_revision?)`**
  - Compiles zero-config topology from Compose (`docker-compose.yml` / `compose.yml` + sibling `*.override.y*ml`), `package.json`, `Procfile`, `go.mod`, and optional `oberth.yaml`.
  - Returns `nodes[]` (live state, `ports`, `udp_ports`, `raw_addrs`, `urls`, inlined `first_error`), `port_conflicts[]`, `state_units[]`, `coverage`, and `diagnosis.root_causes`.
  - Observation `coverage` states: `observable`, `partial`, `blind`, `bind_denied`. When not `observable`, empty ports are unknown — verify with `oberth doctor --only listener_observation`.
- **`berth_apply(action, worktree?, only?, borrow_deps?, parent?, ephemeral?, checkpoint?, build?, force?, wait?, name?, cmd?, port?)`**
  - Actions: `up`, `fork`, `restart`, `checkpoint`, `reset`, `down`.
  - Virtualizes Compose outside the repo (`$BERTH_HOME/berths/<id>/compose.berth.yml`): strips `container_name`, isolates named volumes & networks, auto-remaps colliding TCP/UDP ports (`remapped_ports`) and overlapping IPAM subnets (`remapped_subnets`), honors untracked `docker-compose.override.yml` / `compose.override.yml`, and CoW-shields Git-tracked SQLite files.
  - Idempotent `up` preserves this berth's live ports and does not cascade remaps.
  - Detached native command: `action="up", name="api", cmd="...", port=3000`.
- **`berth_verify(worktree?, urls?, http_path?, check_git_clean?, check_siblings?)`**
  - Probes loopback HTTP/TCP targets, scans failed nodes, checks tracked Git cleanliness (`git_dirty_tracked`), and verifies sibling berths (`sibling_alerts`).

## v5 CLI Quick Map

- `oberth sense [--all] [--json]` (alias: `oberth status`)
- `oberth up [--only a,b] [--borrow-deps] [--parent PATH] [--name N --cmd CMD --port P] [--build] [--wait] [--json]`
- `oberth fork | restart | checkpoint [NAME] | reset [NAME] | down [--force]`
- `oberth verify [--url URL] [--http-path /] [--check-git-clean] [--check-siblings] [--json]`
- `oberth logs <service> [-n 80]`
- `oberth worktrees [--json]`
- `oberth kernel status|run|stop|path|log`
- `oberth doctor --only listener_observation`

## Optional `oberth.yaml` Overlay

Only needed for custom non-Compose native stacks. Supports `${port}`, `${url}`, `${<name>.port}`, `${<name>.url}`, `${worktree}`, `${state.<name>.<field>}`.
