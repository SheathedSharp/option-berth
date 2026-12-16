---
name: option-berth-delivery
description: >-
  本仓库的交付流程：主题分支推送到 origin，开远端 PR，等本 PR 的 required checks
  通过并经用户确认后，用 merge commit 合并。用于开始交付、合并改动、或考虑是否直接
  操作 main 时。发布提交与标签不走这条流程。
---

# option-berth 远端 PR 交付

本仓库把合并前移到远端：改动必须在 `origin` 上以 PR 形式通过检查后再合并。全局
`git-workflow` 的本地 `--no-ff` 合并步骤在这里被替换为远端 PR 的 merge commit；分支、
worktree、提交信息与用户确认的规则不变。

## 适用范围

任何要进入 `main` 的改动：feat、fix、docs、ci、chore。发布提交与注释标签遵循下方「发布」一节。

## 本仓库的范式（个人仓库）

这个仓库只有一个维护者，组织仓库的组件在这里要么不适用、要么是空转：

| 组件 | 这里的取舍 |
|---|---|
| 合并队列 | 不启用。GitHub 只在组织仓库上提供它；单人也没有并发合并竞争，`strict` 已保证合并提交的树就是通过检查的树。 |
| 评审批准 | 0 个必需批准——一个人无法批准自己。 |
| CODEOWNERS | 不使用。它只在要求 CODEOWNERS 评审时才生效，而作者永远是维护者本人；`Gate integrity` 用自己的文件清单做同样的事。 |
| required checks | 恰好 2 条：`Gate / required checks`（内容）和 `Gate integrity / maintainer-owned CI changes`（CI 配置只能由维护者改）。多一条都是噪音。 |
| develop / release 分支 | 不建。发版是打标签，不是开分支。 |
| 标签 | `v*` 标签不可删除、不可移动，已发布的版本不再改写。 |

和 agent 协作时，唯一必须保留的组织级组件就是那条 gate：agent 会在红灯前继续推送，
所以「只有通过检查才能进入 main」必须是机器强制，而不是约定。

## 流程

1. 在独立 worktree 的主题分支上完成改动（全局 `git-workflow`）。本地验证按
   [开发规范](../../docs/dev.md) 执行，输入与结果如实记录；没跑的检查写清楚。
2. 一个主题一个提交，提交信息按全局 `git-commit`（中文 `type(scope): 主题`）。
3. 推送分支：

   ```sh
   git push -u origin <branch>
   ```

4. 开 PR。正文写清实际执行过的验证、结果和未跑项：

   ```sh
   gh pr create --base main --head <branch> \
     --title "<subject>" --body "<验证输入与结果；未跑项>"
   ```

5. 等检查。本 PR 的所有 required checks 都必须通过；清单以 `main` 的 ruleset 为准，
   仓库内的唯一清单是 `.github/quality-gate-checks.json`：

   ```sh
   gh pr checks <branch> --watch
   ```

   失败时按实际日志修复并重新推送；不绕过检查、不关闭 workflow、不放宽超时、
   不把旧提交的绿灯当成本次结果。核心 race 与真实服务场景由 `CI` 的手动
   `workflow_dispatch` 与发版流程覆盖，PR 通过不等于这两项已跑。修改
   workflow、race 清单或发布/检查脚本时，`Gate integrity` 要求 PR 作者是仓库维护者
   （`OWNER` / `MEMBER` / `COLLABORATOR`），不要尝试绕过。
6. 得到用户明确确认后才合并：

   ```sh
   gh pr merge <branch> --merge --delete-branch
   ```

   用 merge commit，不 squash、不 rebase，除非用户明确要求。不要在本地把主题分支
   合入 `main` 后直接 `git push origin main`。
7. 同步并清理：

   ```sh
   git fetch origin
   git switch main
   git pull --ff-only
   git worktree remove <worktree-path>
   git branch -d <branch>   # 远端分支已由 --delete-branch 删除
   ```

## 禁止

- 不在本地合并后直接推送 `main`；这会绕过 PR 上的自动门槛。
- 不 force push、不删除 `main`、不修改 required status checks 或分支保护。
- 不把多个主题塞进一个 PR；不替用户决定合并时机。
- 不把 PR 绿灯当成完整验收：发版前仍按 [开发规范](../../docs/dev.md) 与下方发版门槛执行完整验证。

## 发布

本仓库只发布 `oberth` 引擎与内嵌 skill，版本唯一真源为根 `VERSION`（`X1.X2.X3`：协议变更升 X1 并同步 `ProtocolVersion` 与 `mage schema`；功能升 X2；修复升 X3）。

- **唯一路径**：版本 PR（只改 `VERSION`，协议发布同步改 `ProtocolVersion` 与 schema，提交 `chore(release): vX.Y.Z`）→ PR checks 绿灯并确认后 merge commit 合并 → 在合并提交上创建并推送注释标签 `vX.Y.Z`（需单独授权）→ `Verified release` 在 runner 上跑完整门槛并构建、校验、发布资产。
- **只读预检**：`python3 scripts/release.py --verify-only`（与 runner 等价的完整本地门槛）与 `--validate-tag vX.Y.Z`；本机不再有自动创建版本提交、打标签或推送的快捷脚本。
- **不可变与恢复**：已推送的 `v*` 标签永不移动、删除或覆盖资产；发版验证/发布失败后不要手工推广 draft，修复问题后发下一版本号。同 build 的 draft 上传中断可直接重跑该 tag workflow 续传（`--resume`），哈希不一致时必须人工决策。
