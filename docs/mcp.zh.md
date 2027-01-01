# MCP：内置 stdio 服务器

[English](mcp.md) | 中文

`oberth mcp` 是面向编程助手的 Model Context Protocol 入口。它与 `oberth --json` 及 CLI 事实命令共用同一条 **worktree → manifest → service → run → runtime facts** 链：一份归约后的 world、一个 revision，不另建运行态缓存。服务器只暴露固定的 **五个工具**（`tools/list` 为 O(1)），不扩展工具目录、prompt 或临时 shell。

助手的操作规则（何时先 inspect 再改动、清单边界与内置 Attention 行为）仍在[内置 skill](../skills/option-berth/SKILL.md)与[清单合同](cli/declaration.zh.md)；MCP 只承载事实与有界变更。若要在宿主会话里被动投递 Attention、获取无清单只读引导并守住清单变更 diff 确认，请用 [Agent hooks](attention.zh.md#agent-hooks)。工具名、入参形状与 annotation 提示亦见于生成 schema [engine/docs/schema/mcp.schema.json](../engine/docs/schema/mcp.schema.json)。

## MCP 与 CLI 的职责分工

两套入口读写同一份 Runtime World。按任务场景选择入口，不必重复配置两套心智：

| 任务场景 | 推荐入口 | 原因 |
| --- | --- | --- |
| 编程助手日常闭环：查运行态、读首错日志、启动/重启/停止服务 | **MCP**（`oberth_inspect`、`oberth_logs`、`oberth_up`、`oberth_restart`、`oberth_down`） | 支持增量投影（`detail=delta`、`since_revision`）、O(1) 工具表、无 shell 转义开销，并自带共享去重的 Attention 告警 |
| 人类终端操作：彩色表格、实时跟随日志/事件、交互式 TUI 配置 | **CLI**（`oberth status`、`oberth logs -f`、`oberth hooks`） | 面向终端阅读与交互式确认设计 |
| 清单起草、状态分支、自检、钩子接入、后台宿主运维 | **CLI**（`init`、`state`、`doctor`、`hooks`、`runtime`、`config`、`feedback`） | 刻意留在五工具 MCP 目录之外，保持助手工具面固定精简 |
| 接管未托管端口占用（`--replace`）与临时进程控制（`start`、`kill`） | **CLI**（`oberth up --replace`、`oberth start`、`oberth kill`） | 保证 MCP 的 `oberth_up` 始终非破坏性（`destructiveHint: false`） |
| 未注册 MCP 的助手，或 CI 与编排器 shell 钩子 | **CLI `--json`**（`oberth status --json --brief`、`oberth up --wait --json`） | 通过标准输出 JSON 提供完全一致的 Runtime World 事实与错误码 |

## 入口与参数

仅 stdio 传输：**stdout 为按行分隔的 JSON-RPC**；诊断与内部错误只写 **stderr**（stdout 不混入人类可读输出）。

```sh
oberth mcp [--worktree <path>] [--read-only]
oberth mcp --print-config[=generic|claude|codex|cursor] [--worktree <path>] [--read-only]
```

| 参数 | 作用 |
| --- | --- |
| `--worktree <path>` | 在工具调用未带 `worktree` 时固定默认 checkout 根（绝对路径）。 |
| `--read-only` | 只注册 `oberth_inspect` 与 `oberth_logs`；变更类工具不列出且调用会被拒绝。 |
| `--print-config` | 打印供审阅的客户端片段后退出。目标：`generic`、`claude`、`codex`、`cursor`（仅写 `--print-config` 时默认为 `generic`）。不改写磁盘。 |

一步安装支持的编程助手的 hooks、MCP 注册与内置 skill：`oberth hooks`（见 [Agent hooks](attention.zh.md#agent-hooks)）。仅在 Codex 上注册 MCP、不装 hooks：`oberth hooks install --agent codex --mcp-only`。

## 工具

| 工具 | 作用 | `detail` / `since_revision` | Annotation 提示 |
| --- | --- | --- | --- |
| `oberth_inspect` | 运行 world、诊断、工作树列表，或无清单目录实时事实 | `scope`：`worktree`（默认）或 `worktrees`（合并只读 `git worktree list`、账本记录与外部容器）。`worktree` 支持绝对路径或唯一短目录名、分支名、group 名、`wt_*` 身份。`detail`：`compact`（默认）、`delta` 或 `full`。`since_revision`：revision 未变时可省略正文；配合 `detail=delta` 时默认相对本会话基线输出 `changed_services`。检测到 Compose 项目时始终附加只读 `external_containers`（含运行中与已退出容器）、`port_conflicts` 与 `compose_hazards`，并将异常容器与端口碰撞合入 `health` 与 `diagnosis`；无 `oberth.yaml` 的目录直接返回真实观测，不再报 `not_found`。 | readOnly、幂等、非破坏性、封闭 world |
| `oberth_logs` | 读取有界的服务或本工作树 Compose 容器日志 | `mode`：`first_error`（默认）或 `tail`；`run`：`current`、`previous` 或 `run_id`。当 `run=current` 未命中受管 run 时，自动按只读方式读取本工作树匹配的 Compose 容器日志（`source: "docker:<name>"`）。 | readOnly、幂等、非破坏性、封闭 world |
| `oberth_up` | 启动声明的服务 | 用 `blueprint=true` 启动[已绑定版本](cli/declaration.zh.md#oberth-blueprint)，从 MCP 进程环境解析密钥。默认与 `oberth up` 相同（默认 `wait=true`，以及 `wait_timeout`、`no_deps`、`allow_outside_home`）。刻意不包含 `--replace` 以保持 `oberth_up` 非破坏性；确认 `port_holder` 后如需接管端口，改用 CLI `oberth up --replace`。 | 非 readOnly、非破坏性、幂等、封闭 world |
| `oberth_restart` | 重启服务或单次 run | `services`、`all` 或 `run_id`（互斥组合由服务器校验）。 | 非 readOnly、**破坏性**、非幂等、封闭 world |
| `oberth_down` | 停止某工作树下全部服务 | `worktree` 或 `identity`（互斥）。 | 非 readOnly、**破坏性**、幂等、封闭 world |

成功结果在 `structuredContent` 中返回结构化 JSON（并带紧凑文本镜像）。错误在适用时使用与 CLI `--json` 相同的 `error.code` / `message` / `hint` 词汇。

`oberth_inspect` 在 `services[].blueprint` 中返回与 [CLI](cli/json.zh.md) 一致的绑定比较。服务即使仍然就绪，也可能报告 `blueprint_stale` 或 `blueprint_unknown`。请先用 `oberth blueprint show --json` 核对当前选择。没有对应服务行时，可按 `run_id` 在 `blueprint_runs` 中查找绑定比较。`blueprint_unobserved` 表示绑定一致但无法确认就绪。仅代际变化也会更新 `revision`，并在 `detail=delta` 中标记该服务。

## 资源

只读 MCP 资源（含变更通知）仅限：

| URI | 内容 |
| --- | --- |
| `oberth://worktrees` | 已知工作树行（JSON）。 |
| `oberth://worktree/{identity}/world` | 某一稳定 identity 的完整 `oberth.runtime.world/v1` JSON。 |

没有面向 Attention notes 的 MCP 资源；未关闭 note 的数量与随路告警来自 inspect 与变更工具上的 live notes 文档（见下节）。

## 进度与随路告警

客户端在 `tools/call` 上提供 `progressToken` 时，`oberth_up` 与 `oberth_restart` 在等待就绪过程中发送 `notifications/progress`。无 token 则不发送进度通知。

每次成功的 `oberth_inspect`、`oberth_logs`、`oberth_up`、`oberth_restart` 或 `oberth_down` 之后，结果可带 `alerts` 数组：与 `oberth status` 及 hooks 同源的内置本地 Attention 紧凑告警行。告警按发现签名去重（而非按 world revision 重复推送），并在磁盘上与 `PostToolUse` hooks 共享投递游标，因此同时启用 hooks 与 MCP 不会把同一条告警推送两次。非聚焦机械过时与 `attention.mute_services` 匹配项在中途保持安静，级联严重故障、焦点服务故障、`attention.always_alert` 服务与安全类 `human_decision` 仍立即投递。告警仅供助手感知，不批准变更，也不绕过清单变更的 diff 确认。

## 工作树解析（fail-closed）

需要 checkout 的工具按以下顺序解析：

1. 工具调用上的显式 `worktree` 参数。
2. `oberth mcp --worktree` 的服务器固定路径。
3. 客户端 `roots/list` 中**恰好一条**路径（file URI）。
4. 自服务器进程当前工作目录向上查找 `oberth.yaml` 或 `.oberth.yaml` 所在目录——**仅当 `roots/list` 为空**，且绝不停在 `$HOME` 或 `/`。

存在多个 MCP 根且未显式传入 `worktree` 时，服务器返回 `invalid_params`（歧义）。可用 `oberth_inspect` 且 `scope=worktrees` 列出已知 checkout。

## 客户端配置

| 步骤 | 命令 |
| --- | --- |
| 为检测到的助手安装 hooks + MCP + 内置 skill | `oberth hooks` |
| 仅审阅片段 | `oberth mcp --print-config=claude`（或 `codex`、`cursor`、`generic`） |
| Codex 仅 MCP、无 hooks | `oberth hooks install --mcp-only --agent codex` |

Codex 的 `--print-config=codex`（及 `oberth hooks`）生成的启动片段必须透传 runtime service 发现环境：

```toml
[mcp_servers.option_berth]
command = "oberth"
args = ["mcp"]
env_vars = ["BERTH_HOME", "BERTH_RUNTIME_SERVICE_SOCKET"]
```

固定 checkout 时在 `args` 中加入带**绝对**路径的 `--worktree`。`mcp_config` 检查会校验这些文件（见下）。

## 客户端边界

- **Claude Code Tool Search：** 使用 MCP 时，五个工具在首轮直接可见效果最好。Claude Code 的延迟工具搜索可能会先隐藏 MCP 工具；若希望五个工具开局立即可调用、不经延迟发现，可设置 `ENABLE_TOOL_SEARCH=false`。
- **Codex 在第三方 Responses 网关上的 hooks 兼容：** `oberth mcp` 在 Codex 上通过 stdio 稳定工作，并可在无 hooks 情况下随工具结果附带 Attention 告警。部分第三方 OpenAI 兼容 Responses 网关会拒绝 Codex `PostToolUse` hook 注入的 `additionalContext` 并返回 HTTP 400（`code: 11148`，工具调用与结果不匹配）。遇到此类网关时，运行 `oberth hooks install --agent codex --mcp-only` 仅注册 `oberth mcp`、不装 hooks 即可。

MCP 不替代提供商登录、权限或原生 hook 投递；不写清单、不安装 skill、不维护第二份工作树账本。

## Doctor `mcp_config`

在有 `oberth.yaml` 的项目目录下，`oberth doctor --only mcp_config` 检查项目 MCP 配置（`.mcp.json`、`.cursor/mcp.json`、`.codex/config.toml`）；项目未注册 oberth 时再查看用户级 Claude/Cursor/Codex 文件。已注册且格式正确的 `oberth mcp` 启动器为 `ok`；JSON/TOML、缺少 `mcp` 子命令、缺少 `env_vars` 或 `--worktree` 路径问题为 `warn`；未注册 oberth 的 MCP 文件为 `skip`（仅用 CLI 仍合法）。修复指引指向 `oberth hooks` 或 `oberth mcp --print-config`。

```sh
oberth doctor --only mcp_config
```
