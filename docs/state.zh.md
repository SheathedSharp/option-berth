# Worktree 状态分支

[English](state.md) | 中文

多个 Git worktree 共享同一台开发机，但运行 `git worktree add` 时有状态中间件（PostgreSQL、Redis、本地对象存储、配置文件）并不会自动隔离。当多个 coding agent 对同一套主中间件执行 schema 变更、清理缓存或修改配置时，彼此会互相覆盖甚至破坏主库。

`oberth` 将中间件隔离建模为**协同工作树状态单元（Coordinated Worktree State Unit）**，直接融入单一事实链（`worktree → manifest → state_branch → service → run → runtime facts`）。

## 横向架构

状态分支由五条正交横向能力组合而成，而不是为每个中间件各自堆叠孤立脚本：

1. **协同工作树状态单元**：清单顶层 `state:` 把同一 worktree 下强耦合的多个状态资源（如 Postgres + Redis + 本地数据目录）编成一组，按资源独立声明隔离模式（`branch`、`ephemeral`、`shared`、`readonly`）。
2. **可组合隔离原语**：
   - **存储写时复制（CoW）**：macOS APFS `clonefile`（`cp -cR`）、Linux Btrfs/XFS `reflink`（`cp -a --reflink=always`）或跨平台回退，并始终如实汇报 `storage_strategy`（`apfs_clonefile`、`linux_reflink`、`regular_copy`、`logical_db`、`shared_reference`、`external`），绝不把整拷贝伪装成 CoW。
   - **最小配置增量叠加**：为每个 worktree 生成最小覆盖配置（`include` / `include_if_exists` 主配置 + 仅差异项），绝不改写主中间件配置文件。
   - **绑定隔离**：确定性无冲突本地端口与独立目录，展开为 `${state.<name>.<field>}` 与 `BERTH_STATE_<NAME>_<FIELD>`。
   - **主库安全守卫**：拒绝直接拷贝含活跃 `postmaster.pid` 的热 `PGDATA`；每个分支目录写入 `.oberth-branch-owner.json` 归属标记，销毁与回收严格拒绝删除 `$BERTH_HOME/branches/` 之外或缺少归属标记的任何目录。
3. **面向 Agent 的版本化生命周期**：`fork`（从主库或兄弟 worktree/检查点分叉）、`checkpoint`、`rewind`（回滚至指定检查点或初始 `base`）、`diff`、`suspend` / `wake`、只读 `promote` 导出、`destroy` 与 `prune`。
4. **宿主机资源治理**：跨 worktree 共享不可变黄金基线池（`$BERTH_HOME/state-bases/`）、按资源可选增量预算（`max_delta_bytes`，`0` 表示不设上限）、空闲子实例自动挂起（`idle_suspend`），以及 Runtime Service 后台自动回收已删 worktree 的孤儿分支（`state_branch.auto_prune_gone`）。
5. **开放 5 原语 Provider 协议**：内置驱动（`fs`、`redis`、`postgres`）与任意外部插件（`driver: command` 配合 `provider.exec`，或 `PATH` 上的 `oberth-state-<driver>`）共用同一套 JSON stdin/stdout 协议（`snapshot`、`fork`、`status`、`rewind`、`destroy`，以及可选的 `diff`、`suspend`、`wake`、`promote`）。

## 在 oberth.yaml 中声明 state

在 `oberth.yaml` 中与 `services:` 并列声明 `state:`：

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

执行 `oberth up`（或经 MCP 调用 `oberth_up`）时，`oberth` 会在拉起服务前自动创建或唤醒当前 worktree 的状态单元，将 `${state.<name>.<field>}` 展开到 `prepare:`、`cmd:` 与 `env:`，同时向服务环境注入 `BERTH_STATE_<NAME>_<FIELD>`。不具备 `groups.state.branches` 能力的旧 Runtime Service 会直接拒绝，不会静默跳过隔离直接连向主库。

## 内置驱动

| 驱动 | `compute: shared` | `compute: dedicated` | 说明 |
|---|---|---|---|
| `fs` | — | —（`compute: none`） | CoW 目录克隆 + 可选配置增量叠加（`kv`、`dotenv`、`redis`、`postgres`、`json`），适合 SQLite、RocksDB、本地对象存储与数据夹 |
| `redis` | 在主实例 URL 上分配确定性逻辑库编号（`1..15`）；销毁时仅对分支库执行 `FLUSHDB`（绝不碰 DB 0 或 `FLUSHALL`） | 安全 RDB 快照 → 黄金基线池 → CoW 数据目录 + 最小 `redis.override.conf` + 独立子 `redis-server` | 直接使用标准库 RESP2 协议执行 `BGSAVE` / `LASTSAVE` / `FLUSHDB` |
| `postgres` | 逻辑模板库分支（`CREATE DATABASE "<base>_<wt>" TEMPLATE "<tpl>"`）；销毁时仅删除该分支库 | 拒绝热 `PGDATA`（`postmaster.pid`）直接拷贝；经 `snapshot_dir`、`snapshot_cmd` 或 `pg_basebackup` → 黄金基线池 → CoW `PGDATA` + 经 `postgresql.auto.conf` 挂载最小 `oberth.override.conf` + 独立 `pg_ctl` | 绝不改写主 `postgresql.conf` 或主库数据 |
| `command` | 由 Provider 决定 | 由 Provider 决定 | 调用外部可执行程序实现开放 5 原语 JSON 协议 |

## 日常命令与生命周期

- `oberth state status [--json]`：查看当前 worktree 各状态资源的实时状态、`storage_strategy`、绑定地址、检查点、增量字节与预算状态。
- `oberth state fork [--from <worktree|wt_id:checkpoint>] [--only <names>] [--refresh-base] [--force] [--json]`：从主库或直接从兄弟 worktree 的分支/检查点创建状态分支。
- `oberth state checkpoint [label] [--json]`：在执行危险迁移或配置实验前，对整个 worktree 状态单元打协同 CoW 检查点。
- `oberth state rewind [checkpoint|base] [--json]`：毫秒级将数据与配置增量回滚到指定检查点或初始 `base`。
- `oberth state diff [resource] [--json]`：对比当前分支相对分叉基线的最小配置变更与文件差异。
- `oberth state suspend` / `oberth state wake`：挂起独立子中间件进程释放内存，同时保留磁盘上的 CoW 数据与配置增量。`oberth down` 默认挂起独立子实例；传 `oberth down --destroy-state` 可一并销毁。
- `oberth state promote [resource] [--json]`：只读导出当前分支的最小配置与文件差异供人审核，绝不直接改动主库。
- `oberth state destroy [--worktree <path> | --identity <wt_...>] [--json]`：停止子实例并删除该 worktree 自有的状态分支目录。
- `oberth state prune [--dry-run] [--json]`：回收 Git worktree 目录已不存在（`exists: false`）的孤儿状态分支，以及不再被任何活跃分支引用的黄金基线快照。

`compute: shared` 下的 PostgreSQL 或 Redis 分支使用逻辑库。如果状态单元包含这样的分支，oberth 会在改动任何资源前拒绝创建检查点，也会拒绝恢复指定或最近的检查点，包括旧版本保存的标签。新建分支需要检查点时，选用 `compute: dedicated`。

单独执行 `oberth state rewind base` 会重建 PostgreSQL 分支逻辑库或清空 Redis 分支逻辑库。外部驱动单独恢复时由驱动处理。这两类操作都无法跨资源撤销，因此只要回滚还涉及其他资源，oberth 就会在修改数据前拒绝整个请求。

先运行 `oberth state prune --dry-run` 预览回收范围。如果其他工作树仍引用已删除工作树的状态作为回滚基线，手动和自动回收都会保留这份状态。父目录不可访问或状态记录与归属标记不符时，回收会停止。如果分支从另一个工作树的物理数据分叉，缺少来源记录，或来源资源、检查点与基线路径不符时，预览和回收都会停止。恢复访问权限，或对照来源数据核对两个工作树的 `unit.json`，然后重新预览。核实引用前请保留相关目录。

驱动必须返回 `{"destroyed":true}` 确认删除。驱动报错或未确认删除时，oberth 会保留该分支的记录以便重试。已经删除的资源不会自动恢复。

### 工作树目录被替换时怎么办

`wt_` 标识对应路径。首次创建状态单元时，oberth 还会记录目录的文件系统标识和创建时间。普通的文件编辑不会改变目录身份。在原路径重新创建目录可能得到相同的路径标识，但新目录不能接管旧分支。使用 `--force` 或 `--identity` 也不能跳过核对。

如果原目录被移走，请先将它移回原处，再管理分支。升级旧分支前请备份数据。如果旧标记缺少目录身份，或文件系统无法提供所需信息，oberth 会拒绝接管已有分支。当前不支持自动迁移。请保留数据与标记以供核查，不要从其他工作树复制标记。

如果清理期间工作树重新出现，oberth 会在删除后续资源前停止。已开始的驱动调用仍有可能完成。

### 恢复中断的回滚

回滚前先停止应用写入。对于文件分支和独立的 PostgreSQL、Redis 实例，oberth 会先准备全部数据和配置副本，再切换路径。请预留能同时容纳新旧两份数据的空间。复制、切换或重启失败时，oberth 会尝试恢复旧文件，并重新启动原先运行的实例。切换期间应用可能读到中间状态。

如果 oberth 提示上次回滚未完成，请在对应工作树执行 `oberth state rewind`。本次命令只处理上次操作。切换未完成时恢复旧版本，新版本已提交时只收尾清理。命令会返回非零退出码，表示没有执行新的回滚。先用 `oberth state status --json` 查看状态并核对数据，再决定是否重新回滚。

如果记录进程身份前启动流程就已中断，或副本、归属标记不一致，自动恢复会停止。请保留报错所指的目录及 `unit.json` 以供核查。不要删除备份或仅凭 PID 停止进程。

### 无法确认独立实例时怎么办

对于独立的 PostgreSQL 和 Redis 分支，oberth 会核对进程的实际启动时间与启动时保存的记录。PostgreSQL 还要核对 `postmaster.pid`。如果 PID 仍在使用，但启动时间不符，或旧版本只保存了 PID，oberth 会保留分支并报错。`pg_ctl stop` 失败也会中止清理。

运行 `oberth state status --json`，用分支的数据目录和端口核对正在运行的服务。PID 可能已被其他进程复用，确认原实例的身份后才能手动停止它。原实例退出后再重试。要用 `state fork --force` 或 `--from` 替换正在运行的分支，请先执行 `oberth state suspend`。

## 自动回收与宿主机治理

在 `~/.option-berth/config.yaml` 中可配置：

```yaml
state_branch:
  auto_prune_gone: true
  idle_suspend: 30m
  gc_interval: 5m
```

资源的 `budget.idle_suspend` 优先于主机设置。将主机值设为 `0`，就只会自动挂起单独设置了预算的资源。修改资源预算后，重新运行 `oberth state fork`。

预算到期后，Runtime Service 会在下一轮检查独立 PostgreSQL 和 Redis 分支的活跃依赖服务和现有连接。即使连接池中的连接暂时空闲，也会重新计时。PostgreSQL 需要能从 PATH 找到 `psql`，并能读取 `pg_stat_activity` 和数据目录设置。Redis 需要允许 `INFO`。检查失败时，Runtime Service 保留进程并记录原因。检查只能反映当时的使用情况，外部客户端仍可能在最后一次检查与停机之间接入。

`oberth worktrees` 会在读取时同步连接每个工作树的活跃/孤儿状态分支数（`state_branches`）与增量字节（`state_delta_bytes`）。

## 开放外部 Provider 协议

任意中间件（MySQL、MongoDB、ClickHouse、MinIO、Neon、Dolt、ZFS、Docker Compose 卷或团队内部脚本）都可通过 `driver: command` 配合 `provider.exec`，或将名为 `oberth-state-<driver>` 的可执行文件放到 `PATH` 直接接入。

`oberth` 按 `<exec> [args...] <primitive>` 调用插件，通过 `stdin` 传入 JSON 请求，从 `stdout` 读取单个 JSON 响应（非零退出时透传 `stderr`）：

- 核心 5 原语：`snapshot`、`fork`、`status`、`rewind`、`destroy`
- 可选扩展原语：`capabilities`、`diff`、`suspend`、`wake`、`promote`

插件在 `record.bindings` 中返回的任意键（例如 `url`、`port`、`dir`、`broker_url`、`bucket`）都会立即可用于 `${state.<name>.<key>}` 与 `BERTH_STATE_<NAME>_<KEY>` 展开。
