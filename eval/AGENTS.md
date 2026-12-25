# eval/ 局部约定

`eval/run.py` 是面向真实 GitHub 复杂工程（`wild` 两阶段黑盒套件）的 Agent 基准评估工具（仅用 Python 标准库），**是实机基准不是 PR 合并门禁**。

## 常用命令

```sh
mage buildEngine                                       # 先构建带真实版本标识的二进制
python3 eval/run.py --list                             # 查看场景与套件
python3 eval/run.py --dry-run --scenarios missing-artifact
python3 eval/run.py --plan --agents claude --suite wild --seed 42 --arms native,oberth --repeat 3
python3 eval/run.py --curate-wild --seed 42 --repeat 3 --out /tmp/wild-curated --repo-pool /path/to/repos
```

- 本地真实执行（需明确授权，会产生模型调用费用）：
  ```sh
  python3 eval/run.py --execute --preset local --local-auth --arms native,oberth
  ```
- 导出官网快照（`oberth.site-eval/v1`）：`PYTHONPATH=eval python3 -m oberth_eval.export_site ...`

## 局部红线

- **两阶段严格隔离**：Stage 1 产品盲 Curator 负责选仓、物理验货并产出 `0600` 冻结 `wild-manifest.json` 后立即销毁沙箱；Stage 2 对 `native` 与 `oberth` 发放完全一致的干净克隆、相同黑盒 Prompt 与相同中性预启动配方，Agent 永不可读 Curator 清单与配方。
- **反作弊与客观裁决**：裁决只看物理可观测结果（真实端口监听、存活 PID、主 worktree 数据/卷零污染、真实测试退出码、Git diff），不依赖 `oberth status`；零动作 agent 必须判失败；`oberth.yaml` 永不加入 `allow_edit_paths`。
- **`native` 对照组零污染**：不生成 `oberth.yaml`、不注入产品提示或修复作弊表；`oberth` shim 阻断并记录。
- **严格隔离与凭据白名单**：每次运行使用独立 `HOME`/`BERTH_HOME`/`run_root`；不隐式继承宿主凭据，仅透传 `--pass-env` 指定变量；`--local-auth` 仅复制登录白名单文件（`0600`），不复制个人配置或 skill。
- **诚实可比性**：`valid_runs >= 2` 且同 `build_sha` 才标记 `comparable`；未报告的 token 保持 `null` 不填 `0`；`reference` 仅用于自检，不得混入真实模型结果。
