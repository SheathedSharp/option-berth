# engine/internal/attn/ 局部约定

`attn` 拆为两半：确定性事实笔记（`internal/attn`、`internal/attn/engine`，零网络、零模型依赖）与可选模型评估（`internal/attn/model`）。用户侧说明见 `docs/attention.md`。

## 关键约定

- **密钥不是授权（Consent）**：环境变量 `BERTH_ATTN_KEY` / `ENDPOINT` / `MODEL` 只提供配置字段，不代表用户同意发送数据。开启评估的唯一途径是 `BERTH_HOME/attn.json` 的 `"enabled": true` 或当前进程显式 `BERTH_ATTN=1`；若 `attn.json` 明确 `"enabled": false`，环境变量密钥不得覆盖。
- **评估绝不执行动作**：`assess` / `preflight` 仅产出结构化建议与允许列表内的固定 `next_option`（`reconcile` 模式的 `auto_reconcile_eligible` 也只是资格标记），绝不读服务日志、不改 manifest、不启停或杀死进程。
- **固定原因码**：模型未使用或失败时只返回固定原因码（如 `no_key`、`disabled`、`invalid_config`、`unauthorized`、`rate_limited` 等），不透传原始 provider 报错或泄露密钥/原始路径（经 `RedactLine` 脱敏）。
- **控制路径隔离**：`internal/attn/model` 禁止被核心 runtime/控制包导入；无密钥或远端不可达时，本地 `NoteStore`（`0600` 原子写入 + 跨进程锁）与核心服务控制必须完全正常。
- **测试约束**：纯单测只用 fake provider；调用真实模型会产生费用与外发数据，需单独授权且不得把密钥写入任何报告。
