# MCP：内置 stdio 服务器（v5）

[English](mcp.md) | 中文

`oberth mcp` 是 Option-Berth v5 面向编程助手的 Model Context Protocol 入口。它只暴露固定的 **三个事务原语**（`berth_sense`、`berth_apply`、`berth_verify`），`tools/list` 全量 schema 严格控制在 **1.5 KB 以内**。所有调用经单写者 Berth Kernel 路由（在 `BERTH_NO_KERNEL=1` 或受限沙箱下透明回退到本地进程内执行）。

助手操作规则保留在 `<1.5 KB` 的[内置 skill](../skills/option-berth/SKILL.md)中；跨 worktree 物理越界护盾与现有 `oberth.yaml` 改动确认由 [Agent hooks](attention.zh.md#agent-hooks) 提供。生成的工具 schema 位于 [engine/docs/schema/mcp.schema.json](../engine/docs/schema/mcp.schema.json)。

## MCP 与 CLI 的职责分工

两套入口共用同一份 `BerthGraph` 编译器、CoW 状态引擎与 Berth Kernel：

| 任务场景 | 推荐入口 | 原因 |
| --- | --- | --- |
| 编程助手日常闭环：感知拓扑/首错、启停/分叉/回滚泊位、单次校验 | **MCP**（`berth_sense`、`berth_apply`、`berth_verify`） | 工具目录小于 1.5 KB、崩溃首错内联、`since_revision` 零拷贝跳过、无 shell 转义 |
| 人类终端操作：实时 SSE 事件流、日志查看、钩子配置 | **CLI**（`oberth sense`、`oberth up`、`oberth watch`、`oberth logs`、`oberth hooks`） | 面向终端阅读与交互控制设计 |
| 显式 CoW 状态分支、内核运维与环境自检 | **CLI**（`oberth state`、`oberth kernel`、`oberth doctor`） | 保持助手 MCP 工具面极简且事务化 |

## 入口与参数

仅 stdio 传输：**stdout 为按行分隔的 JSON-RPC**；诊断信息仅输出到 **stderr**。

```sh
oberth mcp [--worktree <path>] [--read-only]
oberth mcp config --target <generic|claude|codex|cursor> [--worktree <path>] [--read-only]
```

| 参数 | 作用 |
| --- | --- |
| `--worktree <path>` | 在工具调用省略 `worktree` 时固定默认 checkout 根目录（绝对路径）。 |
| `--read-only` | 仅注册 `berth_sense` 与 `berth_verify`；隐藏并拒绝 `berth_apply`。 |

## 工具

| 工具 | 作用 | 关键参数 | Annotation 提示 |
| --- | --- | --- | --- |
| `berth_sense` | 零配置拓扑、实时/崩溃节点及内联 `first_error`、`port_conflicts`、`state_units` 与 `coverage` | `worktree`（绝对路径或唯一短目录名/slug/分支/`wt_*`）、`all=true`（列出全部 worktree）、`since_revision`（未变时跳过载荷） | readOnly、幂等、非破坏性 |
| `berth_apply` | 泊位事务生命周期：自动端口重映射、Compose 仓库外虚拟化、CoW 状态与受护 SQLite、以及 `*.localhost` 反代路由 | `action`（`up`、`fork`、`restart`、`checkpoint`、`reset`、`down`）、`only`、`borrow_deps`、`parent`、`ephemeral`、`checkpoint`、`build`、`force`、`wait`、`name`/`cmd`/`port` | 非 readOnly、幂等 |
| `berth_verify` | 交付前单次闭环校验 | `urls`、`http_path`、`check_git_clean`、`check_siblings` | readOnly、幂等、非破坏性 |

## 资源

| URI | 内容 |
| --- | --- |
| `berth://worktrees` | 全部 Git worktree 与活跃泊位清单（JSON）。 |
| `berth://berth/state` | 当前/固定 worktree 的规范 `BerthState` JSON（支持 `?worktree=<path>` 模板）。 |

## 工作树解析（fail-closed）

1. 工具调用上的显式 `worktree` 参数（绝对路径或可唯一匹配的已知 worktree 选择器）。
2. `oberth mcp --worktree` 固定的默认路径。
3. 客户端 `roots/list` 中**恰好一条**路径。
4. 当 `roots/list` 为空时使用进程当前工作目录。

## 客户端配置

| 步骤 | 命令 |
| --- | --- |
| 为已检测到的助手安装三事件 hooks（`PreToolUse`/`PostToolUse`/`Stop`）+ MCP + 内置 skill | `oberth hooks install --agent detected --global` |
| 仅预览 MCP 配置片段 | `oberth mcp config --target claude`（或 `codex`、`cursor`、`generic`） |

```toml
[mcp_servers.option_berth]
command = "oberth"
args = ["mcp"]
env_vars = ["BERTH_HOME", "BERTH_KERNEL_SOCKET"]
```
