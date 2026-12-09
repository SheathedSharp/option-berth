# 交接

[English](handoff.md) | 中文

工作记录、可选的模型评估，以及把会话交给外部编程助手。这些命令记录或转交工作，不启动也不停止服务。

## oberth workplace

交接层的工作记录：一个 worktree 下做过什么、结果如何，供人和 agent 读回来接手。
完整契约（子命令、block 字段、记录的产生与边界）在 [工作记录](../workplace.zh.md)。

## oberth attn

可选的模型评估就是 `oberth attn` 命令；授权模型、确定性的提示层以及哪些内容会离开本机见
[Attention](../attention.zh.md)。提示始终可用，不需要任何配置：

~~~sh
oberth attn notes [--all] [--project <path>] [--json]
~~~

`notes` 读取 Runtime Service 为某个工作树落盘的提示；还没有宿主落盘时，从 `oberth runtime inspect`
现场派生。`--all` 加上已解决的历史；存在提示时，`oberth attn status` 会带上 `notes` 摘要。
只要还有未解决的提示，`oberth status` 就在人读输出的顶部打印同一事实，并以确切的
`oberth attn notes --json` 读取结尾。
开着模型层时，agent 应使用一次调用完成状态读取、异常验证、评估和 HIL 输出：

~~~sh
# for short tasks pass arguments directly, no need to write a file
oberth attn assess --project "$PWD" \
  --task "keep the API healthy while the integration test runs" \
  --authorize inspect_logs,inspect_port,restart_service,continue_without_action,ask_user_for_context
~~~

`oberth attn config` 是唯一写凭据的动词。无参数在终端运行时，它用方向键依次问供应商、
模型、密钥，每个列表末尾都有自定义行：目录没有收录的端点或模型也能配。preset 只填一个约定，
不是限制：

| 预设 | 协议 | 端点 |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | 服务商的 chat completions 端点 |
| `anthropic` | `anthropic` | 服务商的 messages 端点 |
| `ollama` | `openai_chat` | 回环地址 `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol`（或 `BERTH_ATTN_PROTOCOL`）选择协议，默认是 `decisions`。远程端点需要密钥，
没有密钥时的固定原因是 `no_key`。`ollama` 预设是例外：回环端点不需要密钥，并报告
`key_source: "loopback"`。脚本与 CI 仍走参数形式：直接给 endpoint 与 model，或用
`--preset NAME`，密钥从 `--key-stdin`、`--key-env NAME`、终端隐藏输入读取，或保留已存密钥。
两种形式都发一次合成的脱敏探测，**只有探测成功才写** `attn.json`；探测失败时已有配置保持不动。
`config` 改的是凭据，不是同意。`oberth attn on` 与 `oberth attn off [--forget]` 只翻转一个
`enabled` 布尔值，不联网；`--mode strict|assist|reconcile`（或 `BERTH_ATTN_MODE`）决定分诊能走多远，
默认 `assist`。
`oberth attn test` 用当前有效配置探测一次，请求的是原生分诊所用的多选决策结构——`next_option`、
每个候选选项的概率和置信度——答不了这套结构的服务商在密钥落盘前就会失败。`oberth attn status`
报告解析结果、不可用时的固定原因，以及本地质量账本摘要。人读视图中，`Attention:` 下方紧跟一行
`loop` 摘要（`Notes ──▶ Triage ──▶ Hooks`）以一眼展示各环节状态，并展示 hook 接线与工作树 notes 的交付计数。`--json` 输出的是决策文档：同意与配置字段，加上一个只回答
「是否有任务在观测、是否有事情发生」的 `quality`——`activity`、`records_read`、
`assessment_records`、`model_calls`、`cache_hits`、`feedback_records`、`unique_cases`、
`labeled_cases`、`unlabeled_cases` 和 `sessions`。`--quality` 把该对象换成下文描述的完整
质量报告；`--since` 与 `--quality-project` 收窄的正是这份报告，因此它们隐含 `--quality`。
计数为零也留在文档里，不省略。`oberth doctor` 增加一行离线状态；人读 `status` 在未启用且当前
有异常时，每两周提示一次，`BERTH_NO_TIPS=1` 可关闭。

`oberth attn assess` 是一次性 runner。`--dry-run` 打印当前事件将要发送的脱敏请求体但不发送；
`--follow` 让同一循环在任务生命周期内持续运行，以 NDJSON 输出 `subscribed`、仅变化的手递
和取消时的 `stopped`。`oberth attn feedback` 记录人实际做出的决定，`oberth attn preflight`
从新鲜的状态快照派生一个有界的动作请求。只有一个 `oberth` 二进制，它们都不是独立可执行文件。

上下文文件包含 `task` 和必填的 `authorized_options`，**由 agent 自己写**：机器上没有任何东西
替你生成它，路径也由 agent 选（并行的任务各用一个文件，不要共用一个 `/tmp` 路径）。
`--task` 与 `--authorize` 覆盖文件里的同名字段；两者都没有时 runner 直接报错，不会替 agent
猜一个授权集。适配器只向选定的 endpoint 发送脱敏的事实摘要，
不会读取日志或起停服务。runner 输出 `clear`、`continue`、`human_required`、`unavailable` 或
`stale`；成功时把校验后的 `assessment` 原子写回同一文件，并在返回前复读状态。
没有可用的环境 endpoint、model 或 key、网络失败、响应无效、文件过期或状态修订变化时，事实文件保持不变。
`oberth attn config` 写入的 `~/.option-berth/attn.json`（隔离运行时为 `$BERTH_HOME/attn.json`）由
`oberth attn` 自动读取，并且是唯一的持久同意：`enabled: true` 开启，`enabled: false` 即使环境
里有密钥也保持关闭。同一个文件还带 `mode`、`protocol` 与 `include_error_line`；`include_error_line`
默认为真，发送一行有界、已脱敏路径与密钥的错误，设为 false 则完全抑制错误行。
显式 `BERTH_ATTN_ENDPOINT` / `BERTH_ATTN_MODEL` / `BERTH_ATTN_KEY` 只提供这三个
字段，不开启评估；`BERTH_ATTN=1` 只为当前进程开启。每次不可用都带固定原因码（`no_key`、`disabled`、
`invalid_config`、`unauthorized`、`rate_limited`、`timeout`、`network`、`provider_error`、
`bad_response`、`stale`），而不是 provider 的错误原文。
`assess` 与 `assess --follow` 必须显式提供 `authorized_options`；artifact 的 `options` 只是候选集，
不会自动变成 agent 的授权。
完整参数和隐私边界见
[`attn-adapter.md`](../agent/attn-adapter.md)。

`oberth attn assess` / `assess --follow` 会在 `$BERTH_HOME/quality/events.ndjson`
留下脱敏的本地质量观测。原生运行时分诊也会往这本账追加同样的评估记录——成功时是状态，
答不了时是固定原因。开发 agent 在真实交互后可用
`oberth attn feedback --file <json>` 回写人工标签和动作结果，再用
`oberth attn status --json --quality [--since 168h] [--quality-project <name>]` 查看 `quality`
中的标注覆盖率、assessment 可用率、路由原因与模型/选项分布、人工升级 precision/recall/F1、
模型的 `needs_human` / `task_relevant` 概率误差、推荐命中率、动作成功率、解决率和发现延迟。
质量记录不属于 `status` 事实，也不改变任何执行权限；报告的 `sessions` 对象会说明会话、轮询、事件、
模型调用、缓存命中和无事件轮询数量，它同样在默认摘要里；没有真实反馈时指标保持 `null`。

`on` 表示允许评估，不表示已有任务会话运行。开发 skill 可以在相关运行任务中，明确当前
worktree 的规范路径、脱敏任务摘要和固定评估选项后，接入一个现有 runner。它必须复用自己
拥有的任务句柄，任务结束时回收，不能建立全局监听，也不能授予执行副作用的权限。runner
在每轮读取前重新检查同意及供应商身份；关闭评估，或修改 endpoint、model、凭据，都会在下次
请求前结束该任务会话，原因是 `disabled` 或 `configuration_changed`。没有合资格异常就不请求模型。

`assess --follow` 在可用时复用已有作用域变化流，按任务的精确工作树过滤并对游标去重。相关变化触发状态和 artifact 刷新，不直接触发模型请求。重连后补取快照；连接正常时也按 `max(10s, --interval)` 校准。`--interval` 控制本地同意检查和回退轮询，不代表模型调用周期。后台服务缺失、版本较旧或断线时使用有界状态轮询，不会为此启动 runtime service。同一任务不需要再建独立 events 观察器。正常状态仍无 provider 请求，评估后的新鲜度核验仍然保留。

`quality.model_calls` 和 `quality.cache_hits` 统计已记录的传输尝试及缓存复用，包含单次评估
和尚未结束的会话，不再叠加生命周期汇总。校验失败、状态读取失败不算模型调用；本地错误会
记录，但不保存私密错误原文。旧会话累计数只在全时段或完整覆盖会话的窗口中复用；
`legacy_counts_unallocated: true` 表示旧累计数无法分配到部分时间窗，此时显示的是下界。
`--quality-project` 可以传项目名（可能合并同名目录）或准确的 worktree 根路径、身份标识。

`quality.activity` 单独说明观测：`state` 为 `no_session`（该目录、时间窗、过滤条件下没有观测
记录）、`observing`（任务完成过一轮观测且短租约未过期）、`failed`（最近观测失败）或
`recent`（只有历史记录，没有新鲜租约）。还包含 `observing_sessions`、`last_observed_at`、
`last_status`、`reason` 和 `no_event`。观测租约依轮询间隔持续15至60秒，仅证明最近完成过
观测，不证明进程仍存活。历史 `subscribed` 绝不代表当前活跃；即便 NDJSON 没有变化，每轮
仍写本地 `observation` 或 `assessment`。无事件观测不增加 `assessment_records`。账本仍按
上限轮转，所以没有记录不等于供应商账单中没有请求，也不能保证从未请求过。

任务上下文 JSON 接受 `services` 和 `run_ids` 评估过滤。服务选择只跟随声明服务；标为 `run_only` 的临时运行事件必须按精确 run ID 关联。过滤进入评估缓存身份；两者都省略时保留既有声明服务范围，不包含任意临时运行。

## oberth agent：外部编程助手交接

`agent list --json` 列出 OpenCode、Codex、Claude Code、DeepSeek Harness 和 Pi，但不执行它们。
`agent plan codex --worktree <path> --json` 返回精确的可执行文件、argv 和工作目录计划；它不启动、
不登录、不安装 hooks、不改配置，也不发送模型请求。`--prompt-stdin` 只用于计划，避免把初始 prompt
留在 shell 历史里。生成的 JSON 可能包含这段 prompt：请只留在本地。`agent run codex --worktree <path>`
在 macOS/Linux 上明确用原生助手替换当前 CLI。助手保留自己的权限、认证、工具和会话历史；这里不添加任何审批绕过。

OpenCode、Codex、Claude Code 和 Pi 支持原生 prompt。DeepSeek 走 `dsh --profile tui`，针对已经安装的
自定义原生 profile，不保证随产品提供；带 prompt 时用 `--mode task` 选择它文档化的无头 profile，
那次一次性任务不是续接的原生会话。不存在跨工作树的隐式“继续上次”。选定的 cwd 不是操作系统沙箱。
Windows 目前支持 list/plan，不支持原生进程交接。仅仅找到一个可执行文件，不能证明已登录或版本合规；
provider 失败就是 provider 失败，不会悄悄退回 shell。

## Agent attention hooks

Claude Code 与 Codex 通过 `oberth init-hooks` 接线，在 agent 的 hook 配置中写入 `oberth hook post-tool` 与 `oberth hook stop`（[Claude 示例](../../examples/claude-hooks/settings.example.json)、[Codex 示例](../../examples/codex-hooks/hooks.example.json)）。每条 hook 使用 `timeout: 5`；不要传 `--lease`。

```sh
oberth init-hooks --agent detected --global
oberth init-hooks --agent claude --dir <worktree>
oberth init-hooks --agent codex --dir <worktree> --binary oberth
```

`oberth hook post-tool` 从 stdin 读取宿主 PostToolUse JSON，用 `--project` 或事件 cwd 解析工作树，并可注入中途 Attention 上下文。`oberth hook stop` 读取 Stop JSON；当 `stop_hook_active` 为 true 或 `loop_count > 0` 时保持沉默；当 critical/high 级 notes，或 `needs_human >= 0.5` 的 notes 仍未交付时，可返回带有限原因的 `decision: "block"`。

纯编辑会话设置 `OBERTH_HOOK_MODE=edit`（或各宿主遗留的 edit 环境变量）。两条 hook 都不会 autostart Runtime Service。对工作树已有 manifest 但尚无 notes 文件的首次 hook 事件，可在 200ms 拨号内向**已在运行**的服务登记 manifest。

`oberth doctor --only claude_hooks` 与 `codex_hooks` 检查可提交的项目 hook 文件（以及全局 `~/.claude/settings.json` / `~/.codex/hooks.json`）是否同时包含 `oberth hook post-tool` 与 `oberth hook stop`。修复指引一律指向 `oberth init-hooks`。

Codex 的 linked git worktree 请在主 checkout 上运行 `init-hooks`，并保留空的 `<linked>/.codex/` 目录以便 Codex 发现主 checkout 的 hooks。`oberth attn status` 报告 hook 接线与 notes 交付计数，不再汇总 lease 会话。

## oberth mcp

`oberth mcp` 通过 stdio Model Context Protocol 提供同一条 worktree → manifest → service → run → runtime-facts 事实链（stdout 仅输出按行分隔的 JSON-RPC，诊断信息只写 stderr）。它暴露五个固定工具（`oberth_inspect`、`oberth_logs`、`oberth_up`、`oberth_restart`、`oberth_down`）、只读资源（`oberth://worktrees`、`oberth://worktree/{id}/world`、`oberth://worktree/{id}/notes`）以及按会话去重的随路 Attention 告警。

```sh
oberth mcp [--worktree <path>] [--read-only]
oberth mcp --print-config[=generic|claude|codex|cursor] [--worktree <path>] [--read-only]
```

- `--read-only` 只暴露 `oberth_inspect` 与 `oberth_logs`，并拒绝一切写操作调用。
- `--print-config` 只打印供审阅的客户端配置片段，不改写磁盘。如需为支持的编程助手直接安装全局或仓库级 hooks 与 MCP 配置，请使用 `oberth init-hooks`（见[基础设施](infrastructure.zh.md#基础设施命令)）。
- 工作树解析按四级 fail-closed 顺序进行：显式 `worktree` 工具参数 → 服务器 `--worktree` 固定路径 → 单个 MCP `roots/list` 根目录 → 当前工作目录向上查找到的 `oberth.yaml` 所在目录（仅当 `roots/list` 为空时启用，且绝不回退到 `$HOME` 或 `/`）。存在多个 MCP 根目录且未显式传入 `worktree` 时返回 `invalid_params`。

## 显式原生续接

`oberth agent plan <provider> --worktree /workspace/project --resume-file /absolute/session-file --json`
产出结构化的续接计划；`agent run` 接受同一个文件参数，并把终端交给该 provider。不存在隐式的
`--last`、部分 ID 搜索、shell 拼接、自动登录、对话导入或审批绕过。

支持的元数据：Codex JSONL 的 `session_meta` 头；包含 `sessionId`、`cwd` 和语义化 `version` 的
Claude Code JSONL 记录；Pi session-format v3 的 UUID 头；带 `info.id`、`info.directory` 和
`info.version` 的 OpenCode JSON 导出。元数据读取上限 256 KiB；transcript 消息不会被复制进计划，
也不会写进另一个会话数据库。记录里的 worktree 必须解析到与 `--worktree` 相同的目录。计划中的
`resume` 报告精确 ID、来源元数据版本、来源文件、worktree 和 `approval_owner: provider_native`。

人必须自己挑选原始 provider 会话文件或可信的 OpenCode 导出。这里校验的是该文件的元数据，
不是用户改过的导出是否真实，也不是当前安装的 CLI 版本。查找 ID、执行权限和读取真实对话仍由
外部 CLI 负责。未知格式、task 模式续接和 DeepSeek 基于文件的续接一律拒绝。这是一份结构化的
**启动**合同，不是统一的实时事件/审批协议；后者仍在待办里。

Provider 合同：[OpenCode CLI](https://opencode.ai/docs/cli/)、
[Codex CLI](https://developers.openai.com/codex/cli/reference/)、
[Claude Code CLI](https://code.claude.com/docs/en/cli-reference) 和
[Pi CLI](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/cli.md)。
