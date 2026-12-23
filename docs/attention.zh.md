# Attention：提示，以及可选的模型分诊

[English](attention.md) | 中文

Attention 分两层。Attention Notes 是关于工作树的确定性事实：始终产生、存在本机，不需要密钥、网络或授权就能读。它上面还有一层可选的模型分诊，判断某条提示是否影响当前任务、是否需要人来决策。两层都不确定进程真相、不执行命令、不修服务，也不授予权限。关闭两层后，`status`、`up`、`down` 仍完整可用。

## 第一层：确定性提示

每一次 Runtime World 收敛都会产出提示。每条提示按固定生命周期流转（`open`、`triaged`、`delivered`、`resolved` 或 `suppressed`），工作树恢复健康后自动解决。Runtime Service 以仅本人可读权限（`0600`、原子改名、跨进程文件锁）写入 `BERTH_HOME/attention/notes/<worktree_id>.json`，因此 hooks、MCP 与 CLI 读取的是同一份落盘发现。

```sh
oberth attn notes
oberth attn notes --all --json
```

`notes` 读取 Runtime Service 已落盘的提示；尚无宿主落盘时，从 `oberth runtime inspect` 现场派生。`--all` 包含已解决历史，`--project` 读取其他工作树，`--json` 输出 `oberth.attn.notes/v1` 文档。存在提示时，`oberth attn status` 会附带 `notes` 摘要。`oberth status` 保持紧凑：只要有未解决提示，标题行下只打印一行 `notes`（含严重度计数与精确命令 `oberth attn notes --json`）；没有未解决提示时不打印该行。

## 第二层：可选的模型分诊

获得同意后，引擎向已配置服务商发送一份脱敏因果数据包：

- 哈希化工作树身份、有界分支名与脱敏任务意图（来自 hook 会话提示或 `OBERTH_TASK_HINT`）。
- 当前聚焦服务名、仓库内相对触达文件路径、活跃 git diff 提取的脱敏变更符号词元，以及 `oberth.yaml` 中声明的 `depends_on` 边（本机绝对路径与原始源码绝不离开本机）。
- 因果诊断中的根因、漂移与循环记录。
- 端口冲突占用者的进程类别（绝不含 PID 或命令行），以及一行已脱敏路径与密钥的有界错误行。

原生分诊每次作业最多独立评估三条最高严重度的合格提示。在 `partial` 监听覆盖下，仍会对权威的进程退出失败做分诊，并跳过依赖监听表的发现，直到观测恢复完整。

| 模式 | 分诊可以额外给出什么 |
| --- | --- |
| `strict` | 只有事实和证据，不给行动建议 |
| `assist` | 紧急度、`needs_human`、`task_relevant`、有界摘要，以及一条固定的推荐选项 |
| `reconcile` | 同上，并在所有安全门都成立时给出 `auto_reconcile_eligible` |

`reconcile` 仅允许把提示标成可本地重启，且必须同时满足全部条件：推荐安全等级为 `local_restart`、`needs_human` 不超过 0.25、置信度不低于 0.80、服务不在崩溃循环中，且端口未被外部进程占用。被标记仍然不是执行：这条路径不会杀未托管进程、不改清单，也不扩大权限。

## 先查看，再决定是否启用

下面两条命令只读本地状态，都不会访问网络。

```sh
oberth attn status
oberth attn assess --dry-run
```

`status` 报告生效配置与同意状态，绝不打印密钥。首行把模型分诊同意与项目 hook 接线分开展示，避免把“已开启”误解为“当前仓库的助手一定会收到告警”。`assess --dry-run` 打印将要发出的完整脱敏请求，方便你决定是否允许运行信息离开本机。脱敏不能替代自行检查任务文本。

`on` 和通过的 doctor 检查只说明允许评估，不代表已有会话在观测或人已接受建议。`oberth attn status` 将这些事实分开呈现：近期活动、`.claude/settings.json` / `.codex/hooks.json` / `oberth hooks` 的接线情况，以及已交付与未交付提示数。`--quality` 用纯文本输出本地质量账本。

## 配置与同意

`oberth attn config` 是唯一保存凭据的命令。在终端无参数运行时，它会打开五步交互 TUI（**Provider**、**Model**、**Mode**、**Key**、**Verify**），支持返回上一步、自定义端点与模型、带进度动画的实时连通性探活、失败页内重试，并在探活通过后直接让你选择「立即保存并启用」或「仅保存配置（保持关闭）」。

| 预设 | 协议 | 端点 |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | 服务商的 chat completions 端点 |
| `anthropic` | `anthropic` | 服务商的 messages 端点 |
| `ollama` | `openai_chat` | 回环地址 `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol`（或 `BERTH_ATTN_PROTOCOL`）指定传输协议（默认 `decisions`）。远程端点必须提供密钥；缺失时状态报 `no_key`。Ollama 等本机回环端点无需密钥，报告 `key_source: "loopback"`。

```sh
oberth attn config
oberth attn on
```

写入 `attn.json` 之前，`config` 会发送一次合成探测，检验服务商能否正确回答生产使用的多选决策结构（`next_option`、各选项概率与置信度）。探测失败不会改动现有配置。`oberth attn test` 发送相同探测。通过 flag 运行（`--preset`、`--endpoint`、`--model`）只保存凭据，绝不自动打开开关；需要时再运行 `oberth attn on`。`BERTH_ATTN_KEY`、`BERTH_ATTN_ENDPOINT` 与 `BERTH_ATTN_MODEL` 仅提供配置字段，绝不构成授权。进程级显式开启 `BERTH_ATTN=1` 与同意优先级见 [助手与 Attention CLI 参考](cli/handoff.zh.md)。

不要把密钥写进命令行参数、Git、任务上下文 JSON、服务日志或反馈里。脚本化配置请使用 `--key-stdin` 或 `--key-env`（见 `oberth attn config --help`），避免密钥留在 shell 历史中。

## 哪些信息可能离开本机

符合条件的请求只携带第二层列出的字段：不含完整日志、环境变量值、密钥、无关工作树，也不含端口占用者的 PID 或命令行。`include_error_line` 默认为 true，发送一行脱敏错误；在 `attn.json` 中设为 false 可完全关闭错误行。

任务上下文必须显式授权固定选项词表中的子集。提示里的选项只是候选，不是授权。模型输出仅在词表内生效，无法生成 shell 命令或扩大操作范围。涉及副作用的动作仍需人工确认。

## Agent hooks 与共享 MCP 投递

用 `oberth hooks` 接入支持的编程助手（在终端无参数运行打开交互勾选卡片，或传 `--agent`、`--mcp-only` 用于脚本化配置）。宿主调用最多四条统一子命令：`oberth hook session-start`、`oberth hook pre-tool`、`oberth hook post-tool` 与 `oberth hook stop`（Cursor、Grok 与 Agy 接入 `pre-tool`、`post-tool` 与 `stop`）。

- **自动生成清单与变更 diff 守卫（`oberth hook session-start`、`oberth hook pre-tool`）：** 工作树尚未存在 `oberth.yaml` 且包含确定性项目声明（`compose`、`package.json` 或 `Procfile`）时，`session-start`（以及懒触发的 `pre-tool` / `post-tool`）会静默生成一份初始 `oberth.yaml`，默认无需人工审批（linked Git worktree 下非 compose 服务自动写 `port: auto`，compose 服务省略主仓固定端口）。每 worktree 标记确保用户事后删除该文件后绝不反复复活；无服务声明的仓库零改动；设置 `OBERTH_NO_AUTO_MANIFEST=1` 可关闭自动生成。新建或读取 `oberth.yaml` 直接放行；仅当编程助手尝试修改、覆写或删除**已存在**的 `oberth.yaml` 时，`pre-tool` 会计算统一 diff 并触发宿主原生确认提示。
- **去重的中途投递（`oberth hook post-tool`）：** 读取当前工作树的 notes 文件并按宿主格式输出上下文（Claude 限制为至多 500 字符的 `additionalContext`）。每条提示按发现签名与真实分诊升级（`needs_human >= 0.5`、`auto_reconcile_eligible` 或动作升级）各交付一次；重复确认和纯文案改写不会重复推送。
- **与 MCP 共享游标：** `oberth mcp` 随路 `alerts` 在文件锁下读写同一份落盘投递游标，因此同时启用 hooks 与 MCP 绝不会把同一条提示推送两次。
- **焦点感知分诊与降噪：** 文件写入、定向测试/构建命令以及带服务范围的 MCP 调用会更新短时工作树焦点（仅记录声明服务名；`Read`、`Grep`、`cat`、`ps` 等只读探索不会扰动焦点）。焦点摘要按单条提示相关性计算（`direct`、`impacted` 或 `unrelated`），无关焦点变化不会导致未受影响的提示反复重分诊。
- **Runtime 内生卫生治理与语义决策模型边界：** 级联严重故障（存在受影响下游）、聚焦服务故障、安全类 `human_decision` 与用户声明的 `attention.always_alert` 服务始终立即交付。无外部模型时，Runtime 内生卫生规则默认在零密钥下抑制非聚焦服务的机械过时（`code_stale`、`binary_stale`、`manifest_stale`）与显式 `attention.mute_services` 规则，但默认**不**吞掉崩溃中的孤立叶子服务（`attention.focus_filter` 默认 `false`），避免漏报通过队列/数据库/Webhook 隐式耦合的消费者。封闭静态 DAG 项目可显式开启 `attention.focus_filter: true`；启用可选语义 `attn` 决策模型后，模型可结合脱敏任务意图、相对触达文件、diff 变更符号与 `first_error`，既把隐式耦合的叶子崩溃浮出，也把 `depends_on` 内部与当前任务无关的非阻断告警压制。所有被抑制提示仍完整保留在 `oberth attn notes` 与 `oberth status` 中。
- **退出守卫（`oberth hook stop`）：** 仅当严重/高危、`human_decision`、可 `reconcile` 或 `needs_human >= 0.5` 的提示尚未交付且通过同一确定性焦点/DIY 过滤策略时阻止退出。
- **静默边界：** 在 `OBERTH_HOOK_MODE=edit`、被调用工具本身是 Oberth、或工作树既无清单、无确定性服务声明也无 notes 文件时，hooks 保持静默。

工作树有清单但 notes 文件尚无 `world_revision` 时，首次 hook 事件可能向已在运行的 Runtime Service 登记清单（绝不 autostart）。`oberth attn status` 从项目与用户级 hook 配置读取接线状态，并直接从 notes 存储统计已交付条数。完整合同见 [Agent attention hooks](cli/handoff.zh.md#agent-attention-hooks)。

## 失败不代表可以越权继续

缺密钥、请求被拒、限流、网络异常、超时（含 HTTP 524 源站读超时）、答复畸形与修订过期，都不会影响确定性事实路径继续可用。

- **有界异步分诊池：** 分诊运行在两个 worker 上，具备按工作树合并、最小分诊间隔、签名缓存与比较交换写入，确保过期答案绝不覆盖新修订。
- **熔断退避：** 连续三次传输失败进入 60 秒冷却，之后每个窗口最多放行一次半开探测，失败则按指数退避拉长至最长 8 分钟，避免成批重试。
- **本地质量账本：** 每次原生分诊都会将状态或固定失败原因码记入本地质量账本（`oberth attn status --quality`），按 `unavailable_reasons` 汇总；记录始终留在本机。

概率不承诺经过校准，也不是安全保证。固定失败原因码与账本字段见 [助手与 Attention CLI 参考](cli/handoff.zh.md)。

## 关闭

以下两条命令二选一：第一条关闭分诊并保留密钥，第二条同时删除密钥。两条命令都不会访问网络。

```sh
oberth attn off
oberth attn off --forget
```

关闭分诊后，确定性 Attention Notes 与全部运行事实保持正常，也不影响任何服务启停。本地质量记录绝不会自动上传。
