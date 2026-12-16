# AGENTS.md

本仓库（`option-berth` / `oberth`）给 coding agent 的根入口，遵循渐进式披露。

## 通用原则

1. **第一性原理**：先查真实代码与运行事实，再拆解问题和规划；不基于猜测设计，不叠补丁掩盖错误前提。
2. **用户体验优先**：设计取舍以**用户体验（UX）优雅简洁**为第一前提，其次才是系统健壮性与可扩展性。
3. **清干净历史遗留**：方案确认并编码完成后，同步删除被替代的旧路径、死分支、兼容垫片和过期文档，保持仓库干净整洁。

## 仓库红线

- **单一事实链**：`worktree → manifest → service → run → runtime facts` 是唯一运行时真相；绝不另建第二份状态源或缓存来绕过失败路径。
- **远端 PR 合并**：`main` 只能经主题分支推到 `origin`、通过 required checks 并经用户确认后用 merge commit 合并，禁止本地合入 `main` 后直推。
- **严格环境隔离**：测试、运行服务与验收必须使用独立临时 `HOME` / `BERTH_HOME` 和临时项目，结束后回收自启进程；绝不碰用户日常运行服务、账本或真实仓库写操作。
- **资产与许可边界**：禁止提交凭据、真实用户日志/截图或缓存；保留根 MIT 许可与内置字体 OFL，不将字体改标 MIT。

## 渐进式路由

按任务直达对应 Layer 1 文档（涉及具体模块时再读该目录下的 `AGENTS.md`）：

| 任务 | 先读 |
|---|---|
| 修改代码、构建、验证、提交 | [.agents/docs/dev.md](.agents/docs/dev.md) |
| 定位模块、架构边界与单点事实归属 | [.agents/docs/project.md](.agents/docs/project.md) |
| 修改对外文档（`README*`、`docs/`、`CONTRIBUTING*`、`examples/`） | [.agents/docs/human-read.md](.agents/docs/human-read.md) |
| 执行 PR 交付、合并与发版 | [.agents/skills/option-berth-delivery/SKILL.md](.agents/skills/option-berth-delivery/SKILL.md) |
| 执行对外文档维护步骤 | [.agents/skills/option-berth-docs/SKILL.md](.agents/skills/option-berth-docs/SKILL.md) |
