# scripts/ 局部约定

存放文档/技能/命名静态校验、发版只读校验、打包与 GitHub feedback triage 脚本。

## 离线静态检查（安全无副作用）

```sh
python3 scripts/check_docs.py
python3 scripts/check_skill_contract.py
python3 scripts/check_runtime_naming.py
python3 -m unittest scripts.check_docs_test scripts.readme_test scripts.triage_feedback_test
```

## 局部红线

- **Gate integrity**：修改 `scripts/check_*.py`、`scripts/release.py` 或打包脚本会触发 PR 的 `Gate integrity` 检查（要求 PR 作者为仓库维护者），不得绕过。
- **不硬编码版本号**：校验脚本统一读取根 `VERSION` 或 `ProtocolVersion`，禁止写死当前版本字面量。
- **区分副作用脚本**：`check_storage_ownership.py` 与 `check_runtime_availability.py` 会操作数据库或在沙箱内启停候选二进制，仅在明确授权后运行；`retry.sh` 仅用于工具安装网络重试，不包装测试/构建。
- **Feedback triage 凭据拆分**：`triage_feedback.py` 标签走 `GH_TOKEN`，Project #4 同步走 `GH_PROJECT_TOKEN`（来自仓库 secret `PROJECT_SYNC_TOKEN`）；缺后者时仅打标签并在 stderr 说明，退出码仍为 0，映射唯一真源在 `.github/feedback-project.json`。
