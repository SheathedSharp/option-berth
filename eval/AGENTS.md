# eval/ 局部约定

`eval/run.py` 是面向固定与种子化随机场景库的 Agent 基准评估工具（仅用 Python 标准库），**是基准不是合并门禁**。

## 常用命令

```sh
mage buildEngine                                       # 先构建带真实版本标识的二进制
python3 eval/run.py --list                             # 查看场景与套件
python3 eval/run.py --dry-run --suite platform         # 预检监听与容器环境（不调模型）
python3 eval/run.py --dry-run --suite randomized --seed 42
python3 eval/run.py --dry-run --scenarios missing-artifact
python3 eval/run.py --plan --agents claude,codex --suite platform --arms native,oberth,oberth+attn --repeat 2
python3 eval/run.py --plan --agents claude --suite randomized --seed 42 --base-repo-pool /path/to/repos --arms native,oberth,oberth+attn --repeat 3
```

- 本地真实执行（需明确授权，会产生模型调用费用）：
  ```sh
  python3 eval/run.py --execute --preset local --local-auth --arms native,oberth
  ```
- 导出官网快照（`oberth.site-eval/v1`）：`PYTHONPATH=eval python3 -m oberth_eval.export_site ...`

## 局部红线

- **反作弊与客观裁决**：`platform` 与 `native` 裁决只看物理可观测结果（HTTP、端口、心跳、Git diff、存活 PID），不依赖 `oberth status`；零动作 agent 必须判失败（`DoNothingAgentNeverPasses`）；`oberth.yaml` 永不加入 `allow_edit_paths`。
- **`native` 对照组零污染**：不生成 `oberth.yaml`、不注入产品提示或修复作弊表；`oberth` shim 阻断并记录。
- **严格隔离与凭据白名单**：每次运行使用独立 `HOME`/`BERTH_HOME`/`run_root`；不隐式继承宿主凭据，仅透传 `--pass-env` 指定变量；`--local-auth` 仅复制登录白名单文件（`0600`），不复制个人配置或 skill。
- **诚实可比性**：`valid_runs >= 2` 且同 `build_sha` 才标记 `comparable`；未报告的 token 保持 `null` 不填 `0`；`reference` 仅用于自检，不得混入真实模型结果。
