# 对外文档规范

本页约束所有面向**人类读者**的文档：`README*.md`、`CONTRIBUTING*.md`、`SECURITY*.md`、`docs/` 与 `examples/`。具体维护步骤见 [option-berth-docs](../skills/option-berth-docs/SKILL.md)。

## 口径边界

- `docs/` **100% 面向使用或集成 `oberth` 的人类用户**，不放给 coding agent 看的工程过程、内部架构笔记或历史实验日志。
- 对外页面不暴露 `.agents/` 内部路径；贡献入口只需指向 `CONTRIBUTING.md` 或根 `AGENTS.md`。

## 单点事实归属

每项产品合同只在一个位置维护，其余位置只链接不复制：

| 事实内容 | 唯一归属 | 不得放进 |
|---|---|---|
| 任务入口与最短上手 | `docs/index.md`、`docs/quickstart.md` | 冗长全量参考表 |
| 产品定义与明确不做 | `docs/product.md` | 内部实现细节 |
| CLI、错误码、JSON 字段、manifest | `docs/cli.md` 及 `docs/cli/` 专题页 | `README.md`、skill 仓库 |
| 运行时服务运维与生命周期 | `docs/runtime-service.md` | 内部架构实现 |
| 工作记录与交接 | `docs/workplace.md` | `docs/cli/`（仅可留链接） |
| Attention 授权与用户控制 | `docs/attention.md` | 内部 adapter 实现细节 |
| 安装、升级与卸载 | `docs/install.md` | `README.md`（仅留摘要） |
| 编排器与 dev-server 集成 | `docs/integrations.md` | 内部工程文档 |
| 第三方源码与许可记录 | `docs/third-party.md`、`third_party/README.md` | 根 `README.md`（仅留指针） |

发现同一规则出现两处时，删一处并改为链接。

## `docs/` 双语成对规范

`docs/` 下每篇 `foo.md`（英文）必须有同目录 `foo.zh.md`（简体中文），两者同等权威，同一 PR 内成对落地：

- **结构一一对应**：标题层级与顺序、列表类型与条数、表格行列数、代码块数量必须完全一致；代码块双侧**字节一致**。
- **语言切换行**：紧跟 H1 之后，英文页写 `English | [中文](foo.zh.md)`，中文页写 `[English](foo.md) | 中文`。
- **相对链接随语言**：指向其他双语文档时，英文页链 `.md`，中文页链 `.zh.md`；指向 `docs/` 外部文件的链接双侧保持一致。
- **忠实传达**：保留数字、日期、前置条件和否定陈述，不得把“未验证”润色成“待定”或删掉已知边界。

## 写作忌讳

- 不写实现进度标签（如“已实现”“未来计划”）；不手抄可由源码或生成器产出的全量清单。
- 不堆砌长段落或到处加粗；只强调会改变行为的关键条件。
- 退出或删除的功能同步清掉活跃入口和引用，历史记录留在 Git 中。

## 校验命令

```sh
python3 scripts/check_docs.py
```

该脚本检查成对完整性、Markdown 结构镜像、代码块字节一致、语言切换行、相对链接有效性及残留冲突标记；语义一致与表述准确由人工复核把关。
