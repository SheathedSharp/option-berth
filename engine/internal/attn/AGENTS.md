# engine/internal/attn/ 局部约定

`attn` 是内置、零密钥、零网络的确定性运行时注意力层，由两层组成：
- `internal/attn`：无外部依赖的只读摘要、脱敏（`RedactLine`）与共享投递过滤策略（`DeliveryPolicy`），供 `status`、`mcp`、`hook` 读取；
- `internal/attn/engine`：挂载在后台 Runtime Service 的世界观察者（`Engine.Observe`），把 `runtimecore.World` 因果归约成按 worktree 隔离的 `0600` 本地 Note 文档（`NoteStore`），维护焦点服务与 Hooks/MCP 共享投递游标。

## 关键约定

- **纯确定性、零外部网络**：不引入任何外部模型、密钥文件或网络请求；所有过滤决策统一走 `attn.ShouldDeferDeterministic`。
- **只观察不越权**：Note 只记录脱敏后的诊断事实与下一步命令，绝不自动启停、重启或杀死任何进程。
- **原子与隔离**：`NoteStore` 使用 `0600` 原子写入与按 worktree 文件锁，读取损坏或超大文件对 `status` / `mcp` fail-open 返回空摘要，绝不拖慢或阻塞核心控制路径。
