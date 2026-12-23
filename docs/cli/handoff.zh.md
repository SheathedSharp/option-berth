# 助手与 Attention

[English](handoff.md) | 中文

可选的模型评估、助手 hooks 与 MCP 服务器。这些命令用于接入编程助手或评估异常，不启动也不停止服务。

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

`oberth attn config` 是唯一保存凭据的命令。在终端无参数运行时，它会打开五步交互 TUI（Provider、Model、Mode、Key、Verify），支持返回上一步、自定义端点与模型、带进度动画的实时探活、失败页内重试，并在最后提供「立即保存并启用」或「仅保存配置（保持关闭）」选项。preset 只填一个约定，不是限制：

| 预设 | 协议 | 端点 |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | 服务商的 chat completions 端点 |
| `anthropic` | `anthropic` | 服务商的 messages 端点 |
| `ollama` | `openai_chat` | 回环地址 `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol`（或 `BERTH_ATTN_PROTOCOL`）选择协议（默认 `decisions`）。远程端点必须提供密钥，没有密钥时的固定原因是 `no_key`。`ollama` 预设是例外：回环端点不需要密钥，并报告 `key_source: "loopback"`。

脚本与 CI 使用参数形式：直接传 endpoint 与 model，或传 `--preset NAME`，密钥来自 `--key-stdin`、`--key-env NAME`、终端隐藏输入或保留已存密钥。两种形式都会先发一次合成脱敏探测，**只有探测成功才写** `attn.json`；探测失败时已有配置保持不变。参数形式只修改凭据，绝不自动改变同意状态。

`oberth attn on` 与 `oberth attn off [--forget]` 只翻转唯一的 `enabled` 布尔值，不访问网络。`--mode strict|assist|reconcile`（或 `BERTH_ATTN_MODE`）决定分诊自治上限，默认 `assist`。`oberth attn test` 用当前有效配置探测一次，采用与原生分诊相同的多选决策结构（`next_option`、各选项概率与置信度），答不了这套结构的服务商在密钥落盘前就会失败。

`oberth attn status` 报告解析状态、不可用时的固定原因以及本地质量账本摘要。人读视图中，`Attention:` 下方紧跟一行 `loop` 摘要（`Notes ──▶ Triage ──▶ Hooks`），展示 hook 接线与工作树 notes 存储的交付计数。

加 `--json` 时，`status` 输出决策文档：同意与配置字段，以及紧凑的 `quality` 摘要（`activity`、`records_read`、`assessment_records`、`model_calls`、`cache_hits`、`feedback_records`、`unique_cases`、`labeled_cases`、`unlabeled_cases` 与 `sessions`）。`--quality` 替换为下文完整质量报告；`--since` 与 `--quality-project` 隐含 `--quality`。零计数显式保留在 JSON 中不省略。`oberth doctor` 增加一行离线状态。

`oberth attn assess` 是一次性 runner。`--dry-run` 打印当前事件将要发送的脱敏请求体但不发送；`--follow` 让同一循环在任务生命周期内持续运行，以 NDJSON 输出 `subscribed`、仅变化的手递和取消时的 `stopped`。`oberth attn feedback` 记录人实际做出的决定，`oberth attn preflight` 从新鲜的状态快照派生一个有界的动作请求。只有一个 `oberth` 二进制，它们都不是独立可执行文件。

上下文文件包含 `task` 和必填的 `authorized_options`，**由 agent 自己写**：机器上没有任何东西替你生成它，路径也由 agent 选（并行的任务各用一个文件，不要共用一个 `/tmp` 路径）。`--task` 与 `--authorize` 覆盖文件里的同名字段；两者都没有时 runner 直接报错，绝不替 agent 猜测授权集。

适配器只向选定的 endpoint 发送脱敏事实摘要，不会读取日志或起停服务。runner 输出 `clear`、`continue`、`human_required`、`unavailable` 或 `stale`；成功时把校验后的 `assessment` 原子写回同一文件并在返回前复读状态。缺少可用配置、网络失败、响应无效、文件过期或状态修订变化时，事实文件保持不变。

`oberth attn config` 写入的 `~/.option-berth/attn.json`（隔离运行时为 `$BERTH_HOME/attn.json`）由 `oberth attn` 自动读取，也是唯一的持久同意：`enabled: true` 开启，`enabled: false` 即使环境里有密钥也保持关闭。同一文件还存 `mode`、`protocol` 与 `include_error_line`（默认为 true，发送一行脱敏错误；false 则完全抑制错误行）。`BERTH_ATTN_ENDPOINT`、`BERTH_ATTN_MODEL` 与 `BERTH_ATTN_KEY` 只提供字段，不开启评估；`BERTH_ATTN=1` 只为当前进程开启。

每次不可用都带固定原因码（`no_key`、`disabled`、`invalid_config`、`unauthorized`、`rate_limited`、`timeout`、`network`、`provider_error`、`bad_response`、`stale`），而非 provider 错误原文。`assess` 与 `assess --follow` 必须显式提供 `authorized_options`；artifact 的 `options` 只是候选集，不会自动成为授权。用户配置与隐私边界见 [Attention](../attention.zh.md)。

`oberth attn assess` 与 `assess --follow` 会在 `$BERTH_HOME/quality/events.ndjson` 留下脱敏本地质量观测，原生运行时分诊也追加同类记录（状态或不可用时的固定原因）。开发 agent 在真实交互后可用 `oberth attn feedback --file <json>` 回写人工标签和动作结果，再用 `oberth attn status --json --quality [--since 168h] [--quality-project <name>]` 查看完整报告。

该报告展示标注覆盖率、评估可用率、路由原因、模型/选项分布、人工升级 precision/recall/F1、`needs_human` 与 `task_relevant` 概率误差、推荐命中率、动作成功率、解决率与发现延迟。质量记录不属于 `status` 事实，也不改变执行权限；`sessions` 对象汇总会话、轮询、事件、模型调用、缓存命中和无事件轮询（同样出现在默认摘要中），没有真实反馈时对应指标为 `null`。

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

## Agent attention hooks

支持的编程助手（`claude`、`codex`、`cursor`、`grok`、`pi`、`omp`、`agy`）通过 `oberth hooks` 幂等接线：在 agent 的 hook 配置中写入统一的 hook 入口（Claude/Codex 为 `oberth hook session-start`、`oberth hook pre-tool`、`oberth hook post-tool` 与 `oberth hook stop`；Cursor/Grok/Agy 为 `pre-tool`、`post-tool` 与 `stop`；Pi/OMP 为内置扩展）、注册 stdio MCP 服务器并同步内置 `option-berth` skill。在交互终端直接运行 `oberth hooks` 会打开多选 TUI；脚本请使用显式子命令（`install`、`status`、`remove`，支持 `--dir <repo>`、`--global`、`--no-mcp`、`--mcp-only`、`--no-skill`、`--dry-run`、`--binary <cmd>` 与 `--json`）。技能目录处的有效软链会保留，悬空软链会被替换，`hooks remove` 只删除带受管标记的目录，并完整保留用户无关字段、其他 hooks 与 TOML 注释。每条 hook 使用 `timeout: 5`；不要传 `--lease`。

写入 `.claude/settings.json`（或 `~/.claude/settings.json`）与 `.codex/hooks.json`（或 `~/.codex/hooks.json`）的 JSON 结构一致：

```json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook session-start",
            "timeout": 5
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook pre-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook post-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "oberth hook stop",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
```

```sh
oberth hooks install --agent detected --global
oberth hooks install --agent claude --dir <worktree>
oberth hooks install --agent codex --dir <worktree> --binary oberth
oberth hooks status
oberth hooks remove --agent claude --global
```

`oberth hook session-start` 在会话启动时检查工作树：若尚无 `oberth.yaml` 且存在确定性项目声明（`compose`、`package.json` 或 `Procfile`），则默认免审静默生成一份初始 `oberth.yaml`（linked Git worktree 下非 compose 服务写 `port: auto`，compose 服务省略主仓固定端口），并写入 per-worktree 标记确保用户删除后不再复活。`oberth hook pre-tool` 放行只读操作与新建 `oberth.yaml`，在未触发 `session-start` 时懒执行上述自动生成，并在助手试图修改或删除**已存在**的 `oberth.yaml` 时计算统一 diff、返回宿主原生人工确认（`permissionDecision: "ask"`、`permission: "ask"` 或 `decision: "ask"` / `ctx.ui.confirm`）。设置 `OBERTH_NO_AUTO_MANIFEST=1` 可关闭 hooks 自动生成清单。

`oberth hook post-tool` 从 stdin 读取宿主 PostToolUse JSON，用 `--project` 或事件 cwd 解析工作树，并可注入中途 Attention 上下文。`oberth hook stop` 读取 Stop JSON；当 `stop_hook_active` 为 true 或 `loop_count > 0` 时保持沉默；当 critical/high 级 notes，或 `needs_human >= 0.5` 的 notes 仍未交付时，可返回带有限原因的 `decision: "block"`。

纯编辑会话设置 `OBERTH_HOOK_MODE=edit`（或各宿主遗留的 edit 环境变量）。所有 hook 都不会 autostart Runtime Service。对工作树已有 manifest 但尚无 notes 文件的首次 hook 事件，可在 200ms 拨号内向**已在运行**的服务登记 manifest。

`oberth doctor --only claude_hooks` 与 `codex_hooks` 检查可提交的项目 hook 文件（以及全局 `~/.claude/settings.json` / `~/.codex/hooks.json`）是否包含核心投递入口 `oberth hook post-tool` 与 `oberth hook stop`。修复指引一律指向 `oberth hooks install`。

Codex 的 linked git worktree 请在主 checkout 上运行 `oberth hooks install`，并保留空的 `<linked>/.codex/` 目录以便 Codex 发现主 checkout 的 hooks。`oberth attn status` 报告 hook 接线与 notes 交付计数，不再汇总 lease 会话。

## oberth mcp

stdio MCP 服务器、工具、资源、工作树解析、客户端配置与 doctor 检查见 [MCP 合同](../mcp.zh.md)。本页同时覆盖 `oberth attn` 与被动式 `oberth hooks`。
