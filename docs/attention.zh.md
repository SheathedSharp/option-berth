# 内置 Attention 与 Agent hooks

[English](attention.md) | 中文

Attention 是 `oberth` 的默认内置能力，零密钥、不联网，也不需要配置任何外部模型。每次 Runtime World 收敛都会在本机写入确定性提示，被动式编程助手 hooks 负责去重投递这些提示、在缺少 `oberth.yaml` 时给出只读接入引导，并守住已有 `oberth.yaml` 的变更 diff 确认。Attention 从不决定进程真相、不执行服务命令、不修复服务，也不扩大任何权限。

## 确定性本地提示

每次 Runtime World 收敛都会以仅本人可读权限（`0600`）、原子改名与跨进程文件锁更新 `BERTH_HOME/attention/notes/<worktree_id>.json`。hooks、`oberth mcp` 与 CLI 读取的是同一份落盘提示。

- **固定生命周期：** 每条提示按 `open`、`delivered`、`resolved` 或 `suppressed` 流转，工作树恢复健康后自动解决。
- **落盘前本地脱敏：** 错误行与路径字符串在写入磁盘前完成本地脱敏。
- **读取入口：** `oberth status` 在 `help` 摘要行展示未解决与已解决条数，`oberth status --watch` 在存在严重提示或故障时切换告警态，`oberth worktrees` 按工作树展示 `open_alerts`，`oberth mcp` 则把未投递告警随路附带在工具结果中。

## 焦点感知降噪

Attention 在抑制无关背景噪音的同时确保真实故障不被吞没：

- **立即投递：** 级联严重故障（存在受影响下游）、当前聚焦服务的故障、安全类 `human_decision` 提示，以及清单 `attention.always_alert` 中的服务始终立即投递。
- **工作树焦点：** 文件修改、定向测试或构建命令以及指定服务范围的 MCP 调用会更新短时工作树焦点（仅记录声明服务名）。`Read`、`Grep`、`cat`、`ps` 等只读探索不会扰动焦点。
- **抑制机械过时：** 非聚焦服务的机械过时（`code_stale`、`binary_stale`、`manifest_stale`）与匹配 `attention.mute_services` 规则的服务不打断中途对话，但始终保留在 `oberth status` 中。
- **孤立叶子服务默认可见：** 默认不隐藏崩溃中的孤立叶子服务（`attention.focus_filter: false`），避免漏报通过队列、数据库或 Webhook 隐式耦合的消费者。封闭静态依赖图项目可在 `oberth.yaml` 中设置 `attention.focus_filter: true`，将中途告警收窄到当前焦点及其依赖交集。

## Agent hooks

支持的编程助手（`claude`、`codex`、`cursor`、`grok`、`pi`、`omp`、`agy`）通过 `oberth hooks` 接入。该命令幂等写入 hook 配置、注册 stdio MCP 服务器（`oberth mcp`）并同步内置 `option-berth` skill。

在交互终端直接运行 `oberth hooks` 会打开多选 TUI 勾选列表；脚本与 CI 请使用显式子命令：

```sh
oberth hooks install --agent detected --global
oberth hooks install --agent claude --dir <worktree>
oberth hooks install --agent codex --dir <worktree> --binary oberth
oberth hooks status
oberth hooks remove --agent claude --global
```

常用参数包括 `--dir <repo>`、`--global`、`--no-mcp`、`--mcp-only`、`--no-skill`、`--dry-run`、`--binary <cmd>` 与 `--json`。技能目录处的有效软链会保留，悬空软链会被替换，`hooks remove` 只删除带受管标记的目录，并完整保留用户的无关配置键、其他 hooks 与 TOML 注释。

写入 `.claude/settings.json`（或 `~/.claude/settings.json`）与 `.codex/hooks.json`（或 `~/.codex/hooks.json`）的 JSON 接入全部四类事件（`SessionStart`、`PreToolUse`、`PostToolUse`、`Stop`），每条 hook 使用 `timeout: 5`（不要传 `--lease`）；宿主协议未提供 `SessionStart` 的助手（`cursor`、`grok`、`pi`、`omp`、`agy`）接入 `PreToolUse`、`PostToolUse` 与 `Stop`：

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

### 各类 hook 事件的职责

- **`oberth hook session-start`（只读接入引导）：** 当工作树没有 `oberth.yaml` 且包含常见项目文件（`docker-compose`、`package.json`、`Procfile`、`go.mod`、`pyproject.toml` 等）时，仅注入紧凑的只读会话提示而不落盘写入任何文件——指引助手先用 `oberth_inspect`（或 `oberth status --json --brief`）查清现场，按需使用 `oberth start -d` 或在读懂仓库后自行拟写 `oberth.yaml`。若 Compose 文件存在多 worktree 冲突风险（如固定 `container_name` 或 linked worktree 固定宿主机端口），会一并提前提示。已有 `oberth.yaml` 或无项目声明文件的目录保持静默。
- **`oberth hook pre-tool`（清单变更 diff 确认）：** 保持严格只读，绝不代写 `oberth.yaml`。放行新建 `oberth.yaml` 与所有只读操作；当编程助手试图修改、覆写或删除**已存在**的 `oberth.yaml` 时，计算统一 diff 并触发宿主原生确认提示，让人在落盘前审阅精确变更。
- **`oberth hook post-tool`（去重中途告警）：** 读取当前工作树的 notes 文件并按宿主格式输出上下文（Claude 限制为至多 500 字符的 `additionalContext`）。每条提示按发现签名只投递一次，并与 `oberth mcp` 随路 `alerts` 在文件锁下共享同一份落盘投递游标，同时启用 hooks 与 MCP 绝不重复刷屏。
- **`oberth hook stop`（退出守卫）：** 从 stdin 读取 Stop JSON；当 `stop_hook_active` 为 true 或 `loop_count > 0` 时保持沉默；仅当严重或高危提示、或 `human_decision` 提示仍未投递且通过焦点过滤策略时，返回带有限原因的 `decision: "block"`。

### 静默边界与自检

- 纯编辑会话可设置 `OBERTH_HOOK_MODE=edit` 让 hooks 保持静默。
- 被调用工具本身是 `oberth`，或工作树既无清单也无 notes 文件时，`post-tool` 与 `stop` 保持静默。
- hooks 绝不自动拉起 Runtime Service。当工作树已有清单但 notes 文件尚无 `world_revision` 时，首次 hook 事件可在 200ms 拨号内向已在运行的 Runtime Service 登记清单。
- `oberth doctor --only claude_hooks` 与 `oberth doctor --only codex_hooks` 检查项目级与用户级 hook 配置，缺失时指向 `oberth hooks install`。
- Codex 的 linked Git worktree 请在主 checkout 上安装 hooks，并保留空的 `<linked>/.codex/` 目录以便 Codex 发现它们。若第三方 Responses 网关拒绝 Codex `PostToolUse` 注入上下文，运行 `oberth hooks install --agent codex --mcp-only` 仅保留 MCP。
