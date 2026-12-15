# Attention：提示，以及可选的模型分诊

[English](attention.md) | 中文

Attention 分两层。Attention Notes 是关于工作树的确定性事实：始终产生、存在本机，不需要密钥、网络或授权就能读。它上面还有一层可选的模型分诊，判断某条提示是否影响当前任务、是否需要人来选择。两层都不负责确定进程真相、不运行命令、不修服务，也不授予权限。不开启任何一层，`status`、`up`、`down` 仍然可用。

## 第一层：确定性提示

每一次 Runtime World 收敛都会产出提示。它们按一个小生命周期流转——`open`、`triaged`、`delivered`、`resolved` 或 `suppressed`——工作树恢复健康后自行解决。Runtime Service 以仅本人可读的权限（`0600`、原子改名、跨进程文件锁）写到 `BERTH_HOME/attention/notes/<worktree_id>.json`，别的进程读到的是被派生出来的那份结果，不是第二份判断。

```sh
oberth attn notes
oberth attn notes --all --json
```

`notes` 读取 Runtime Service 已落盘的提示；还没有宿主落盘时，它从 `oberth runtime inspect` 现场派生。`--all` 加上已解决的历史，`--project` 读取别的工作树，`--json` 打印提示文档（`oberth.attn.notes/v1`）。存在提示时，`oberth attn status` 会带上 `notes` 摘要。`oberth status` 是更省事的入口：只要还有未解决的提示，它就在标题行下面打印一行 `notes`，列出各严重级别的数量，并以确切的 `oberth attn notes --json` 读取结尾；没有任何未解决提示时，这一行不出现。

## 第二层：可选的模型分诊

在得到同意后，一份脱敏的因果数据包会发给配置好的服务商：哈希化的工作树身份、有长度限制的分支与任务文本、可选的聚焦服务名与 manifest 声明的 `depends_on` 边、诊断里的根因、漂移和循环、占用端口那类进程的种类——绝不含 PID 或命令行——以及一行有界、已脱敏路径与密钥的错误行。原生分诊每个作业最多独立评估三条最高严重度的合格 note；`partial` 监听覆盖下仍会对权威的运行退出类失败分诊，但会跳过依赖监听表的 finding，直到观测恢复完整。

| 模式 | 分诊可以额外给出什么 |
| --- | --- |
| `strict` | 只有事实和证据，不给行动建议 |
| `assist` | 紧急度、`needs_human`、`task_relevant`、有界摘要，以及一条固定的推荐选项 |
| `reconcile` | 同上，并在所有安全门都成立时给出 `auto_reconcile_eligible` |

`reconcile` 只把提示标成可本地重启，而且必须同时满足：推荐的安全等级是 `local_restart`、`needs_human` 不超过 0.25、置信度不低于 0.80、服务不在崩溃循环里、端口没有被外部进程占着。被标记仍然不是动作：这条路径不会杀不是 oberth 启动的进程，不会写清单，也不会扩大授权。

## 先查看，再决定是否启用

下面两条命令只读本地状态，都不会连接服务商。

```sh
oberth attn status
oberth attn assess --dry-run
```

`status` 报告实际生效的配置和同意状态，不显示密钥。它的首行把模型分诊的同意与项目里已提交的 hook 接线分开说，避免把「on」读成「这个项目里的助手会收到发现」。`assess --dry-run` 打印将要发送的那份脱敏请求，你可以据此决定运行信息到底要不要离开本机。有脱敏不等于可以不读自己的任务文本。

`on` 和 doctor 里通过的那一行只说明允许评估，并不表示已有会话在观测、发现已经回到你的编程助手，也不表示有人同意那些建议。`oberth attn status` 把这些分开报告：近期有活动时的上次评估状态、`.claude/settings.json`、`.codex/hooks.json` 或 `oberth init-hooks` 是否启用了 oberth 的 hooks、以及这个工作树的提示中有多少条已交付、多少条尚未交付。`--quality` 把同一本账用普通文本写出来。模型调用次数和缓存命中都不能证明 Attention 帮上了忙。

## 配置和同意是两步

`oberth attn config` 是唯一写凭据的动词，它不是同意。在终端无参数运行，它用方向键依次问服务商、模型、密钥，每个列表末尾都有自定义行，目录没有收录的端点或模型也能配。preset 只填一个约定，不是限制。

| 预设 | 协议 | 端点 |
| --- | --- | --- |
| `openrouter` | `decisions` | `https://openrouter.ai/api/alpha/decisions` |
| `typesafe` | `decisions` | `https://api.typesafe.ai/v1/systemone` |
| `openai` | `openai_chat` | 服务商的 chat completions 端点 |
| `anthropic` | `anthropic` | 服务商的 messages 端点 |
| `ollama` | `openai_chat` | 回环地址 `http://127.0.0.1:11434/v1/chat/completions` |

`--protocol`（或 `BERTH_ATTN_PROTOCOL`）选择协议，默认是 `decisions`。远程端点仍然需要密钥，没有密钥的答案是 `no_key`。Ollama 预设是例外：回环端点不需要密钥，并报告 `key_source: "loopback"`，本地模型因此不用在任何地方存放密钥。

```sh
oberth attn config
oberth attn on
```

`config` 发一次合成探测，只有探测成功才写 `attn.json`；失败时已有配置保持不变。探测请求的就是原生分诊所用的多选决策——`next_option`、每个候选选项的概率和置信度——所以答不了这套结构的服务商会在密钥落盘之前就失败；`oberth attn test` 发的也是同一个请求。探测不含工作树信息，但仍会连接服务商，也可能产生费用。随后 `on` 翻转唯一的同意布尔值；模式取自 `config` 与 `on` 上的 `--mode`（或 `BERTH_ATTN_MODE`），默认 `assist`。`BERTH_ATTN_KEY`、`BERTH_ATTN_ENDPOINT` 和 `BERTH_ATTN_MODEL` 只提供字段，永远不表示同意。显式的进程级开关 `BERTH_ATTN=1` 与持久化 `enabled` 的优先级见[适配器参考](agent/attn-adapter.md#an-environment-key-is-a-secret-not-consent)。

不要把密钥放进命令参数、Git、任务上下文 JSON、服务日志或反馈里。无人值守配置请读 `attn config --help` 中的标准输入与环境变量形式，不要把密钥复制进 shell 历史。模型名或端点预设只是填写便利，不保证你的账号有访问权。

## 哪些信息可能离开本机

符合条件的请求只带第二层列出的那些字段，别的一概没有：没有完整日志、没有环境变量的值、没有密钥、没有无关工作树，也没有端口占用者的身份。`include_error_line` 默认为真，会发送一行脱敏错误；在 `attn.json` 里设为 false 就完全抑制错误行。请检查实际的 dry-run 输出，不要凭想象举例判断。

任务上下文必须授权固定选项词表中的一个子集。提示里的选项只是候选，不是授权；模型返回值只有落在词表内才会被接受——它不能生成 shell 命令，也不能扩大权限范围。涉及副作用的建议仍要由人决定。

## Agent hooks（`oberth init-hooks` 与 `oberth hook`）

用 `oberth init-hooks`（按 agent 与作用域）安装接线。宿主机只调用 `oberth hook post-tool` 与 `oberth hook stop`——不再使用旧版 `agent claude-hook` / `codex-hook` 子命令，也没有 `--lease`。

`PostToolUse` 调用 `oberth hook post-tool`：读取本工作树的 notes 文件，按宿主格式输出中途上下文（Claude 为至多 500 字符 `additionalContext` 的 `hookSpecificOutput`），每个 fact 签名与每次结构化可执行分诊变更（`needs_human >= 0.5`、`auto_reconcile_eligible` 或 `next_option`；仅摘要改写不会重复交付）各交付一次。中途交付会推迟低相关分诊（`task_relevant < 0.35`）且非 critical、非 `human_decision`、非 `needs_human >= 0.5`、非 `auto_reconcile_eligible` 的 note，并在异步分诊进行中对尚未分诊的非 critical、非 `human_decision` note 做短时有界暂缓（超过截止时间后自动放行，绝不阻塞事实交付）。hook 中的文件路径、manifest 声明的服务 `cwd` / `sources` / `prepare_inputs`（根目录 `cwd: .` 不会兜底匹配全仓文件）以及带服务范围的 MCP 工具调用会更新短时工作树聚焦（仅记录声明的服务名），供原生分诊使用——焦点变更时会重新分诊未关闭的 note，并在 `assist` 模式下对带焦点的陈旧 drift 进行分诊；原始文件路径绝不离开本机，开启模型分诊后仅映射出的服务名会随脱敏数据包发送。`Stop` 调用 `oberth hook stop`：当 critical/high、人为决策、可 reconcile 或 `needs_human >= 0.5` 的 note 仍未交付时，可返回宿主格式的阻止决策（会话结束前绝不因中途暂缓而丢弃未分诊的 high 告警）。在 `OBERTH_HOOK_MODE=edit`（以及旧别名 `OBERTH_CLAUDE_TASK_MODE` / `OBERTH_CODEX_TASK_MODE=edit`）、工具本身是 Oberth、或工作树既无 manifest 也无 notes 文件时，两条命令都保持沉默。

工作树有 manifest 但 notes 文件尚无 `world_revision` 时，首次 hook 事件可能向**已在运行**的 Runtime Service 登记 manifest（绝不 autostart）。`oberth attn status` 从可提交的项目文件与 `oberth init-hooks` 判断 hooks 是否接线，并从 notes 存储统计已交付条数——不再扫描 lease 目录。安装与 hook 合同见 [Agent attention hooks](cli/handoff.zh.md#agent-attention-hooks)。

## 失败不代表可以越权继续

缺密钥、拒绝请求、限流、网络故障、超时（含 HTTP 524 源站读超时）、答复格式错误或修订过期，都不会妨碍只读事实这条路径，助手可以说明缺少建议的原因，必要时直接问人。分诊跑在一个小的异步池上：两个 worker、按工作树合并、按工作树最小分诊间隔与有界签名缓存（让短时抖动复用近期分诊结果而不再突发调用模型）、对过期修订做比较交换；连续三次传输失败后熔断 60 秒，之后每个冷却窗口最多放行一次半开探测，探测失败则按指数退避拉长冷却（最长八分钟），避免所有 worker 成批重试。修订已经变化的提示不会被更旧的答案覆盖。每次原生分诊还会往本地质量账本追加一条评估记录——成功时是状态，无法答复时是固定原因——因此 `oberth attn status --quality` 会把内置引擎和适配器评估按同一套账统计，并按固定原因码汇总 `unavailable_reasons`；这本账只留在本机。

概率没有经过校准的保证，也不是安全承诺。事件连接只安排符合条件的事实读取，不是全局监听器，也不保证每个事件都调用模型。实现、固定原因码与质量记录见[适配器参考](agent/attn-adapter.md)。

## 关闭

下面两条是不同选择：第一条关闭分诊，第二条同时忘记已保存的密钥。它们都不会连接服务商。

```sh
oberth attn off
oberth attn off --forget
```

关闭分诊会保留确定性提示和它们依据的运行事实，也不改变任何服务启停。本地质量记录不会自动上传；准备分享前，先看适配器参考中的内容范围。
