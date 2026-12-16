# engine/internal/cmd/ 局部约定

负责 `oberth` CLI 参数解析、渲染输出与对后台 Runtime Service 的调用路由。

## 关键约定

- **JSON stdout 纯净**：开启 `--json` 时，所有诊断、提示与交互输入必须走 stderr，stdout 只输出合法 JSON。
- **离线只读与不隐式拉起**：`storedRead` 在线走已有 Runtime Service，离线直读只读数据库，绝不隐式启动后台服务或吞掉写者故障。
- **运行账本单一入口**：命令查询当前 worktree 运行记录统一经 `worktreeRuns`（`runledger.go`），不得各自拼装 registry / mirror / store；读取失败输出 `null`，不伪装为空列表 `[]`。
- **模型隔离**：`status`、`up`、`down`、`restart`、`logs`、`start` 不得导入 `internal/attn/model`（由 `attention_boundary_test.go` 校验）。
- **外部接口同步**：改动命令、标志、JSON 字段或退出码时，同批更新 `docs/cli.md` / `docs/cli/`、`mage schema` 与 `skills/option-berth/`（含 `internal/skill/bundle/`）。
