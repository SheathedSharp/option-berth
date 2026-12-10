<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="brand/option-berth-lockup-dark.svg"><img src="brand/option-berth-lockup-light.svg" alt="option-berth" width="420"></picture></p>

# option-berth

[English](README.md) | 中文

同时打开两个 Git 分支跑一整套本地服务，或者把一个工作树交给编程助手并行开发，环境很快就会失控。不同工作树的端口互相撞车，一个上游进程退出引发五个下游健康检查连环飘红，甚至某个服务悄悄跑着三次修改前的旧代码，而人和助手只能在几个终端里翻日志、猜端口。

`oberth` 为每个 Git 工作树提供独立的本地运行层。你把当前分支需要的服务写进 `oberth.yaml`，`oberth` 负责按依赖顺序启停、隔离端口分配、持续观测进程与健康状态，并把级联故障收敛成唯一根因。人和编程助手调用同一套命令，读到的永远是同一份经过验证的运行时事实。

## 几分钟跑通一套服务

在 macOS 或 Linux 上安装 `oberth` 二进制：

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

Windows PowerShell 安装、手动下载归档、SHA256 校验、版本固定与卸载步骤见[安装说明](docs/install.zh.md)。完整的服务生命周期验收覆盖 macOS 与 Linux，Windows 提供原生构建与冒烟验证。

如果想只用 Python 3 标准库走通完整示例，直接跟着[快速开始](docs/quickstart.zh.md)操作。在任何已经审阅 `oberth.yaml` 的项目目录里，日常开发只需要四条命令：

```sh
oberth up --wait
oberth status --json
oberth logs api --once
oberth down
```

`oberth up --wait` 按依赖顺序启动声明的服务，并在就绪条件真正满足后返回。`oberth status` 将进程存活、端口监听与应用健康三项事实分开呈现，观测不到时直接标明 `unknown`。`oberth logs api --once` 一步定位该服务的日志与首条报错，`oberth down` 则精准停止当前工作树所属的服务。把示例中的 `api` 换成你清单里的服务名即可，完整模型与职责边界见[产品说明](docs/product.zh.md)。

## 把级联故障收敛成一个根因

当认证或数据库服务异常退出时，下游 API 和网关往往同时报错。`oberth runtime inspect` 会把当前工作树的全部运行事实整理成一份 `oberth.runtime.world/v1` 文档，并生成基于内容的确定性版本号：

```sh
oberth runtime inspect --json
```

这份快照会明确标出观测覆盖度 `coverage`（`observable`、`partial` 或 `blind`）、工作树整体 `health`，以及每个服务的 `state`（如 `ready`、`crash_loop`、`port_conflict`、`blocked_by_dep`）、`drifts` 与脱敏后的 `first_error`。一旦出现故障，`diagnosis` 会把下游噪音合并，直接给出带证据的 `root_causes`，以及按安全等级排序的 `next_actions`（`read_only`、`local_restart` 或 `human_decision`）。`oberth status` 与 `oberth status --brief` 内嵌同一份 `diagnosis` 字段，脚本和编程助手共享同一契约。

## 用 Attention 及时发现运行漂移

在你专心改代码或跑测试时，`oberth attn notes` 会基于 Runtime World 在本地持续派生当前工作树的运行提示，并以仅本人可读的权限保存在 `BERTH_HOME` 下，全程本地运行，无需密钥或联网：

```sh
oberth attn notes
oberth attn on
```

如果希望叠加模型分诊，或者在编程助手会话中途自动收到关键告警，可以显式执行 `oberth attn on`，按需选择 `strict`、`assist` 或 `reconcile` 模式。即使在 `reconcile` 模式下，可自动恢复的范围也严格限定在当前工作树归属的声明服务内。授权机制与外发边界详见 [Attention 说明](docs/attention.zh.md)。

## 延伸阅读

| 场景 | 文档 |
| --- | --- |
| 同时并行运行多个 Git 分支 | [多工作树指南](docs/worktrees.zh.md) |
| 了解后台 Runtime Service 的生命周期 | [Runtime Service](docs/runtime-service.zh.md) |
| 排查启动失败、端口冲突或观测受限 | [常见问题](docs/troubleshooting.zh.md) |
| 接入 Claude Code、Codex、Cursor 或 Conductor | [工具接入](docs/integrations.zh.md)、[编程助手 skill](https://github.com/SheathedSharp/option-berth-skill) |
| 使用内置 MCP 服务器（`oberth mcp`） | [MCP](docs/mcp.zh.md) |
| 配置 Attention 分诊策略与钩子 | [Attention](docs/attention.zh.md) |
| 在会话之间留下结构化交接记录 | [工作记录](docs/workplace.zh.md) |
| 查阅命令参数、JSON 字段、RPC 与清单规范 | [接口参考](docs/cli.zh.md) |

更多专题请浏览[文档总览](docs/index.zh.md)，或访问[产品官网](https://oberth.zayju.de/)。

## 参与开发

提交代码前请先阅读 [AGENTS.md](AGENTS.md) 与[开发指南](docs/agent/develop.md)，再对照[架构边界](docs/agent/architecture.md)和[验证范围](docs/agent/validation.md)运行对应检查。所有测试都在隔离的临时 `HOME` 与 `BERTH_HOME` 目录中执行，不会影响你的日常服务状态。版本发布与打包流程以[发布流程](docs/agent/releasing.md)为准。

## 许可与来源

本项目代码基于 [MIT 许可](LICENSE)开源。内置及第三方组件的原始许可与说明见 [third_party/README.md](third_party/README.md) 与[第三方源码说明](docs/third-party.zh.md)。文中提及的外部工具名称仅用于说明兼容性。
