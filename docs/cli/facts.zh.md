# 运行事实

[English](facts.md) | 中文

回答「现在什么是真的」：声明、运行、监听、健康与退出历史。本页的命令都只读，不启动也不停止服务；agent 据此判断的字段另见 [agent 读取的 JSON 字段](json.zh.md)。

## oberth status [path] [--json] [--no-mark] [--only services] [--brief]

`oberth status --json --brief` 是常用的机器读取：`--json` 配合 `--brief` 去掉清单副本、git、
草稿与变更账本，只保留代理要分支的运行时事实。

读取一个 worktree 的完整现状：清单声明的服务、运行记录、监听实况、最近退出原因和 git
摘要。path 省略时使用当前目录。命令只在自己的状态文件里留下「上次看」标记，
第二次运行会在 changed 中列出事实变化；--no-mark 只读不移动标记。

`--only api,worker` 只保留这些服务及其 `depends_on` 传递闭包。`ports[]`、`exits[]` 与 `changed`
里的服务/端口变化一起收窄，而 `machine:`、`runs`（清单未声明的运行）与 git 摘要保持不变。名称
必须已声明：未知名称返回 `not_found` 并列出可选服务，空名称报参数错误。过滤发生在完整快照与
「上次看」标记写入之后，不会污染下次比较基线；代码比较也只对所选服务执行。

`--brief` 只保留运行时事实：服务与依赖的状态、运行中服务的 `pid` 与 `run_id`、声明/实际端口、健康结果、当前退出原因和
下一步、代码变更（`code_changed_since_start`、`code_changed_files`、`code_hint`）、可执行文件
事实（`executable_path`、`executable_modified_at`、`executable_changed_since_start`），以及
监听端口与 `observation`。它不输出 `git`、`drafts`、`changed` 或每个服务一份的清单字段；需要这些时用完整 `status`。

每服务的事实只在确实存在时出现：观察到健康结论时才有 `health`，已知监听者时才有
`port_actual`，运行有可读的启动快照时才有 `code_changed_since_start`。缺席表示未知或不适用
（已停止的服务没有 `health` 与 `port_actual`），绝不是否定结果；先读 `running` 再看这些键。

服务自己的运行没有持有它的端口时就会发布 `port_holder`（完整与 `--brief` 均包含）。对运行中
服务，它指 `port_actual` 被其他运行或未托管进程占用；对未运行服务，它指声明端口上仍在监听的
进程（崩溃、停止、未观察结束或尚未启动时均适用），防止把 `stopped`/`ended` 误读为「端口空闲」。
其字段与失败记录一致（`port`、`pid`、`command`、`kind`，托管时另有 `group`/`name`/`run_id`）；
缺席表示快照未见到其他占用者，不代表 option-berth 启动了它。

服务的 `last_exit.reason` 区分普通崩溃（`crashed`）、固定端口被占用（`port_occupied`）与命令
启动前失败（`start_failed`）。

已记录运行的进程在无 runtime service 观察期间消失（宿主停止或运行在宿主崩溃后存活）时，终结
原因为 `ended_unobserved`。结束已知但退出码未知，因此 `code` 为 `-1` 且不应视作进程状态；`at`
为宿主记录该结束的时间（无宿主时为空）。该结束代表最新代际，避免更早崩溃重新浮出；runtime
service 下次启动时会将其持久化并清理 mirror 条目。

`port_occupied` 时，`last_exit.port_hint` 是这次运行被告知要绑定的端口，
`last_exit.port_holder` 描述读取时仍占着该端口的进程：`port`、`pid`、`command`、`kind`，
托管运行时另有 `group`、`name`、`run_id`，可读时另有 `cwd` 和 `bind_address`。
`kind` 取 `oberth_run`（option-berth 启动的运行，可能是另一个 worktree）、
`previous_run`（同一服务更早的一代）、`worktree_listener`（归属于某个 worktree、但没有托管运行）
或 `unknown`（没有 worktree 归属）。它只查失败服务自己的那个端口，不是整机端口表；
占用者已经释放或当前观察不到时字段缺省，缺省表示“读取时没看到”，不是“端口空闲”。

人读输出以标题行开头，依次显示工作树名、分支、根路径与健康结论（`healthy`、`drifted`、
`broken` 或 `idle`）以及单格状态符号（`●`、`▲`、`✗`、`○`）。固定宽度的英文列标签（`link`、
`help`、`services`、`depends on`、`listeners`、`resources`、`code`、`failed`、`diagnosis`、
`next`、`drafts`、`last look`）按终端显示宽度对齐。

仅完整人读视图在标题行下方展示两行摘要：`link` 绘制 `Worktree ──●──▶ Runtime (...) ──●──▶ Agent (...)`
（展示 runtime 扫描状态与 agent hook 交付数，离线时附 `oberth runtime service run -d`，未接线
时附 `oberth hooks install --agent detected --global`）；`help` 汇总运行/声明服务数、失败数、
根因数、未解决/已解决提示数与 hook 交付数。`--brief`、`--json` 与 `oberth runtime inspect`
不执行这层桥接读取。

每个声明服务占一行，依次给出状态符号（`●` 正常、`▲` 启动中/陈旧/端口被占、`✗` 失败、`○` 空闲）、
状态词（`NO_COLOR` 下仍清晰可辨）、声明端口（或 `no port` / `auto port unassigned`）与运行事实。
端口被其他进程占用时直接行内写出（`port 8088 held by java -jar app.jar (pid 1234) · ownership unknown`）；
监听表受限时带 `port check limited (lsof)`，避免将缺失误读为空闲。

`listeners` 行汇总未被声明服务行认领的监听：有端口的临时运行（`8082 (run finance-web)`）、
无端口运行及 PID（`worker (run, no port, pid 1234)`，便于直接 `kill`）与无归属监听
（`9090 (unowned: node, pid 1234)`）。`resources` 行报告 `N declared running`。

`failed` 区只展示每个失败服务仍是当前 `last_exit` 的最近一次退出（旧记录留在 `exits[]`，正常
退出和停止即使带非零信号也不入失败区）。端口冲突直接内联写出占用者详情，且仅当真实存在日志
文件时才给出 `oberth logs <service> --once` 下一步（同 JSON 的 `exits[].hint`）。

`worktree.services[]` 携带 `health_status`（`status`、`code`、`reason`、`observed_at`）。运行中
服务声明了 `health:` 且首次探测未出结论时为 `{status: unknown, reason: pending}` 且无
`observed_at`；已停止服务无结论。`health` 为规范声明形式（HTTP 路径、`tcp:<port>` 或
`command:<cmd>`），`prepare_inputs` 为声明文件列表（未声明为空数组）。

启动进行中时，`worktree.services[].starting` 提供瞬时阶段事实（`phase` 为
`waiting_dependency`、`prepare` 或 `spawning`，以及 `started_at`、`ready_timeout`、`elapsed_ms`、
`waiting_on`、`last_prepare_ms`）。它不持久化、不算 `running`，在 run 注册或宿主重启后消失，
并复制到 `--brief --json`。人读显示为
`starting · <phase> · for <elapsed> · budget <ready_timeout> · waiting on <dependencies…>`
（不足 1 秒显示 `for <1s`，`waiting_on` 为空时省略末段）。

运行中的服务带 `stats`（`cpu_percent`、`memory_rss_bytes`、`thread_count`、`uptime`、`state`、
`connections`）。有监听的服务取监听行的样本；无端口的 worker 取它运行根进程的样本，所以
worker 不再因为不占端口而看不到资源。没有样本时字段缺省，表示**未知**，不是 0。
`worktree.running_services` 是正在运行的声明服务数，不统计清单没有声明的运行；那些运行和
进程持有的监听读 `worktree.ad_hoc_runs` 与 `worktree.unowned_ports`。`worktree.resources` 是
声明服务样本的 worktree 汇总（`cpu_percent`、`memory_rss_bytes`、`services` 为贡献样本的
服务数）。汇总只在至少一个服务有样本时出现，并明确 `services` 与 `running_services` 的差异；
没有样本时缺省，不会用 0 冒充测量结果。
运行中的服务同时带 `manifest_hash` 与 `runtime_spec_hash`；两者不一致时
`manifest_runtime_mismatch` 为 `true`，表示当前进程来自旧清单，应运行
`oberth restart --only <service>`。hash 只覆盖命令、cwd、端口、health 与依赖等可执行声明，
不含环境变量内容，也不含 `sources:`。

运行中的服务若在启动时采集了代码身份，`status` 会按 `sources:` 重算内容指纹并发布
`code_changed_since_start`：`false` 表示已核对未变，`true` 时在快照上限内给出
`code_changed_files` 与 `code_hint`（`oberth restart --only <service>`）。`code_head` 为启动
时的 commit（不在 Git 中时缺省）。这些字段缺省表示**未知**（旧版本运行、快照已删或源码不可
读），绝不是“没变”。已持有 group 行的客户端通过 `groups.code` 读取同一比较，遵循相同规则。

由本引擎启动的运行还带有 `executable_path`（解析后的程序路径）、`executable_modified_at`（当前
修改时间）与 `executable_changed_since_start`（重建新于启动时间时为 `true`）。这是源码检查的
编译产物对应项（解释器脚本仍由 `sources:` 覆盖）；缺省表示**未知**（旧运行、路径无法解析或
文件已删），绝不是“没变”。

监听表不可信时（例如 agent 沙箱拒绝系统内省），`status` 仍然返回清单、服务、运行记录、
日志路径和最近退出；顶层带 `observation`（`state`、`code`、`source`、`sources`、`detail`、`hint`、
`checked_at`、`degraded_since`、`recovered_at`）。
完全失明时 `ports` 为空、`port_actual` 为 null；部分行不可读时 `ports` 只含可读行，
未读到的端口不在其中，`observation.state` 为 partial。`up --wait` 在所选服务需要监听或健康观察、且观察不是 observable 时
立即返回观察类错误并保留刚启动的运行，不会等满超时再把它停掉；`logs <service>` 对托管服务
仍使用运行登记的日志路径，不依赖监听表。需要自启 runtime service 的写命令会先请求已安装的用户级
服务单元；没有单元时才跑自证探针，失明时
拒绝从当前进程创建 runtime service，提示在普通终端运行 `oberth runtime service run --detach`。

系统观察繁忙时，已知运行和 worker 状态可以独立发布。上一批监听信息过期时，`observation.state` 为 `partial`，code 为 `observation_incomplete`，source 为 `runtime_registry`；缺失端口和 `machine` 可用性仍为未知，不是空闲或已停止。无端口且无健康检查的 worker 可以仅凭精确运行身份就绪。其他就绪判断及强制控制路径不会把这种回退当作新鲜监听观察。

JSON 顶层固定包含：

~~~json
{
  "scope": {"kind": "worktree", "name": "demo", "root": "/work/demo"},
  "worktree": {"name": "demo", "identity": "wt_0123456789ab", "services": []},
  "ports": [],
  "git": {"snapshot": {}},
  "drafts": [],
  "exits": [],
  "changed": {"at": "..."}
}
~~~

完整文档的 `git.files` 最多 100 条；`files_total` 是截断前的总数，`files_truncated` 为 true
时表示列表只是一个前缀。完整文件列表或逐行补丁请直接使用原生 `git status` 或 `git diff`。

`--brief --json` 是独立的精简文档：

~~~json
{
  "scope": {"kind": "worktree", "name": "demo", "root": "/work/demo"},
  "worktree": {"name": "demo", "identity": "wt_0123456789ab", "branch": "main",
    "running_services": 1,
    "resources": {"cpu_percent": 1.2, "memory_rss_bytes": 104857600, "services": 1},
    "services": [
      {"name": "api", "running": true, "pid": 64530, "run_id": "api-run-1",
       "port": 3000, "port_actual": 3001,
       "health": {"status": "ok", "code": 200},
       "code_changed_since_start": true, "code_changed_files": 2,
       "code_hint": "oberth restart --only api",
       "executable_path": "/work/demo/bin/api",
       "executable_modified_at": "2026-10-31T10:00:30Z",
       "executable_changed_since_start": false,
       "stats": {"cpu_percent": 1.2, "memory_rss_bytes": 104857600}},
      {"name": "worker", "running": false, "exit_reason": "crashed", "exit_code": 1,
       "hint": "oberth logs worker --once"},
      {"name": "cache", "running": false,
       "starting": {"phase": "waiting_dependency", "started_at": "2026-10-31T10:00:00Z",
                    "elapsed_ms": 130000, "ready_timeout": "3m0s",
                    "waiting_on": ["db"], "last_prepare_ms": null}}
    ],
    "ad_hoc_runs": [
      {"name": "finance-web", "run_id": "run-7", "group": "demo", "pid": 64530,
       "cmd": "yarn dev", "cwd": "/work/demo/web",
       "started_at": "2026-10-31T09:00:00Z", "ports": [8082]}
    ],
    "unowned_ports": [
      {"port": 9090, "pid": 55120, "command": "python3 -m http.server 9090"}
    ]},
  "ports": [3000, 3001],
  "machine": [{"name": "redis", "port": 6379, "listening": true, "listening_known": true}],
  "exits": [{"run_id": "...", "name": "worker", "reason": "crashed", "code": 1,
             "exited_at": "2026-10-31T09:00:00Z", "hint": "oberth logs worker --once"}]
}
~~~

`worktree.manifest_missing` 只在没有 `oberth.yaml` 声明这个 worktree 时出现且为 `true`，于是空的
`services` 表示「没有可读的清单」而不是「没有声明服务」。完整文档用 `config_path` 为 null 说同一件事；
brief 丢掉了路径，没有这个标志，brief 读者就分不清一个等待 `oberth init` 的 checkout 和一个已经配置
好、只是空闲的 checkout。清单存在时该键不出现。

`worktree.ad_hoc_runs` 列出所有未被运行中声明服务认领的监听，以及本工作树启动的所有无端口
活跃运行。身份以 `run_id` 而非名字为准：`oberth start` 临时运行、仍沿用服务名的旧代际、声明
服务持有的额外端口以及无端口运行都会列出，携带 `name`、`run_id`、`group`、`pid`、可选的
`cmd`/`cwd`/`started_at` 与排序后的 `ports`（无端口时为空数组）。

`worktree.unowned_ports` 包含剩余没有 option-berth 运行归属的监听（`port`，可读时含 `pid` 与
`command`）。声明服务的 `port_actual`、`ad_hoc_runs` 与 `unowned_ports` 共同覆盖扁平的 `ports`
列表。被未托管进程占用的声明端口会同时出现在 `port_holder`（对该服务的含义）与
`unowned_ports`（谁在占着它）中；已托管运行不会重复出现在 `unowned_ports`。

`worktree.identity` 就是清单里 `${worktree}` 展开成的值。它由 checkout 的规范化根路径
派生，所以同一个 checkout 每次读取都相同；人或 agent 要用 `psql` 连这个 worktree 的库时，
直接读这个字段拼库名，不必自己算哈希。

`changed` 在首次运行时缺省。`ports` 是供脚本核对的原始监听数组，不是整机端口雷达。`runs`
列出本工作树拥有的全部活跃运行（无论是否声明或有无端口，在 `--brief` 中投影为 `ad_hoc_runs`）：
`null` 表示无法读取，空数组表示零活跃运行。

`exits` 为最近 5 次已结束运行的新到旧历史（当前失败以 `worktree.services[].last_exit` 为准）。
已退出运行的 `exits[].ports` 为空数组，失败端口见 `port_hint` 与 `port_holder`，存在日志文件
时带确定性 `hint`。运行中的声明服务同时提供 `pid`、`run_id`、`started_at` 与 `log_path`。

存在故障或漂移时，完整文档与 `--brief` 会新增与 Runtime World 同结构的 `diagnosis` 对象
（`healthy`、`summary`、`root_causes[]`、`drifts[]`、`loops[]`、`next_actions[]`），并随
`--only` 收窄范围。即使当前目录尚无 `oberth.yaml`，`status --json` 也会直接返回实时观测而非报
`not_found`（仅在 `--only` 指定了未声明服务名时拒绝）。当当前工作树（或其主仓库）在根目录或浅层
子目录存在 Docker Compose 文件时，完整 `status --json` 与 `--brief` 还会附加只读的
`external_containers[]`（涵盖当前 worktree 或 `sibling_worktree` 运行中与已退出的容器）、
`port_conflicts[]`（声明端口被 `external_host`、`sibling_worktree` 或外部容器占用的碰撞详情）与
`compose_hazards[]`（如固定 `container_name` 或 linked worktree 固定宿主机端口冲突），绝不接管或
篡改外部容器。

### `--watch`（`-w`）与 `--interval <duration>`

`oberth status --watch`（`-w`）以 `--interval <duration>`（默认 `1s`，最小 `250ms`）运行实时刷新的人读看板，
底层复用同一套 `status` 读取并固定传入 `mark=false`，因此盯盘不会移动 `seen-cli.json`。顶部栏显示工作树、
分支、健康结论、本地时间和快捷键提示（`q quit · r refresh`）。其下是跨越 `WORKTREE`、`OBERTH`、`AGENT`
三站的信鸽通信轨道及单行状态载荷：链路活跃或观测到状态变化后的 `4s` 内信鸽呈飞行态，平静时栖息在横杆上，
一旦出现根因、当前失败或 critical 未解决提示则切入 `alert` 告警态。随后依次展示 `help` 摘要条（存在 hook
会话时附加会话数）、对齐的服务行（最多显示 10 行，声明了 `machine:` 时附带 `depends on`）、当前根因、
当前失败、未解决提示，以及 `recent` 区域——从容量为 5 的会话事件环中按最新优先展示最多 4 条状态变迁。

在交互式 TTY 上，`--watch` 会切入备用屏幕并隐藏光标，退出时一并恢复；按 `q`、`Esc` 或 `Ctrl-C` 正常退出，
按 `r` 立即刷新。当标准输出不是终端（例如管道）时，按间隔逐帧输出纯文本，不启用备用屏幕和原始键盘模式，
直到收到中断信号为止。将 `--watch` 与 `--json` 联用、未带 `--watch` 单独传入 `--interval`，或将
`--interval` 设到低于 `250ms` 都会报参数错误（退出码 `2`）。

## oberth runtime inspect [path] [--json]

把 `status` 读取的同一批事实（声明、运行、监听、健康与代码身份）收敛成一份 Runtime World 文档
（`oberth.runtime.world/v1`）。`seq` 为收敛序号，`observed_at` 为时钟时间，`revision` 为不含
时钟的确定性 SHA-256 前缀，事实不变时修订号保持不变。有 runtime service 时经由宿主读取，否则
本地直读。`coverage`（`observable`、`partial` 或 `blind`）避免失明轮次被误报为空闲，`health`
汇总整棵工作树状态（`healthy`、`starting`、`drifted`、`degraded`、`broken`、`idle` 或 `blind`）。

`services[]` 的每一行带 `state`（`ready`、`starting`、`degraded`、`crashed`、`crash_loop`、
`port_conflict`、`blocked_by_dep`、`stopped`、`unobserved`）、`blocked_by`、`drifts` 与
`first_error`。漂移种类包括 `code_stale`、`binary_stale`、`manifest_stale`、`port_occupied`、
`unowned_listener`、`health_failing`、`ready_timeout`、`service_crashed`、`start_failed`、
`repeated_crash`、`dependency_blocked`、`state_branch_broken` 与 `state_branch_budget`。

`diagnosis` 把这些观察变成原因：

- `healthy` 与 `summary` 用一句话回答「到底有没有问题」。
- `root_causes[]` 用 `id`、`service`、`kind` 和 `severity` 点名每个原因，并带上 `summary`、受影响的 `impacted` 服务、`evidence`、`first_error` 行与可执行 `command`，以及分层影响面元数据（`optional`、`dependents`、`isolated_leaf`、`focus_relation`）。存在级联下游、处于当前焦点或提供端口的故障保持 `critical`（`health: broken`）；无下游依赖的孤立无端口或 `optional: true` 叶子服务崩溃则降级为 `warning`（`health: degraded`），并排在主链路或焦点故障之后。
- 每个被端口占用阻断的服务都会独立列为根因（绑定失败为 `port_occupied`，未运行但端口仍在应答为 `unowned_listener`）。同一服务旧代际仍建议 `oberth restart --only <service>`；占用者是兄弟工作树或容器监听（`pid <= 0`）时保持 `safety: human_decision`，但不再建议 `oberth kill`，改为提示使用 `port: auto` 或隔离端口；仅无归属的外部宿主机进程保留 `command: oberth kill <port> && oberth up --only <service> --wait`。
- 当清单声明了 `state:` 资源（或磁盘存在该工作树的状态分支单元）时，`state_branches[]` 会携带只读状态分支观测事实（`state`、`driver`、`mode`、`compute`、`port`、`pid`、`budget_status`、`detail`）。当活跃或异常服务依赖的状态分支处于损坏或意外停止时，它会被归约为根因（`service: "state:<name>"`、`kind: state_branch_broken`），受拖累的下游服务折叠进 `impacted`；安静空闲工作树上的 `suspended` / `stopped` 分支不报故障，`budget_status: exceeded` 则作为非致命 `state_branch_budget` 告警漂移呈现。
- `impacted` 包含仍在工作的直接和间接依赖服务。只有 `blocked_by` 表示依赖故障能解释服务异常。无法核实清单或分支元数据时，被引用的分支显示为 `state: unknown`。更改运行中的服务前，请先执行 `oberth state status --json`。
- `drifts[]` 与 `loops[]` 列出异常（`crash_loop` 统计 10 分钟窗口，`restart_thrash` 统计 5 分钟窗口）。
- `next_actions[]` 按 `priority`、`safety`（`read_only`、`local_restart` 或 `human_decision`）、`service`、`summary` 和 `command` 给下一步排序。

~~~json
{
  "schema": "oberth.runtime.world/v1",
  "seq": 42,
  "observed_at": "2026-10-31T10:00:00Z",
  "revision": "9f2c1a7d4b0e112233445566",
  "worktree": {"identity": "wt_0123456789ab", "group": "demo", "root": "/work/demo",
               "branch": "main", "config_path": "/work/demo/oberth.yaml",
               "manifest_present": true},
  "coverage": "observable",
  "health": "broken",
  "services": [
    {"name": "api", "state": "ready", "ready": true, "running": true},
    {"name": "worker", "state": "crash_loop", "ready": false, "running": false,
     "drifts": [{"kind": "repeated_crash", "severity": "critical",
                 "summary": "worker crashed 3 times in 10m",
                 "command": "oberth logs worker --once"}],
     "first_error": "Traceback (most recent call last): ..."}
  ],
  "machine": [{"name": "redis", "port": 6379, "listening": true, "listening_known": true}],
  "diagnosis": {
    "healthy": false,
    "summary": "worker crashed 3 times in 10m",
    "root_causes": [
      {"id": "rc_9a0b1c2d3e4f5a6b", "service": "worker", "kind": "repeated_crash",
       "severity": "critical", "summary": "worker crashed 3 times in 10m",
       "evidence": ["exit status 1 at 10:00:12"],
       "first_error": "Traceback (most recent call last): ...",
       "command": "oberth logs worker --once"}
    ],
    "drifts": [{"kind": "repeated_crash", "severity": "critical",
                "summary": "worker crashed 3 times in 10m",
                "command": "oberth logs worker --once"}],
    "loops": [{"kind": "crash_loop", "service": "worker", "count": 3,
               "window_sec": 600, "summary": "3 crashes in 10m"}],
    "next_actions": [
      {"priority": 1, "safety": "read_only", "service": "worker",
       "summary": "inspect worker logs before restarting",
       "command": "oberth logs worker --once"}
    ]
  }
}
~~~

`oberth status` 与 `status --brief` 以新增字段的形式带上同一份 `diagnosis`，一次读取既拿到逐服务事实，
也拿到收敛后的原因。runtime service 通过 `runtime.world` 能力下的 `runtime.world.read` 用 RPC 返回同一份文档
（自协议 `3.1.0` 引入，当前协议 `4.1.0`）；版本规则见[基础设施参考](infrastructure.zh.md#runtime-service-协议切换)。

## oberth logs <service|port> [--once] [--lines N] [--follow] [--ip address] [--json] [--run current|<id>] [--first-error]

按清单服务名或端口查看日志。清单未声明但有运行记录的名称（如 `oberth start -d --name X`，见
`ad_hoc_runs`）同样可解析，同名时声明服务优先。有端口的服务读进程日志，无端口 worker 读其
服务日志文件。

默认打印当前运行最近几行并持续跟随，`--once` 读一次退出。只要记录了当前代际起点偏移（在线或
离线均有效），读取就限定在本次运行内，避免跨代际追加混淆；未记录起点时读全文件并标
`run_start_unknown: true`。`--ip` 用于消除多地址绑定歧义。`--json --once` 输出一个文档：

~~~json
{"source":"/path/to/service.log","lines":["..."],"truncated":false,"service":"api","run_id":"...","pid":1234,"status":"running"}
~~~

颜色关闭时（`--no-color`、`NO_COLOR`、`color: false` 或非终端 stdout），打印的 `lines` 与
`first_error.text` 会剥离服务自带的 SGR 颜色码，日志文件保留原始字节；开启颜色时按原样打印，
非 SGR 转义序列永不改写。

`--run current --first-error` 的文档：

~~~json
{"source":"/path/to/service.log","lines":[],"truncated":false,"service":"api",
 "run_id":"...","log_offset":1234,"first_error":{"line":42,"text":"ERROR could not connect"}}
~~~

服务日志文件跨多次运行追加。`--run` 只读取单次运行的分段（从 `log_offset` 到下一次运行起点，
或最近一次已结束运行的文件末尾），防止后续运行的错误混入本次输出。`--run current` 优先选
活跃运行、无活跃时选最近一次已结束运行，其他值必须是 `status --json` 里的精确 `run_id`。
跟随已结束运行会打印其分段后立即退出。`--run` 只接受服务名且不能与 `--ip` 同用。

由于分段偏移记录在磁盘（活跃运行在 mirror，已结束运行在退出行），服务日志文件不依赖 runtime
service 即可读取（仅监听输出需要宿主，不可达时报 `runtime_service_unavailable`）。无偏移的
旧记录返回 `not_found` 并提示重启一次服务。

在进程启动前即失败的运行按原因处理：`dependency_not_ready`、`dependency_timeout` 与
`port_occupied` 无日志分段，返回带原因码且指向 `oberth status --json` 的 `not_found`；
`start_failed` 读取失败 `prepare` 的输出，无输出时返回同样的 `not_found`（无文件偏移时并提示
`oberth logs <service> --once`）。文件轮转导致记录分段丢失时，回退到文件开头并标
`run_start_unknown: true`。

`--first-error` 与 `--run` 一起使用：按固定词表（不区分大小写的 error、exception、fatal、
panic、traceback）定位该次运行的第一条匹配行，返回行号和原文。它是位置，不是根因判断；
没有匹配时 JSON 带 `no_first_error: true`。`--first-error` 隐含 `--once`。

`--run` 的 JSON 文档在原有字段上增加 `log_offset`、可选的 `run_start_unknown`，以及
`first_error`（`line`、`text`）或 `no_first_error`。行号从该次运行的起点算起；回退到文件
开头时，行号也按回退后的内容算，`run_start_unknown` 是读这份行号的前提。

跟随模式使用 NDJSON，每行带有 `source`、`line` 以及可用的服务和运行元数据；一次性读取还会在
服务已退出时给出 `exit_code` 和 `reason`。找不到端口返回 not_found；多个绑定未指定 --ip 返回
ambiguous。

## oberth events [--json] [--once] [--worktree PATH_OR_ID]… [--repository REPO_ID]… [--workspace NAME]

以 NDJSON 订阅本机 runtime service 状态变化（每行一个 JSON 对象，`--json` 仅作脚本兼容，不改
格式）。首行为 `{"type":"state.snapshot",...}`，后续每行为 `{"type":"state.changed",...}`。

并行联调时按任务明确的关系订阅：`--worktree PATH_OR_ID` 包含同仓库其他 worktree，
`--repository REPO_ID` 可重复叠加，`--workspace NAME` 加入临时联调作用域（首次实时订阅
workspace 须同时提供 worktree 或 repository，`--once` 只读快照不登记成员）。RPC 的
`state.subscribe` 传 `filter: {worktrees, repositories, workspace}` 且设 `events: true`，单次
快照用 `state.snapshot`。

快照与变更仅含运行事实摘要（不含命令、cwd、日志或环境变量），详情请回到对应 worktree 执行
`oberth status --json`。客户端保存 `seq` 并在重连时传 `after_seq` 补发增量，窗口过期或成员
变化（`changed: ["workspace_changed"]`）时回退完整快照。`oberth events` 自动携带最后 `seq`
重连；旧 runtime service 需先执行 `oberth runtime service restart` 以提供 `state.scope` 能力。

## oberth worktrees [--all] [--gone] [--no-tui] [--json]

只读列出本机 runtime service 见过的 `${worktree}` 身份、派生它的 checkout 根路径、最近一次发布的
组名和该路径现在是否还存在。它是身份账本，不是运行事实：行在 checkout 删除或移动后保留，
`exists` 在每次读取时按文件系统重新判断，所以同一路径重新出现时身份也重新存在；
`last_seen` 只是最近一次写入账本（runtime service 启动或组名变化）的时间，不是每次扫描的心跳。

`--gone` 只保留 checkout 已不存在的身份，供人或 agent 找到按旧身份留下的数据库和数据目录
（`app_${worktree}`、`.data/${worktree}`）。删除动作仍由人执行：命令不删除账本行、数据库、
数据目录或正在运行的进程；要停止仍在跑的服务用 `oberth down --identity <wt_…>`。

有 runtime service 应答时，每行在读取时连接实时组事实，附带 `running_services`、
`declared_services`、`status`（`running`、`partial` 或 `stopped`）、`branch` 与当前监听 `ports`
（无端口时缺省）。对存在或仍有运行中服务的工作树，若本地已有落盘的 Attention 提示，还会附带
`health` 与 `open_alerts`。当该工作树在 `$BERTH_HOME/branches/` 下持有状态分支时，行内还在
读取时连接 `state_branches` 与 `state_delta_bytes`（已删工作树的孤儿分支可用 `oberth state prune`
回收）。这些字段都不写回身份账本；没有 runtime service 应答（或尚未落盘
提示）时对应字段缺省而非填 `0`，缺省始终表示**未观察**。

状态分支清单读取或校验失败时，即使列表为空，`--json`、MCP `oberth_inspect(scope="worktrees")`
和 `oberth://worktrees` 也会返回顶层字段 `state_inventory_error`。CLI 保留已知身份，省略分支数量和大小，
默认显示目录已删除的工作树。清理前请核对 `unit.json` 记录及其引用的快照。修复后重新读取，
扫描成功时提示会消失。

在交互终端中，`oberth worktrees` 默认打开只读交互式 TUI，提供 `Active` / `All` / `Gone` 分页视图（默认落在
`Active`，自动折叠无残留的已删历史目录以免淹没活跃工作树，但仍会置顶展示仍持有运行进程或状态分支的已删目录）、
实时 `/` 过滤、底部详情检视区以及按 `Enter` 钻取服务/告警/状态分支详情（全程只读且不移动 status 锚点）。传入
`--no-tui`（或管道输出）时退回按终端宽度自适应对齐与路径中部截断的静态表格；`--all`（`-a`）在静态输出中包含无残留已删目录或在
TUI 中默认打开 `All` 标签页；`--gone` 聚焦已删目录。当已删目录仍有运行进程、孤儿状态分支或存在未关闭告警时，底部会给出可直接执行的
`oberth down --identity`、`oberth state prune` 或 `oberth status` 下一步命令。

~~~json
{"worktrees":[
  {"identity":"wt_0123456789ab","root":"/work/demo","group":"demo","branch":"main","exists":true,"last_seen":"2026-10-30T09:00:00Z","status":"running","running_services":2,"declared_services":2,"ports":[3000,5432],"health":"healthy","open_alerts":0},
  {"identity":"wt_abcdef012345","root":"/work/old","group":"demo@old","exists":false,"last_seen":"2026-10-28T18:00:00Z"}
]}
~~~

没有 runtime service 或还没有账本时返回空列表，不会为了读这份事实启动 runtime service 或新建数据库。
runtime service 是账本的唯一写者：它在扫描到清单时记录身份，重启后按已记录的根路径补齐；
`status` 等读命令和 `down` 都不写账本。

## oberth stats [--explain] [--json] [--reset [--yes]]

展示自安装以来本机实际记录的编码助手协助次数，以及基于真实证据的节省 token、步数与时间估算。
实测计数与模型估算严格分开呈现：

- **实测事实**只来自本机真实发生的 MCP 工具调用（`oberth_inspect`、`oberth_logs`、`oberth_up`、
  `oberth_restart`、`oberth_down`）、实际递送的 agent hooks（`post-tool` 与 `stop`）以及 CLI
  `--json` 调用，以无天数上限、无工作树上限的开放式追加日志写入 `BERTH_HOME/impact/events.ndjson`。
  人工交互式 CLI 操作单独记在 `human_ops` 下，不虚增 `agent_assists`。
- **节省估算**按真实采集的证据规模计算（过滤掉的载荷字节数、编排的服务数、折叠的根因与下游服务数、
  随路推送告警数），并辅以透明基准权重。`--explain` 打印基准表与证据缩放规则；可在 `config.yaml`
  的 `impact:` 下覆盖任意 action 名称的权重，或设置 `usd_per_million_tokens` 计算可选参考费用。
- 工作树路径在落盘前单向哈希（不记录原始路径、命令或密钥）。可通过 `impact.enabled: false` 或
  `BERTH_NO_IMPACT=1` 关闭记录，或用 `oberth stats --reset`（非交互场景加 `--yes`）清空账本。
