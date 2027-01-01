# oberth 接口参考

[English](cli.md) | 中文

这是一份查询手册，维护命令、JSON、RPC 与配置字段的精确行为。第一次使用先读[快速开始](quickstart.zh.md)；不必从头顺读本页。运行中的帮助以 `oberth <command> --help` 查询，自动生成的 schema 来自 Go 类型。

工作树（worktree）是一份独立项目目录；配置文件（manifest）是 `oberth.yaml`；服务（service）是声明的命令；运行（run）是一次具体启动；Runtime Service 是拥有运行注册和存储的本机后台。进程、监听和健康是不同状态，未知不能写成不存在。

先用[文档导航](index.zh.md)选择任务；下面给出所有命令共同遵守的规则、层表，以及每一层命令各自的页面。内置 Attention 提示与编程助手 hooks 见 [Attention 与 hooks](attention.zh.md)。

## 参考页

| 页面 | 内容 |
|---|---|
| [运行事实](cli/facts.zh.md) | `status`、`logs`、`events`、`worktrees`、`stats` |
| [运行操作](cli/operations.zh.md) | `up`、`restart`、`down`、`state`、`start`、`kill` |
| [声明与清单](cli/declaration.zh.md) | `init`、`blueprint`、清单边界与引用 |
| [MCP](mcp.zh.md) | 内置 stdio MCP：五工具、资源、工作树解析、客户端配置 |
| [Attention 与 hooks](attention.zh.md) | 内置确定性 Attention 提示、焦点降噪、`oberth hooks` 与原生助手 hooks |
| [基础设施](cli/infrastructure.zh.md) | `doctor`、`runtime service`、`config`、`version`、`completion`、`feedback`、协议 4、首屏 |
| [agent 读取的 JSON 字段](cli/json.zh.md) | `status`、`up`、`restart` 的判断字段，包括工作树绑定与运行版本的比较 |

## 共通规则

- 命令在当前目录（或显式的路径 / 项目名）上工作。没有清单时，可用 `oberth up --blueprint` 启动已绑定的版本。需要清单时运行 `oberth init`：需要清单的命令以 `not_found` 返回，并在 hint 里给出这一步。
- 默认输出给人读；普通 `--json` 时 stdout 恰好只有一个 JSON 值（终端上缩进，管道输出紧凑）。显式流式命令每行一个值，错误写 stderr。
- 跟随日志和其他流式命令使用 NDJSON：每行一个 JSON 值。
- 退出码：0 成功，1 运行失败，2 参数或选项错误，130 被 Ctrl-C 中断。
- JSON 错误形状为 {"error":{"code":"...","message":"...","hint":"..."}}。
  稳定的 code 包括 invalid_params、not_found、invalid_config、ambiguous、
  permission_denied、runtime_service_busy、observation_empty、observation_unrecognized、
  observation_incomplete、observation_blind、observation_bind_denied 和 internal。
  每个 code 属于三类之一：拒绝表示请求本身不对、原样重发不会成功；条件表示当时
  环境未就绪、重试可能成功；故障表示引擎自身有问题。就绪超时不在其中：
  `up --wait` 把它报成该服务的状态，所以它作为运行时事实传递，而不是传输层错误。
  观察类 code 都不是“没有监听”：
  - observation_empty：采集命令以 0 退出但没有任何输出；由自证探针判定是真空表还是失明。
  - observation_unrecognized：有输出但没有可识别的表头，属于格式问题。
  - observation_incomplete：部分输出行无法解码。可读行照常发布，坏行对应的端口保持未知，
    `observation.state` 为 partial；命令整体失败时仍按失败处理。
  - observation_blind：探针能绑定本地端口，但同一采集器看不到自己的监听。
  - observation_bind_denied：探针连本地端口都不能绑定，从这里启动的服务也无法监听。
  hint 指向离开沙箱重试、升级 option-berth 或运行
  `oberth doctor --only listener_observation` 检查当前进程。
- 每个平台按一条有序的采集链读监听表：macOS 是 `netstat` → `lsof`，Linux 是 `ss` → `netstat`，
  Windows 只有 `netstat -ano`。链首是主采集器，`observation.source` 不写它；只有主采集器读不出、
  由后面的采集器答话时才写那一级的名字。换下一级的条件只有“这一趟没有留下可用行”：工具没装、
  以 0 退出却没打印表，或它自己的诊断信息把这一趟判废且没有任何可读行。已经读到行的那一趟即使
  失败也就此定论——可读行连同判定一起发布，不会被别的工具的表顶掉；打印了表却解不出来属于解码
  问题，同样不换。所有采集器都失败时，保留主采集器的 code 和 hint，其余采集器的原因并入同一句
  `detail`。
- macOS 27 起，由非 Apple 签名父进程（Go、Homebrew Python 等）启动的子进程执行 `netstat`
  会以 0 退出却拿不到 TCP 表。这种“一行都没有”仍按 observation_empty 处理，由自证探针判定；
  探针能看到自己的监听时，本轮由 `lsof` 答话并照常报 observable。`doctor` 的 detail 与
  `runtime service status` 的 `observation` 描述的是同一轮观察。
- 有名字的 source 比主采集器窄，它的 `detail` 句子写出该采集器声明了哪些限制：非 root 的 `lsof`
  看不到其他用户的 socket，root 进程持有的端口可能不在表里，而且它只把双栈通配 socket 报成 `::`，
  不补另一个地址族；Linux `netstat` 同样只把双栈通配 socket 报在一个地址族下。表里出现的行仍是
  事实，但缺失不是：消费者先读 `observation.source`，再判断端口是否空闲。窄表里缺失的端口
  `machine[].listening_known` 为 false，`port: auto` 逐个用绑定实测而不是信任缺失，
  人读的 `status` 打印 `listening unknown`。
- `runtime_service.observe_sources`（默认 1）决定一轮扫描最多读这条链的几级。默认仍是单采集器，
  由 `observation.source` 写明答话的那一级；大于 1 的 N 会被裁到本平台采集链的长度（macOS 和
  Linux 为 2，Windows 为 1），并发布 `observation.sources`——按链顺序列出参与合并的采集器，
  此时 `observation.source` 为空。只有一级的链无论 N 多大都仍是单源读，两个字段都不出现。
  读到行的采集器贡献这些行，并在每一行的 `ports[].source` 上写自己的名字；跑干净却什么都没
  看到的只贡献名字；硬失败什么都不贡献，所以失败的一级永远不能把没读到的端口变成“没有监听”。
  行上的采集器决定了这一行能怎么被信任：各级覆盖的 socket 不同，表级的 `observation.sources`
  本身说不出某一行出自哪张表。合并表一律是窄表：表里的行是事实，缺失的端口是未知而不是空闲，
  `machine[].listening_known` 与有名字的 source 同一规则，`detail` 写明这轮由哪些采集器合并而来。
- `runtime_service.observe_primary_failures`（默认 3）与
  `runtime_service.observe_primary_cooldown`（默认 60s）决定 Runtime Service 为一个永远用不了的
  主采集器付费多久。连续失败这么多次后，主采集器在一个冷却期内不再运行，每轮扫描都由备选
  采集器答话；冷却结束时只做一次真实读取，这次探测成功即关闭熔断，失败则重新开始计时；
  被调用方撤回的探测什么都没学到，也不会关闭熔断。
  跳过主采集器不改变任何事实：`observation.source` 或 `observation.sources` 仍写明谁答的话，
  `observation.degraded_since` 不动，表里的缺失依旧未知，和有名字的 source 同一规则。它的
  `detail` 会多出一句话，说明主采集器本轮没有运行、已连续失败几次、何时重试，读者据此能区分
  “这轮跳过了”与“它恢复了所以答话”。只有一级的采集链永远不会被跳过——没有别的采集器可读；
  `observe_primary_failures: 0` 关闭熔断，于是每轮扫描照旧为主采集器付费。熔断是进程内状态：
  它不写进数据库，也不写进 `oberth.yaml`，重启后的 Runtime Service 会重新尝试主采集器。
- `observation.degraded_since` 与 `observation.recovered_at` 是由 Runtime Service 维护的
  RFC 3339 时间。前者是已发布的观察不再由主采集器整表读出的起始时刻；后者是这样的降级之后
  重新开始健康运行的时刻，并一直保留到下一次降级。`checked_at` 只是最近一次检查的时刻，不是
  降级的起点。直读（`--no-runtime-service`）没有历史，这两个字段都为空。
- --no-runtime-service 让事实读取在本地采集，不连接或启动 Runtime Service；记录及起停 run 的操作仍需要宿主。历史记录只在离线时从同一数据库只读读取；活跃拥有者持有数据库时，直接读取返回 `runtime_service_busy`，不能假装历史为空。在线读取应去掉该参数，通过拥有者宿主查询。
- 不接受任何不被读取的协议字段。协议 schema 由 runtime service 的 Go 类型生成，因此在那里声明的字段是
  每个客户端都可以依赖的承诺；一个没有任何 handler 处理的字段比缺一个更糟，因为调用会成功，
  调用方无法知道它被忽略了。因此方法参数可能携带的每个字段都由本仓库自己的代码读取，
  否则 `internal/runtimesvc/rpc` 让构建失败。撤回一个已发布字段属于协议变更；有意删除的名字记录在
  该包里，使它们不会悄悄回来。

<a id="命令面"></a>

## 按任务查命令

CLI 按**调用者想做的事**分层，不按内部模块分：观察运行事实、管理服务与清单、接入编程助手与
Attention，以及维护本机安装环境。根帮助按这四层分组，新的产品能力只能落在已有层里，不能把一个
动作塞进另一个命令的选项中。

| 层 | 公开命令 | 边界 |
|---|---|---|
| 观察（Observe） | `status` · `logs` · `events` · `worktrees` · `stats` | 当前项目的声明、实况与变化；本机见过的 checkout 身份与本地助手效用账本 |
| 操作（Operate） | `init` · `blueprint` · `up` · `restart` · `down` · `state` · `start` · `kill` | 起草/采纳清单、按清单起停、管理多 worktree 状态分支，或明确点名低层进程入口 |
| 助手（Agents） | `mcp` · `hooks` | 内置 stdio MCP 服务器与编程助手 hooks、MCP 配置、内置 skill 接入 |
| 系统（System） | `doctor` · `runtime` · `config` · `feedback` · `version` · `completion` | 自检、后台采集器、引擎配置文件、可选改进报告、构建版本与补全 |

`oberth --help` 末尾另有一节 **For agents**，先指引支持 MCP 的编程助手接入
`oberth mcp`（固定五工具、增量读取与共享去重告警），再列出未启用 MCP 时的三条 CLI `--json`
回退读法（`status --json --brief`、`up --wait --json`、`logs <service> --once --json --run current
--first-error`）。它不新增命令，也不改变上面这张层表；`mcp`、`status`、`up`、`logs` 各自的
`--help` 里写着同一套分工理由。

<a id="核心闭环"></a>
