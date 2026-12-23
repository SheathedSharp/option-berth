# engine/ 局部约定

全局原则见根 [AGENTS.md](../AGENTS.md)，开发与验证选择见 [.agents/docs/dev.md](../.agents/docs/dev.md)。

## 常用命令（在 `engine/` 下执行）

```sh
go build ./...
go vet ./...
go build -o ../bin/oberth ./cmd/oberth
go test ./internal/skill   # 校验内嵌 skill 与 skills/option-berth/ 字节一致
```

- 根目录可用 `mage buildEngine` 打包、`mage schema` 重新生成协议与 manifest JSON Schema（同时审查源码与生成 diff，不手改生成产物）。
- 依赖版本以 `go.mod` / `go.sum` 为准，不得关闭校验和验证。

## 局部红线

- **先看 `TestMain` 再跑测试**：多个包使用 `internal/testenv` 或会启停进程、发信号；未获副作用授权时仅用 `go test -c` 编译检查。
- **不把包命名为 `runtime`**：领域归约在 `internal/runtimecore`，后台宿主在 `internal/runtimesvc`，避免与 Go 标准库冲突。
- **观察者隔离边界**：`runtimesvc`、`runtimecore`、`scanner`、`groups`、`ports`、`servicefacts` 与 `mcp` 不导入 `internal/attn/engine`；内生 Attention 观察者仅在 CLI 入口 `cmd/runtime_service_run.go` 经 `Server.RegisterWorldObserver` 挂载。
- **内嵌 skill 同步**：修改 `skills/option-berth/` 时必须同步更新 `internal/skill/bundle/`。
