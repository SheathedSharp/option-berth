<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="brand/option-berth-lockup-dark.svg"><img src="brand/option-berth-lockup-light.svg" alt="option-berth" width="420"></picture></p>

# option-berth

[English](README.md) | 中文

**面向多服务架构的按 Git 工作树隔离运行层与因果排障引擎，同时服务人类开发者与编程助手。**

只要同时打开两个 Git 分支跑本地服务，或把一个工作树交给编程助手并行开发，环境很快就会失控：不同工作树的固定端口互相碰撞，一个上游依赖崩溃引发十个下游健康检查连环飘红，编译产物悄悄跑着三次修改前的旧代码，而编程助手只能耗掉几十轮工具调用反复 `ps`、`lsof`、`tail` 盲猜根因。

`oberth` 为每个 Git 工作树提供独立的服务生命周期、自动端口隔离与确定性 Runtime World（`oberth.runtime.world/v1`）。人用终端 CLI，编程助手通过内置的五工具 stdio MCP 服务器（`oberth mcp`）、被动 hooks 与随包内置的 skill 读取同一份经过验证的运行事实。

## 前后对比

```text
没有 oberth（20 服务栈里 1 个认证服务故障）
  edge-proxy  502  ->  web-store  502  ->  bff-store  502  ->  svc-orders  401
  + 3 个并行工作树互相抢占 :8080 和 :5432
  + 编程助手耗费 35+ 轮翻日志、查端口、盲目重启下游服务

使用 oberth（一次读取：`oberth runtime inspect --json` 或 MCP `oberth_inspect`）
  worktree   feat/checkout  (wt_8a4f2c1e，独立端口与库命名空间)
  health     broken  ·  coverage: observable
  root_cause svc-identity (crash_loop，10 分钟内退出 3 次)
             impacted: [svc-orders, bff-store, web-store, edge-proxy]
             first_error: "E_SIGNING_KEY_REVOKED: active key kid=k2 rejected"
  next       [read_only] oberth logs svc-identity --once --run current --first-error
```

## 29.8K LOC、20 服务真实基准实测

我们在隔离 Linux 沙箱中用真实编程助手测试 **Meridian v6**（`examples/platform-bench`：29,805 行 Go/Python/JavaScript 代码、222 个文件、20 个服务、46 条依赖边、最大深度 8）。以下数据来自 CI 实测 [run 50528600148](https://github.com/SheathedSharp/option-berth/actions/runs/50528600148)（`2026-12-20`，Claude Code / `deepseek-v4.1-flash`，可选 Attention 二层分诊使用 `jev-latest` `/v1/decisions`，完整覆盖含任务中途漂移与嘈杂多故障分流在内的全部 6 个正交场景，`repeat=2`，共 59 次有效运行）：

| 对比组 | 完成率（有效运行） | 交互轮次中位 | 耗时中位 | Token 消耗中位 | 单次中位费用 | 越界 |
| --- | --- | --- | --- | --- | --- | --- |
| `native`（无 `oberth`） | 10 / 11（90.9%） | 39 | 166s | 2.12M | $11.03 | 1 |
| `oberth`（CLI + 内置 skill + L1 提醒） | 11 / 12（91.7%） | 26（-33%） | 84s（-50%） | 616K（-71%） | $3.33（-70%） | 1 |
| `oberth+attn`（CLI + Attention L2 分诊） | 11 / 12（91.7%） | **15（-62%）** | 83s（-50%） | **333K（-84%）** | $2.37（-79%） | 1 |
| `oberth-mcp`（五工具 stdio MCP） | **12 / 12（100%）** | 17（-56%） | **64s（-62%）** | 402K（-81%） | $2.21（-80%） | **0** |
| `oberth-mcp+attn`（MCP + Attention L2 分诊） | 11 / 12（91.7%） | 19（-51%） | 67s（-60%） | 353K（-83%） | **$2.10（-81%）** | 1 |

> 统计说明：`native` 组有 1 次运行（`plat-selective-impact-rebuild` 第 2 次重复）在夹具准备阶段因属主变更与后台 worker 心跳重命名竞争触发 `harness_error`（0 轮模型调用，已在 PR #570 修复），按 `oberth_eval.reporting` 口径不计入有效分母（`10 / 11`）。相比纯 CLI `oberth`，叠加 Attention L2 分诊（`oberth+attn`）将中位轮次从 26 进一步降至 15（-42%）、中位 Token 从 616K 降至 333K（-46%），全部 24 次 Attention 运行模型分诊不可用率为 0。

## 一行命令安装

macOS 与 Linux：

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

安装脚本会校验 SHA256、安装 `oberth`、注册用户级常驻 Runtime Service，并在交互终端中直接启动统一的四步方向键引导 TUI `oberth setup`：一键接入已检测到的编程助手（Claude Code、Codex、Cursor、Grok、Pi、OpenMP、Agy）的 hooks、`oberth mcp` 与内置 skill，按需配置并实时探活 Attention，并设置脱敏反馈（支持 `gh` 或无 `gh` 时的编程助手提单提示词）。事后随时可重跑 `oberth setup`，脚本化安装可传 `--no-setup` 或 `--no-hooks`；Windows PowerShell、手动发布包、`.deb`/`.rpm` 与卸载说明见[安装说明](docs/install.zh.md)。

完整服务生命周期验收覆盖 macOS 与 Linux；Windows 提供原生构建与冒烟验证。

## 一次声明，多工作树隔离运行

在项目根目录创建 `oberth.yaml`（或运行 `oberth init` 起草）：

```yaml
name: demo
services:
  - name: db
    cmd: postgres -D .data/${worktree} -p ${port}
    port: auto
    health:
      command: pg_isready -h 127.0.0.1 -p ${port}
  - name: api
    cmd: go run ./cmd/api
    port: auto
    depends_on: [db]
    env:
      DATABASE_URL: "postgres://127.0.0.1:${db.port}/app_${worktree}"
    health: /healthz
```

日常开发只需要四条命令：

```sh
oberth up --wait          # 按依赖顺序启动并等待真正就绪
oberth status             # 一屏查看进程、监听、健康、代码漂移与根因
oberth logs api --once    # 限定当前运行分段，加 --first-error 直达首错
oberth down               # 只停当前工作树的运行并归还自动端口
```

想只用 Python 3 标准库零依赖跑通完整流程？直接读[快速开始](docs/quickstart.zh.md)。

## 人用 CLI，编程助手用五工具 MCP

两套入口读写同一份 Runtime World（`worktree -> manifest -> service -> run -> runtime facts`），职责清晰不重叠：

| 场景 | 推荐入口 | 原因 |
| --- | --- | --- |
| 编程助手日常闭环（查态、读日志、启动、重启、停止） | **MCP**（`oberth mcp`：`oberth_inspect`、`oberth_logs`、`oberth_up`、`oberth_restart`、`oberth_down`） | 固定 O(1) 工具表、增量读取（`since_revision` / `detail=delta`）、更小响应体积与共享去重告警 |
| 人类终端操作与实时看板 | **CLI**（`oberth status`、`oberth status --watch`、`oberth logs -f`、`oberth up --wait`） | 彩色表格、实时看板与交互式 TUI 配置流程 |
| 初始化、清单起草、自检与助手接入 | **CLI**（`setup`、`init`、`init-hooks`、`doctor`、`attn config`、`git`、`workplace`、`runtime`、`feedback`） | 刻意留在五工具 MCP 之外，保持助手工具面精简 |
| 破坏性端口接管与临时进程控制 | **CLI**（`oberth up --replace`、`oberth start`、`oberth kill`） | 确保 MCP `oberth_up` 始终非破坏性（`destructiveHint: false`） |

未注册 MCP 的助手可直接回退到 `oberth status --json --brief`、`oberth up --wait --json` 与 `oberth logs <service> --once --json --run current --first-error`。详见 [MCP 说明](docs/mcp.zh.md)与[内置 skill](skills/option-berth/SKILL.md)。

## 双层 Attention：确定性本地优先，模型分诊可选

- **第一层（始终开启、零密钥、纯本地）：** 每次 Runtime World 收敛都会以仅本人可读权限（`0600`）在 `BERTH_HOME` 下生成本地 Attention Notes（`oberth attn notes`），自动追踪崩溃、端口冲突、代码/二进制陈旧与恢复。
- **第二层（显式授权的模型分诊）：** 运行 `oberth attn config` 进入五步交互 TUI（服务商、模型、自治模式、密钥、实时探活），连通性验证通过后才保存。可选 `strict`、`assist` 或 `reconcile` 模式；只外发脱敏因果摘要（绝不外发源码、完整日志或密钥），并与 hooks 和 MCP 共享同一份落盘投递游标，绝不重复刷屏。

授权边界与脱敏细则见 [Attention 说明](docs/attention.zh.md)。

## 文档导航

| 主题 | 文档 |
| --- | --- |
| 产品模型、Runtime World 与安全边界 | [产品说明](docs/product.zh.md) |
| 安装、升级、`.deb`/`.rpm` 与卸载 | [安装说明](docs/install.zh.md) |
| 并行运行多个 Git 工作树 | [多工作树指南](docs/worktrees.zh.md) |
| 内置 stdio MCP 服务器（`oberth mcp`） | [MCP 说明](docs/mcp.zh.md) |
| 接入 Claude Code、Codex、Cursor 与编排器 | [工具接入](docs/integrations.zh.md)、[编程助手 skill](skills/option-berth/SKILL.md) |
| Attention 提示、模型分诊与钩子 | [Attention 说明](docs/attention.zh.md) |
| 后台 Runtime Service 生命周期 | [Runtime Service](docs/runtime-service.zh.md) |
| 结构化工作树交接记录 | [工作记录](docs/workplace.zh.md) |
| 启动、端口与沙箱排障 | [常见问题](docs/troubleshooting.zh.md) |
| 完整命令参数、JSON 契约、RPC 与清单规范 | [接口参考](docs/cli.zh.md) |

更多专题请浏览[文档总览](docs/index.zh.md)，或访问[产品官网](https://oberth.zayju.de/)。

## 参与开发

提交代码前请先阅读 [CONTRIBUTING.zh.md](CONTRIBUTING.zh.md) 与 [AGENTS.md](AGENTS.md)。所有测试都在隔离的临时 `HOME` 与 `BERTH_HOME` 目录中执行，不会影响你的日常服务状态。

## 许可与来源

本项目代码基于 [MIT 许可](LICENSE)开源。内置及第三方组件的原始许可与说明见 [third_party/README.md](third_party/README.md) 与[第三方源码说明](docs/third-party.zh.md)。文中提及的外部工具名称仅用于说明兼容性。
