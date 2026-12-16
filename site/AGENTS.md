# site/ 局部约定

负责官网静态站点生成（`build.py`）与 Playwright 浏览器检查。

## 常用命令

```sh
python3 site/build.py                # 生成静态站
cd site && npm test                  # 运行 Playwright 检查（需已安装 site/package-lock.json 依赖）
```

## 局部红线

- **严格面向外部用户**：官网文案、指南与链接只指向面向用户的公开页面或 `docs/`，不链接 `.agents/` 等内部 coding-agent 文档。
- **数据快照边界**：`site/data/eval.json` 只能由 `eval` 的 `oberth_eval.export_site` 从合并报告生成并提交，官网不直接读取 CI 内部产物。
- **浏览器验证真实性**：静态截图不等于交互正常，涉及交互或布局改动时需在真实浏览器检查中验证。
