# engine/internal/runtimesvc/ 局部约定

负责本地后台 Runtime Service 宿主、RPC 协议、单实例租约、会话订阅与启动编排。

## 关键约定

- **单实例获取与释放顺序**：`acquireSingleInstance` 按 `endpoint → storageLease → store.OpenOwned` 顺序获取；退出或早期失败按反向释放（先等 producer/hook 结束 → `closeStore` → 释放租约 → 释放 endpoint）。
- **协议版本**：wire 契约版本唯一真源为 `rpc/types.go` 的 `ProtocolVersion`；不兼容协议变更须同批提升 `VERSION` 主版本号并用 `mage schema` 重新生成 schema。
- **不导入模型层**：`runtimesvc` 与 `runtimecore` 绝不导入 `internal/attn/engine` 或 `internal/attn/model`；Attention 插件仅在 CLI 入口 `cmd/runtime_service_run.go` 通过 `Server.RegisterWorldObserver` 挂载。
- **启停与端口预留安全**：
  - `expect_runs` 与能力检查保持 fail-closed；无法确认运行身份时拒绝停止。
  - `down` 必须在发信号前捕获预留，停止后经新鲜扫描比对再在短事务内释放，禁止跨停止 IO 持有 DB 事务或 `claims` 锁。
  - 锁顺序固定为 `claimsMu → runtime.runsMu(R) → registry.mirrorMu → Store.wmu`，回调不得重入 scanner / claims / registry 写路径。
- **恢复与代际**：`runs.json` 仅为恢复镜像，内存 registry 为活体权威；新代际 run ID 胜出，旧代际健康/统计不得覆盖新运行。
