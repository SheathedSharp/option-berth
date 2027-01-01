# 运行操作

[English](operations.md) | 中文

让服务开始运行或停止。下面每条命令都是完整契约，包括它拒绝做什么，以及会留下什么继续运行。

## oberth up [project] [--blueprint] [--only name,...] [--no-deps] [--wait|--ready] [--wait-timeout duration] [--allow-outside-home] [--replace] [--json]

`--blueprint` 启动当前工作树[绑定的版本](declaration.zh.md#oberth-blueprint)，不能同时指定项目名。没有绑定时直接报错。普通 `up` 和 `restart` 仍按清单执行。

按 `oberth.yaml` 的 `depends_on` 顺序启动服务。`--only` 点名服务时，默认连同它们传递的
`depends_on` 闭包一起启动（例如 `--only web`、`web → api → db` 会依次启动 db、api、web）；
显式点名的服务保持点名身份，被依赖带上的服务会标出由哪个点名服务带上。`--no-deps` 只启动点名
服务本身，不展开依赖闭包；没有 `--only` 时不改变行为。

人类可读输出中，被带上的行附加 dim 说明（如 `started (dependency of web)`、`skipped · required by web`），
汇总非空时另起一行 `included dependencies: api, db`。`--json` 中它们仍是普通 `services[]` 条目，
带 `included_by`（排序后的点名根服务），汇总带 `included`（排序）。能力协商：`--only` 需要
runtime service 宣告 `include_dependencies`；旧宿主直接报错并提示重启 runtime service 或传
`--no-deps`，普通 `up` 与 `--no-deps` 不受影响。

服务声明了 `prepare:` 时，先在同一 cwd 执行前置命令，成功后才启动长驻 `cmd:`；前置输出写入该
服务日志，失败时服务不启动。配置了 `env_file:` 时，prepare 与长驻命令都会先读入文件变量
（见[共享环境文件](declaration.zh.md#共享环境文件)）。`prepare_inputs:` 声明前置命令读取的输入
文件（相对服务 cwd，如 `[package.json, package-lock.json]`）；上次 prepare 成功且输入未变时，
本次 `up` 直接跳过 prepare。指纹仅在成功后记入 `$BERTH_HOME/prepare`，输入缺失或不可读一律
重跑，删除缓存只会让下次启动变慢。

`sources:` 声明用于判断“进程是否在跑当前代码”的路径（相对服务 cwd，缺省为该目录）；启动时记录
内容指纹与当前 HEAD，`status` 重算后发布 `code_changed_since_start`。Git 检出只计已跟踪与
未被忽略的未跟踪文件，`node_modules`、`target`、`dist` 等制品目录即使显式写入也会排除（非 Git
目录按固定忽略表过滤）。`sources:` 路径本身不得经过符号链接（请声明链接目标），目录内深层链接
按链接本身记录不跟随。共享默认仓库根的多个服务会一起报告变化，需区分时各自声明 `sources:`；
显式写 `sources: []` 可为热重载服务关闭检查。

带端口的依赖等待监听，无端口 worker 等待其运行记录变为活跃；已在运行的服务跳过，每个服务独立
记录日志与运行档案。监听者不是 option-berth 启动的进程时同样跳过，并在原因与 `hint` 中标出要
释放的端口；不加 `--replace` 时 option-berth 绝不接管未托管进程。

`--replace` 是显式接管开关，仅作用于本次选中的服务：启动前停掉占用其声明固定端口的进程
（例如遗留开发服务器或上次崩溃构建）。普通 `up` 绝不向非自启进程发信号。

作用范围仅限选中的服务：`--only` 闭包带入的依赖仍保持安全跳过，`machine:` 依赖从不由 `up`
启停，已在 option-berth 下运行的服务保留原运行（重启请用 `oberth restart`），`port: auto`
没有固定端口不受影响。接管复用 `oberth kill <port>` 的身份校验停止路径；持有者停不掉、监听
观察失明或拒绝绑定、或停止后端口仍被占时，服务报 `port_occupied` 失败且不启动新进程。传
`--replace` 要求 runtime service 宣告 `groups.start.replace`，旧宿主会拒绝并提示
`oberth runtime service restart` 与 `oberth kill <port>`。

无参数时使用当前目录最近的清单，也可显式传项目名。`ready_timeout:` 声明服务的就绪预算
（正 Go duration，如 `90s`，默认 `30s`），同时用于 `depends_on` 等待与 `up --wait`，不计入
`prepare:`。清单声明了 `ready_timeout:` 时要求 runtime service 宣告 `groups.start.ready_timeout`
（旧宿主提示 `oberth runtime service restart`）。按项目名启动（`oberth up <project>`、
`oberth restart <project>`）时，CLI 通过 `state.snapshot` 定位并解析清单以执行同一套能力规则，
清单缺失时不阻断启动。

`health:` 有三种写法：HTTP 路径（`/healthz`，缺省形式）、TCP 连接（`health: {tcp: 5432}`，端口必须与
服务声明的端口一致）和命令（`health: {command: pg_isready -h 127.0.0.1 -p ${port}}`）。命令在服务
cwd 中执行，按 `cmd:` 的规则拆成 argv（不经过 shell），支持 `${port}`、`${url}`、
`${<service>.port}` 和 `${worktree}` 引用，退出码 0 视为健康。HTTP 和 TCP 只说明端口可访问；数据库这类端口先开、
协议后就绪的服务用命令式检查。健康结果与依赖等待使用的是同一个事实。

成功时人读输出逐服务报告并给出汇总；`--wait` 期间先输出一行 dim 提示再逐行出结果。`--json`
输出单个文档，包含 `services[]` 与汇总字段。每个 `services[]` 都有结构化 `state`（`started`、
`skipped` 或 `failed`），失败时还给出机器可分支的 `reason`、可执行 `hint` 与人读 `error`。

`hint` 只指向真实存在的证据：进程起来过才给 `oberth logs <service> --once`，依赖未就绪时给
**依赖**日志，启动前被拒绝（如 worktree 在 `$HOME` 外）时给出该拒绝的修复步骤，无直接步骤时不给。
失败原因为 `port_occupied` 时，`services[]` 附带与 `status` 同结构的 `port_holder`（`port`、
`pid`、`command`、`kind`，托管时另有 `group`/`name`/`run_id`）。

`services[].ready` 是 CLI 注释：`--wait` 确认就绪后为 `true`，默认不等待时 `started` 服务为
`false`（人读显示 `~` 与 `started, readiness not confirmed`），`skipped`/`failed` 不带该字段。
`false` 不是失败。存在未确认的 `started` 服务时，命令发布 `next`（JSON）与 `next:`（人读）
指向 `oberth up --only <services> --wait --json`。等待判定先按 `run_id` 匹配，仅无 `run_id`
的旧记录按对齐到秒的退出时间回退，确保旧退出不会污染本轮启动。

`--wait`（`--ready` 的别名）会在返回前等待本次选中的服务（含已运行的 skipped 服务）开始监听
并通过声明的 `health:` 检查（命令式检查不要求监听；无端口 worker 以运行记录活跃为准）。不指定
`--wait-timeout` 时按各服务自己的 `ready_timeout:`（默认 `30s`）计时，新启服务从运行开始时间
起算，已运行服务从等待开始起算。显式 `--wait-timeout` 必须为正、且必须与 `--wait` 或
`--ready` 同开（否则退出码 2），作为整次等待总上限，只收紧不放宽单服务预算。

超时服务状态为 `failed`、原因为 `ready_timeout`，消息指明超限的是 `ready_timeout:` 还是
`--wait-timeout`，命令退出码为 1。只有本轮新启动的超时运行会进入按 `run_id` 限定的停止清理
（需宿主宣告 `groups.kill.expect_runs`，旧宿主保留运行并明确报告）。等待期间若该服务被别处
新运行替换，等待立即以 `run_replaced` 结束且不停止替换运行。无法归属到该运行的监听不会算作
就绪；被清理的超时运行会将 `ready_timeout` 写入最后退出事实，避免 `status`、attention 与事件流
将其误显示为普通手动停止。

健康事实含 `status`、`code`、`reason` 与 `observed_at`。`depends_on` 后继服务等待依赖健康变为
`ok`，依赖等待预算取各被依赖方 `ready_timeout:` 的最大值（未声明按 `30s`）。本轮尝试启动的
依赖在等待期间已退出时，后继服务立即报 `dependency_not_ready`（带退出码、原因与依赖日志
`hint`）；仍活着但未监听则等满预算报 `dependency_timeout`。任何启动失败均以退出码 1 返回并
保留退出原因。默认仅允许在 `$HOME` 内启动服务，传 `--allow-outside-home` 才放开限制。

runtime service 宣告 `groups.start.phases` 能力时，`up` 会在请求里带上 `progress: true`，并在服务进入
`waiting_dependency`、`prepare`、`spawning` 阶段时收到 `state: "starting"` 的进度 chunk：
`phase`、`started_at`、`ready_timeout`、`elapsed_ms`、`waiting_on`、`last_prepare_ms`。
`waiting_on` 随依赖轮询收缩：每次观察到某个声明的依赖已经就绪，它就从集合里消失，
全部就绪时为空；观察本身失败时保留上一次已知集合，不会把“读不到”显示成“没有在等”。
这些 chunk 是诊断，不是结果：它们不计入 `services[]`、不参与就绪等待，也不影响汇总。
人读模式把它们打印成 dim 进度行；`--json` 时进度行只写 stderr，stdout 仍然只有一个最终
JSON 值，不混入诊断。旧 runtime service 不认识 `progress`，旧 CLI 也不会发送，行为与之前一致。

例如一次部分成功的结果仍是一个 JSON 值：

~~~json
{"services":[
  {"service":"api","state":"started","ready":false,"pid":1234,"port":3000},
  {"service":"worker","state":"failed","reason":"start_failed",
   "error":"exec: \"nosuchcmd\": executable file not found in $PATH",
   "hint":"check the command and its working directory"}
],"started":["api"],"skipped":[],"errors":["worker"]}
~~~

## oberth restart [project] [--only name,...] [--all] [--run id|name] [--force] [--allow-outside-home] [--wait|--ready] [--wait-timeout duration] [--json]

先停止再按清单重新启动项目服务。清单声明多于一个服务时，裸 `oberth restart` 会被拒绝：请传
`--only <name,...>` 重启指定服务，或传 `--all` 重启全部声明服务（含数据库与容器）。单服务清单
仍可不带选择器重启，`--all` 不能与 `--only` 或 `--run` 组合。

人读输出先报告停止结果，空一行后报告启动结果。`--only` 只重启点名服务，保持依赖及其他服务继续
运行，并保留 `port: auto` 预留使其拿回原地址。`--force` 跳过优雅停止。`--json` 返回包含
`stopped`、`services` 与汇总字段的单个文档。

不带 `--wait` 或 `--ready` 时不等待就绪，`started` 服务带 `ready: false`，`--json` 可发布
`next` 指向 `oberth up --only <services> --wait --json`（幂等确认就绪，不会二次重启）。
`--wait`（别名 `--ready`）仅适用于清单重启（`restart`、`--only` 或 `--all`），不能与 `--run`
联用（组合会在停止前以退出码 2 拒绝）。就绪预算、超时、观察失败与超时清理同 `oberth up --wait`，
启动阶段 `starting` 进度只写 stderr，确保 `--json` stdout 仍是单个文档。

取消或传输失败若发生在已获得停止回执之后，仍会报告该回执及已经收到的逐服务结果。JSON 保持既有 `stopped`/`services`/`start_id` 结构；没有启动终结回复时，`started`、`skipped` 和 `errors` 为 null（未知），而不是成功的空汇总。操作错误仍按标准错误结构写入 stderr，并保留非零退出码（中断为 130）。人读输出同样保留已知结果，不打印启动终结汇总。停止失败绝不启动服务；尚未获得任何停止回执就失败时，不会捏造回执。

`oberth start` 启动的运行没有清单条目：`--run <id|name>` 用记录的 argv 重启它。它通过
`groups.kill` 的 run id 选择器精确停止该运行（无端口运行也包含，退出记录为 `stopped`），
再用记录的 argv、cwd、group、name 和 port hint 通过宿主重新启动。argv 是启动时的精确向量，
从此版本开始记录；早于该版本的运行无法忠实重放，返回 `not_found` 并给出记录的启动行，
不猜引号。名字只在同组恰好一个活运行时接受；id 永远无歧义。`--run` 与 `--only` 选择不同对象，
不能组合。`--json` 返回 `restarted_of`（原运行 id）、`stopped`（运行已经结束时缺省）以及新的
`run_id`、`pid`、`log_path`。精确运行停止需要宿主声明 `groups.kill.runs`；旧宿主会被拒绝，
而不是把停止放宽到整个服务或组。

若账本记录该运行来自绑定声明，`restart --run` 和带 `run_id` 的 MCP `oberth_restart` 都会在停止或
启动进程前返回 `invalid_params`。这也适用于已退出的运行。仅凭命令参数无法还原准备步骤、
运行时引用和绑定代际。当前绑定可能已变化，请先在原工作树用 `oberth blueprint show --json`
核对，再决定是否执行 `oberth up --blueprint`。

清单外的临时运行需要用 `--run` 重启。`restart --only` 点名这类运行且运行账本认识它时，
`not_found` 的 hint 会打印记录下来的启动命令（cwd、group、name、port 与命令），而不是指回
`status`。这条 hint 不依赖清单是否存在：worktree 里根本没有 `oberth.yaml` 时同样给出记录下来的
启动命令，因为知道这条命令的是运行账本而不是清单。账本不认识的名称则回到「没有可用清单」的
`not_found` 及其 `oberth init` hint。

启动半段对「监听者不是 option-berth 启动的进程」的报告方式与 `up` 相同：跳过，并在原因和
hint 里写出进程与端口。`--force` 只跳过优雅停止，不会接管 option-berth 没启动的进程。

停止之前，`restart` 通过窄读 `groups.code` 拿到与 `status` 相同的代码比较，只针对即将停止的
服务；运行中服务的 `sources:` 相对启动时有变化，或该次运行启动的可执行文件在之后被重建时，
在停止前打印 warning。warning 不阻止重启，也不替调用者编造构建命令：它只说明重启会继续跑旧
构建，或会启动新二进制。`--json` 用 `warnings` 带上同样的事实（`service`、`code_changed`、
`code_changed_files`、`executable_changed`）；没有可警告的事实就缺省。没有跑成的比较（运行早于
该事实、快照已删、旧 runtime service 不支持 `groups.code`）不产生 warning，因为未知不等于未变化。

## oberth down [project] [--worktree path | --identity wt_…] [--force] [--destroy-state] [--json]

停止该项目清单里的全部服务，动作后确认可释放时交还 `port: auto` 的预留。若当前工作树持有
独立子中间件状态分支，`down` 默认挂起它们以释放内存同时保留磁盘 CoW 数据与配置增量；传
`--destroy-state` 可一并销毁当前工作树自有的状态分支克隆（绝不触碰主库）。无参数时使用当前目录
清单。`--force` 直接使用强制信号，不跳过运行身份或预留释放门禁。成功时 `--json` 返回停止结果
和实际释放数量；有服务或运行没能停下时，`--json` 仍返回信封（`ok` 为 false，失败行带原因）并以
退出码 1 返回，避免只看退出码的调用方误判为已停止。

项目清单中声明的 `machine:` 依赖是只读的，`down` 绝不停止它们。`down` 会停止该组内全部运行，
包括 `oberth start` 启动的临时 run；由于 `up` 只启动清单服务，被 `down` 停掉的临时 run 需重新
用 `oberth start` 启动，存活期间它们列在 brief 文档的 `worktree.ad_hoc_runs` 中。

`--worktree PATH` 按 checkout 根路径、`--identity wt_…` 按 `${worktree}` 身份停止。
两者都不能和项目名或清单路径同时使用。它们是 worktree 被删除或移动后的明确入口：
目录还在时 runtime service 重新读取该清单；目录已不在时按身份账本里记录的组名停止仍属于它的
监听与运行，并交还该 worktree 记录的 `port: auto` 预留。找不到身份返回 not_found，
不会猜一个组。目标已经没有任何运行或预留时，显式身份仍然是一次成功的空停止。
`--identity` 的值来自 `status --json` 的 `worktree.identity` 或 `oberth worktrees`。

按项目名停止是组名作用域：同一仓库的不同 worktree 发布为 `<project>` 与
`<project>@<worktree>`，名字不同时互不影响。两个 checkout 真把同一组名占了（例如不同
仓库目录同名，或两个不同父目录下同名的 linked worktree）时，runtime service 的组已经合并，
任何组作用域的停止都会同时打到两者；此时 `down <project>` 和显式身份都返回 ambiguous，
提示改用 `kill` 按端口或 pid 点名，而不是替调用者挑一个。

取消、停止不完整、动作后观察失败、仍有登记运行/监听或预留已被刷新时，不交还未经确认
的预留，返回现有 RPC 错误并提示检查 `status` 和日志后重试。已发送的信号不因这个错误
撤销；`not_found` 不单独证明端口已可释放。无端口运行的真实停止需要准确的出生身份。
底层 dry-run 和 scoped 停止不释放预留；`restart --only` 因此保留原分配。
这不承诺 OS 观察与账本写入原子，也不承诺任意旧版本同时写入同一账本。

## oberth state <status|fork|checkpoint|rewind|diff|suspend|wake|promote|destroy|prune> [--project dir] [--json]

管理 `oberth.yaml` 中 `state:` 声明的协同工作树状态分支（内置 `fs`、`redis`、`postgres`、`command`
驱动，以及 `PATH` 上任意 `oberth-state-<driver>` 外部插件）。`oberth up` 会在启动服务前自动
创建或唤醒状态分支并展开 `${state.<name>.<field>}`；显式执行 `checkpoint`、`rewind`、`diff`、
兄弟分支 `fork --from`、`suspend`/`wake`、只读 `promote`、`destroy` 与已删工作树 `prune`
时使用本命令。完整契约与外部 Provider 协议见[Worktree 状态分支](../state.zh.md)。

## oberth start [flags] -- <command> [args...]

`start` 只运行 `oberth start [flags] -- <command> [args...]` 这一种低级入口；日常项目服务
使用 `up` / `down`。命令参数里的 `${<name>.port}`、`${<name>.url}` 和 `${worktree}` 会在执行前
按当前 worktree 的地址簿展开：本清单的服务、`machine:` 引用和 `workspace:` 引用都可以，`port: auto`
取当前实际端口。因此 `oberth start -- curl '${api.url}/health'` 访问的是这份 checkout 的服务，
双 worktree 联调时不会连到另一份。已声明但当前没有地址的引用会让命令直接失败，不会把 `${...}`
当字面量执行；裸 `${port}` / `${url}` 只在给了 `--port` 时展开。其他参数原样传入。
`start -d` 还会公布守护进程归属到该 run 的监听端口（`port N`）；给了 `--port` 时会短暂等待
归属结果，观察不到就明说，因为命令可能在提示端口被占时改绑其他端口。

## oberth kill <port|pid|run>...

点名停止监听者和运行；`--all` 是明确的整批操作，仍会确认。位置参数依次按端口、PID、运行名或
run id 解析（即 `status` 在 `worktree.ad_hoc_runs` 中公布的名字）。运行名在当前 worktree 的
运行账本中按 `restart --run` 同一规则解析：精确 run id 总是优先，名字必须唯一指向一个活跃运行。

命名运行按整棵进程树停止（包括无端口运行），代际已结束则视为无事可停。有 runtime service 应答
时，宿主从账本钉住代际；无宿主时，CLI 自己钉住记录的根 PID 与启动时间，并拒绝没有记录启动时间
的运行。`--no-escalate` 不能与运行名联用，单次请求也不能混用运行名与端口/PID。

当 Docker 转发器持有 TCP 端口时，oberth 会核对发布地址和目标端口。如果无法确定唯一的容器映射，停止请求会返回 `ambiguous`，转发器继续运行。请先用 `docker ps` 检查绑定地址，再重试。

人读结果使用读者词汇（`stopped (SIGTERM)`、`stopped (SIGKILL)`、`stopped container`），
`down` 停无端口 run 时显示清单服务名而非进程表解释器名。释放的地址显示为 `released <url>`。
`--json` 保持 wire 的 `method` 枚举（`sigterm`、`sigkill`、`docker_stop`、`none`）。旧版
group/session 选择器仅作迁移保留，不出现在公开帮助中。
