# 开发规范

本页覆盖日常开发、验证选择、接口同步与提交协作边界；完整 PR 交付与发版流程见 [option-berth-delivery](../skills/option-berth-delivery/SKILL.md)。

## 构建与静态检查

- Go 版本以 `engine/go.mod` 为准；仓库脚本用 Python 3；`mage` 仅为开发包装器，不是产品 CLI。
- 无副作用构建（不启动服务、不跑 `TestMain`）：
  ```sh
  cd engine && go build ./... && go vet ./...
  ```
- 离线静态校验：
  ```sh
  python3 scripts/check_docs.py
  python3 scripts/check_skill_contract.py
  ```
- `mage install` 会修改本机安装与 `PATH`，`up`/`down` 会操控进程，均不属于常规开发或文档检查，需明确授权。
- `scripts/retry.sh` 仅用于工具安装时的网络拉取，禁止包装 `build`、`vet` 或测试。

## 按改动选验证

跑你改动的那部分，如实报告输入、命令、结果与未跑项；不拿旧提交绿灯、编译通过或格式化当测试证明。

| 改动类型 | 应收集的验证 | 无法证明的范围 |
|---|---|---|
| 对外文档 | `check_docs.py`、链接/锚点、真实 CLI help 对照 | 语义准确或真实服务运行 |
| CLI / RPC / Schema | 生产渲染与适配测试、`mage schema` 生成比对、JSON stdout 纯净性 | 完整系统扫描 |
| 纯策略 / 状态归约 | 聚焦单测与竞态检查 | OS 适配或进程生命周期 |
| 存储 / 恢复 | 隔离 `Store` 句柄的原子性、所有权与取消测试 | 真实用户数据迁移 |
| 生命周期 / 观测 | 目标 OS 隔离集成/场景测试 | 跨平台或沙箱受限环境 |
| 第三方归档 | 校验和、清单与原许可保留 | 下载源码执行安全性 |

### 本地安全边界

- 执行测试前先读包的 `TestMain` 与辅助函数（部分套件会启动进程或发信号）；未获副作用授权时仅用 `go test -c` 编译验证。
- 沙箱拒绝 `/bin/ps`、端口探测或绑定属于环境限制，不是产品回归；禁止绕过沙箱或操控无关进程。
- 全服务场景仅在 macOS / Linux 验证；Windows 证据为独立的原生构建/冒烟与 arm64 交叉编译。

## 外部接口联动

`oberth` CLI、RPC、JSON 与 manifest 属于对外接口，变更时必须同批更新：
- 合同文档（`docs/cli.md`、`docs/cli/` 或对应用户页）
- 生成 schema（`mage schema`，不手改生成产物凑绿）
- 内置 coding-agent skill（`skills/option-berth/` 与 `engine/internal/skill/bundle/` 必须字节一致，由 `go test ./internal/skill` 校验）
- JSON stdout 绝不混入诊断文本，诊断统一走 stderr。

## 版本、提交与协作

- 引擎版本唯一真源为根 `VERSION`；RPC 协议版本位于 `engine/internal/runtimesvc/rpc/types.go` 的 `ProtocolVersion`。检查脚本不得硬编码当前版本号字面量。
- 遵循小步原子提交，使用中文 `type(scope): 主题` 和产品语言（不写内部里程碑编号或空泛口号）；提交前复核 `git status` 与 diff，避免混入无关改动。
- 修改 `.github/workflows/`、race 清单或检查/发布脚本会触发 `Gate integrity`（要求 PR 作者为仓库维护者），不得绕过。
- 禁止未经明确授权执行安装、推送、合并、打 tag 或修改仓库可见性。
