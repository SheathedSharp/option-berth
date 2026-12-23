# 项目地图与架构边界

本页用于快速定位模块与理解不可违背的架构不变量；进入具体模块后继续阅读对应目录的 Layer 2 `AGENTS.md`。

## 仓库目录地图

| 路径 | 职责 | Layer 2 入口 |
|---|---|---|
| `engine/` | Go 引擎与 `oberth` CLI 主体 | [engine/AGENTS.md](../../engine/AGENTS.md) |
| `docs/` | 面向用户的中英双语产品文档与外部合同 | 见 [human-read.md](human-read.md) |
| `skills/option-berth/` | 随二进制分发的 coding-agent skill 权威源 | 由 `engine/internal/skill/bundle/` 内嵌 |
| `eval/` | Agent 基准评估套件（`platform` / `wild` / `smoke` 与盲评 Judge） | [eval/AGENTS.md](../../eval/AGENTS.md) |
| `site/` | 官网静态站生成与数据 | [site/AGENTS.md](../../site/AGENTS.md) |
| `scripts/` | 文档/技能/命名校验、发版与 feedback triage 脚本 | [scripts/AGENTS.md](../../scripts/AGENTS.md) |
| `examples/` | 示例项目与基准栈（含 `platform-bench`） | — |
| `third_party/` | 第三方固定版本源码与许可归档 | — |

## `engine/internal/` 核心模块索引

| 改动目标 | 起始包 | 局部约定 |
|---|---|---|
| CLI 命令、参数解析、JSON 输出 | `engine/internal/cmd/` | [cmd/AGENTS.md](../../engine/internal/cmd/AGENTS.md) |
| 后台 Runtime Service、RPC、会话与订阅 | `engine/internal/runtimesvc/` | [runtimesvc/AGENTS.md](../../engine/internal/runtimesvc/AGENTS.md) |
| 纯领域归约（`ReduceWorld`、就绪/代数/重启策略） | `engine/internal/runtimecore/` | — |
| 端口/进程观测、定时扫描与快照发布 | `engine/internal/ports/`、`engine/internal/scanner/` | — |
| Manifest 解析、服务归属与声明投影 | `engine/internal/groups/`、`engine/internal/servicefacts/` | — |
| 进程启停、端口预留与运行登记 | `engine/internal/runs/`、`engine/internal/killer/`、`engine/internal/claims/` | — |
| SQLite 持久化、事务与恢复 | `engine/internal/store/` | [store/AGENTS.md](../../engine/internal/store/AGENTS.md) |
| Attention 确定性笔记与可选模型评估 | `engine/internal/attn/` | [attn/AGENTS.md](../../engine/internal/attn/AGENTS.md) |
| 协同 worktree 状态分支（`fs` / `redis` / `postgres` / 外部 provider） | `engine/internal/statebranch/` | — |
| 编码助手 hooks 安装、事件规范化与确认格式化 | `engine/internal/agenthooks/` | — |
| 内嵌 skill 与 MCP 服务 | `engine/internal/skill/`、`engine/internal/mcp/` | — |

## 核心架构不变量

1. **单一事实链**：`worktree → manifest → service → run → runtime facts` 是唯一真相。Hooks 可在无清单仓库中按确定性项目声明（`compose` / `package.json` / `Procfile`）一次性免审生成初始 `oberth.yaml`，助手尝试修改或删除已有 `oberth.yaml` 时须经 `PreToolUse` 统一 diff 人工确认；`machine:`、`workspace:` 与 CLI 的 Git 操作均为只读；不另建缓存或状态源绕过失败路径。
2. **未知与失败不得伪装成成功**：取消、观测失败、不完整扫描或缺失进程身份不得判为“端口空闲”或“已就绪”；发信号成功不等于进程已退出；旧代数结果不得覆盖新快照。
3. **可选增强隔离在控制路径之外**：`internal/attn/model` 绝不得进入 `runtimesvc`、`runtimecore`、`scanner`、`groups`、`ports`、`servicefacts` 或核心控制命令的依赖闭包（由 `internal/cmd/attention_boundary_test.go` 机械强制）。无密钥或远端不可达时，核心启停与本地事实笔记仍正常工作。
4. **单写者与显式释放边界**：每个 `BERTH_HOME` 仅允许一个 Runtime Service 写者持有端点与存储租约；CLI 离线只读，不隐式拉起后台服务；锁、缓存、队列必须有明确归属与回收路径，不得用脱离管理的后台任务伪造硬超时。
5. **跨 worktree 严格隔离**：同仓库多 worktree 按路径与运行身份归属，绝不串停或误释放他人端口预留。
