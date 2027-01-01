# Worktree state branching

English | [中文](state.zh.md)

Parallel Git worktrees share one local machine, but stateful middleware (PostgreSQL, Redis, local object stores, configuration files) does not isolate itself when you run `git worktree add`. When two coding agents modify schemas, flush caches, or edit middleware config against a single shared instance, they overwrite each other's state.

`oberth` models middleware isolation as a **coordinated worktree state unit** inside the same single truth chain (`worktree → manifest → state_branch → service → run → runtime facts`).

## Horizontal architecture

State branching is built from five orthogonal layers rather than per-middleware shell scripts:

1. **Coordinated Worktree State Unit**: a manifest's `state:` list groups coupled resources (for example Postgres + Redis + local fixtures) under one `${worktree}` identity, choosing per-resource isolation mode (`branch`, `ephemeral`, `shared`, `readonly`).
2. **Composable Isolation Primitives**:
   - **Storage CoW**: macOS APFS `clonefile` (`cp -cR`), Linux Btrfs/XFS `reflink` (`cp -a --reflink=always`), or portable fallback — always reporting the real `storage_strategy` (`apfs_clonefile`, `linux_reflink`, `regular_copy`, `logical_db`, `shared_reference`, `external`).
   - **Minimal Config Delta Overlay**: generates a per-worktree override config (`include` / `include_if_exists` master config + minimal delta keys) without modifying master config files.
   - **Binding Isolation**: deterministic conflict-free loopback ports and isolated directories exported as `${state.<name>.<field>}` and `BERTH_STATE_<NAME>_<FIELD>`.
   - **Master Safety Guards**: refuses raw filesystem cloning of live hot `PGDATA` containing `postmaster.pid`, stamps every branch directory with `.oberth-branch-owner.json`, and refuses to delete any directory outside `$BERTH_HOME/branches/` or without that marker.
3. **Versioned Agent Lifecycle**: `fork` (from master or a sibling worktree/checkpoint), `checkpoint`, `rewind` (`<label>` or `base`), `diff`, `suspend` / `wake`, strictly read-only `promote` export, `destroy`, and `prune`.
4. **Host Resource Governance**: shared immutable golden base pool (`$BERTH_HOME/state-bases/`), optional per-resource delta budgets (`max_delta_bytes`, `0` = unlimited), idle child-engine auto-suspend (`idle_suspend`), and automatic gone-worktree pruning in Runtime Service (`state_branch.auto_prune_gone`).
5. **Open 5-Primitive Provider Protocol**: built-in drivers (`fs`, `redis`, `postgres`) and any external executable (`driver: command` with `provider.exec`, or `oberth-state-<driver>` on `PATH`) share the same JSON stdin/stdout protocol (`snapshot`, `fork`, `status`, `rewind`, `destroy`, plus optional `diff`, `suspend`, `wake`, `promote`).

## Declaring state in oberth.yaml

Add a top-level `state:` list alongside `services:`:

```yaml
name: shop
state:
  - name: db
    driver: postgres
    mode: branch
    compute: dedicated
    source:
      url: postgres://localhost:5432/shop
      snapshot_dir: ../shared/pg-golden-snapshot
      config_file: ../shared/postgresql.conf
    config_delta:
      max_connections: "40"
      log_statement: all
    budget:
      max_delta_bytes: 536870912
      idle_suspend: 30m
  - name: cache
    driver: redis
    mode: branch
    compute: dedicated
    source:
      url: redis://127.0.0.1:6379/0
      snapshot_dir: ../shared/redis-golden
      config_file: ../shared/redis.conf
    config_delta:
      maxmemory: 64mb
  - name: blobs
    driver: fs
    mode: branch
    source:
      data_dir: ../shared/fixtures
services:
  - name: api
    cmd: ./bin/api --port ${port}
    port: auto
    env:
      DATABASE_URL: ${state.db.url}
      REDIS_URL: ${state.cache.url}
      BLOBS_DIR: ${state.blobs.dir}
```

When you run `oberth up` (or `oberth_up` over MCP), `oberth` automatically forks or wakes the worktree's state unit before spawning services, expands `${state.<name>.<field>}` in `prepare:`, `cmd:` and `env:`, and injects `BERTH_STATE_<NAME>_<FIELD>` into each service's environment. Older Runtime Services without `groups.state.branches` refuse rather than starting services unbranched.

## Built-in drivers

| Driver | `compute: shared` | `compute: dedicated` | Notes |
|---|---|---|---|
| `fs` | — | — (`compute: none`) | CoW directory + optional config overlay (`kv`, `dotenv`, `redis`, `postgres`, `json`); fits SQLite, RocksDB, local S3/MinIO, fixtures |
| `redis` | Deterministic logical DB index (`1..15`) on master URL; scoped `FLUSHDB` on destroy (never DB 0 / `FLUSHALL`) | Safe RDB snapshot → golden base pool → CoW data dir + minimal `redis.override.conf` + isolated child `redis-server` | Uses stdlib RESP2 directly for `BGSAVE` / `LASTSAVE` / `FLUSHDB` |
| `postgres` | Logical branch DB (`CREATE DATABASE "<base>_<wt>" TEMPLATE "<tpl>"`); drops only the branch DB on destroy | Refuses live hot `PGDATA` (`postmaster.pid`); uses `snapshot_dir`, `snapshot_cmd`, or `pg_basebackup` → golden base pool → CoW `PGDATA` + minimal `oberth.override.conf` via `postgresql.auto.conf` + isolated `pg_ctl` | Master `postgresql.conf` and master data are never modified |
| `command` | Provider-defined | Provider-defined | Calls external executable speaking the 5-primitive JSON protocol |

## Daily commands and lifecycle

- `oberth state status [--json]`: inspect every declared resource's live state, `storage_strategy`, bindings, checkpoints, delta bytes and budget status.
- `oberth state fork [--from <worktree|wt_id:checkpoint>] [--only <names>] [--refresh-base] [--force] [--json]`: explicitly fork from master or directly from a sibling worktree's branch/checkpoint.
- `oberth state checkpoint [label] [--json]`: take a coordinated CoW snapshot across all branched resources before a risky migration or config change.
- `oberth state rewind [checkpoint|base] [--json]`: roll data and config delta back to a checkpoint or the initial `base`.
- `oberth state diff [resource] [--json]`: inspect minimal config overrides and file changes relative to the fork baseline.
- `oberth state suspend` / `oberth state wake`: pause dedicated child middleware engines to free RAM while keeping CoW disk data intact. `oberth down` suspends dedicated child engines by default; pass `oberth down --destroy-state` to tear them down.
- `oberth state promote [resource] [--json]`: read-only export of minimal config/data diffs for human review. Never mutates master.
- `oberth state destroy [--worktree <path> | --identity <wt_...>] [--json]`: stop child engines and remove this worktree's owned branch workspace.
- `oberth state prune [--dry-run] [--json]`: reclaim orphaned branches whose Git worktree directory no longer exists (`exists: false`) plus unreferenced golden base snapshots.

A PostgreSQL or Redis branch with `compute: shared` uses a logical database. If the unit includes one, oberth rejects checkpoint creation and rewind to a named or latest checkpoint before changing any resource. This includes labels saved by older versions. Use `compute: dedicated` for new branches that need checkpoints.

`oberth state rewind base` resets a single logical database by recreating the PostgreSQL branch database or clearing the Redis branch database. An external provider handles its own single-resource rewind. Neither operation supports undo across resources. If a rewind includes one of these resources alongside another, oberth rejects the whole request before it changes any data.

Run `oberth state prune --dry-run` to preview cleanup. Both manual and automatic cleanup keep a deleted checkout's state while another worktree references it as a rewind target. If the parent directory is unavailable or the state records disagree with their ownership markers, cleanup stops. For a physical fork from another worktree, preview and cleanup also stop if the source unit is missing or its resource or checkpoint disagrees with the recorded base path. Restore access or check both units’ `unit.json` records against the source data, then preview again. Keep the directories intact until you can verify the reference.

A provider must confirm removal with `{"destroyed":true}`. If it returns an error or does not confirm removal, oberth keeps that branch record for a retry. Resources already removed stay removed.

### When a checkout directory is replaced

The `wt_` token identifies a path. When you first fork a state unit, oberth also records the directory's filesystem ID and creation time. Ordinary file edits keep that identity. Recreating the directory at the same path can keep the token but does not transfer control of the original branch. Neither `--force` nor `--identity` overrides this check.

If you moved the original directory, put it back before managing its state. Keep a backup before upgrading older branches. If the marker lacks a directory identity, or the filesystem cannot supply it, oberth refuses to take over the existing branch. There is no automatic migration. Preserve the data and the marker for inspection. Do not copy a marker from another checkout.

If a checkout reappears during cleanup, oberth stops before removing further resources. A provider call already in progress may still complete.

### Recover an interrupted rewind

Stop application writes before rewinding. For filesystem branches and dedicated PostgreSQL and Redis instances, oberth prepares all data and configuration copies before switching paths. Keep enough space for both versions. If copying, switching or restarting fails, oberth tries to restore the old files and restart the previously running instances. Applications can observe intermediate changes during the switch.

If oberth reports an unfinished rewind, run `oberth state rewind` in that worktree. This invocation only handles the interrupted operation. It restores the previous version if the switch was incomplete, or finishes cleanup if the new version was already committed. The command returns a nonzero exit code to indicate that it did not apply a new rewind. Check `oberth state status --json` and the data before requesting another rewind.

If a launch stopped before oberth recorded the process identity, or if the copies or ownership markers disagree, automatic recovery stops. Preserve the reported directory and `unit.json` for inspection. Do not delete backups or stop a process based solely on its PID.

### When a dedicated instance cannot be verified

For dedicated PostgreSQL and Redis branches, oberth compares the live process start time with the one saved at launch. PostgreSQL also requires a matching `postmaster.pid`. If a live PID lacks a matching start time, including after an upgrade from a version that recorded only the PID, oberth keeps the branch and reports the error. A failed `pg_ctl stop` also stops cleanup.

Run `oberth state status --json` and check the branch data directory and port against the running server. Stop the original instance only after you identify it independently. A PID may now belong to another process. Retry the operation once the original instance has exited. Before replacing a running branch with `state fork --force` or `--from`, run `oberth state suspend`.

## Automatic cleanup and host governance

In `~/.option-berth/config.yaml`:

```yaml
state_branch:
  auto_prune_gone: true
  idle_suspend: 30m
  gc_interval: 5m
```

A resource's `budget.idle_suspend` takes precedence over the host setting. Set the host value to `0` to suspend only resources that opt in. Run `oberth state fork` again after changing a resource budget.

At the next check after the budget expires, Runtime Service looks for active dependent services and open sessions on dedicated PostgreSQL and Redis branches. Even an idle pooled connection restarts the timer. PostgreSQL needs `psql` on PATH and access to `pg_stat_activity` and the data directory setting. Redis needs `INFO`. If a check fails, the engine stays up and Runtime Service logs the reason. These checks sample current use. They cannot prevent an external client from connecting between the final check and shutdown.

`oberth worktrees` joins active and orphaned state branch counts (`state_branches`, `state_delta_bytes`) onto each worktree row at read time.

## Open external provider protocol

Any middleware (MySQL, MongoDB, ClickHouse, MinIO, Neon, Dolt, ZFS, Docker Compose volumes, or an internal team tool) can plug in either via `driver: command` with `provider.exec` or by placing an executable named `oberth-state-<driver>` on `PATH`.

`oberth` invokes `<exec> [args...] <primitive>` with a JSON request on `stdin` and reads one JSON response on `stdout` (`stderr` is surfaced on non-zero exit):

- Core primitives: `snapshot`, `fork`, `status`, `rewind`, `destroy`
- Optional primitives: `capabilities`, `diff`, `suspend`, `wake`, `promote`

Any key returned in `record.bindings` (for example `url`, `port`, `dir`, `broker_url`, `bucket`) becomes immediately expandable as `${state.<name>.<key>}` and `BERTH_STATE_<NAME>_<KEY>`.
