# 安装与卸载

[English](install.md) | 中文

## 选择一种安装方式

下面的脚本、手动发布包、系统安装包是不同选择，不是要依次执行。首次安装后先用 `oberth version --json` 确认实际版本，再按[快速开始](quickstart.zh.md)运行示例。已经安装过的用户，替换前先读协议切换提示。安装不会启动项目服务；失败时看[常见问题](troubleshooting.zh.md)。

本页讲引擎 CLI 的安装、升级与卸载。内置 coding agent skill 随引擎二进制分发，
由 `oberth hooks` 安装（见下文）。

当前后台宿主接口为协议 4（`4.1.0`）。从 v3 升级可直接接管：`oberth runtime service stop`、`oberth runtime service restart`、`oberth doctor --fix` 与安装脚本都会先干净停止旧协议 3 宿主，再启动 v4。从退役的 v2 宿主升级仍须先用配套 v2 CLI 正常停止；不要删除锁、socket 或数据来强起第二个实例。持久数据仍保存在同一根目录和数据库。见[切换合同](cli/infrastructure.zh.md#runtime-service-协议切换)。

## 一行脚本（macOS / Linux）

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

脚本解析最新 Release，按 `uname` 选择 darwin/linux 与 amd64/arm64，下载
`option-berth-vX.Y.Z-<os>-<arch>.tar.gz`，核对同名 `.sha256` 后安装：

| 内容 | 位置 |
|---|---|
| 二进制 | `~/.local/bin/oberth` |
| 许可与构建清单 | `~/.local/share/option-berth` |
| PATH | 已有的 shell 启动文件里加一行（不新建启动文件） |
| 运行状态 | `~/.option-berth`（macOS 上会为单元日志创建；其余情况不动） |

固定版本、换目录或不动 PATH：

```sh
# Pin a version
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh -s -- --version v4.0.0

# Change the install directory
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh -s -- --dir "$HOME/tools/bin"

# Install only; do not modify shell startup files
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh -s -- --no-modify-path

# Install only; skip the guided setup prompt
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh -s -- --no-setup
```

安装器不写 Git、不需要管理员权限。macOS / Linux 上它会注册下面说的用户级常驻服务（`--no-service` 可跳过）。首次安装且连着可交互终端时，安装器会直接启动内置的四步引导 TUI（助手接线、Attention、Feedback、就绪总览）；传 `--no-hooks` 跳过第一步，传 `--no-setup` 跳过整个交互引导。再次运行升级时不会重弹向导，而是静默刷新已接入助手的 hooks 与内置 skill，并输出两行升级回执。在非交互首次安装、CI 或 `--no-setup` 下，安装器自动执行 `oberth hooks install --agent detected --global`（除非同时传 `--no-hooks` 或设 `BERTH_INSTALL_NO_HOOKS=1`）。安装后可以运行 `oberth version` 与 `oberth doctor` 确认。

### 用户级常驻服务

`oberth version` 能跑通之后，安装器会把 runtime service 注册成用户级单元并启动它：macOS 是
launchd LaunchAgent（`~/Library/LaunchAgents/com.sheathedsharp.option-berth.runtime.plist`），
Linux 是 systemd 用户单元（`~/.config/systemd/user/option-berth-runtime.service`）。单元运行
`oberth runtime service run --persistent`，因此一个 runtime service 跨登录常驻，而不是由当时
需要它的命令临时拉起；它的生命周期属于[后台服务页](runtime-service.zh.md)。

- 只有 `oberth doctor --only listener_observation` 退出码为 0 时才注册：看不见监听的机器不该得到一个永远看不见的 runtime service；
- `--no-service` 或 `BERTH_INSTALL_NO_SERVICE=1` 跳过注册；此时已存在的单元保持运行，安装器会说明；
- 早于 `--persistent` 的 release 不注册：`--version` 可以固定旧构建，安装器会移除新版本留下的单元，
  而不是留下一个反复崩溃的单元；
- supervisor 缺失或拒绝只警告：单元文件保留，下次登录时加载；
- 全程不需要 root，supervisor 不可用也不会让安装失败。

### 下载慢或被网络限制

`github.com`、`raw.githubusercontent.com` 与 `api.github.com` 按域名分别可达，常见表现是
连接超时，而不是明确的报错。安装器不会在官方地址上死等：

- 先用约 5 秒探测官方主机，不可达时直接改用镜像列表；
- 官方主机可用但传输持续低于 200KB/s 达 15 秒（镜像是 50KB/s、20 秒），放弃该源换下一个；
- 校验和先于压缩包下载；使用镜像时要求第二个源报告相同的 SHA256 才继续；
- 默认镜像是 `https://ghfast.top` 与 `https://gh-proxy.com`。用自己的代理：
  `BERTH_INSTALL_MIRRORS='https://your-proxy'`；设成空串则只用官方地址。

脚本本身取不到时，可以从 jsDelivr 取同一份文件（内容来自本仓库 `main`）：

```sh
curl -fsSL https://cdn.jsdelivr.net/gh/SheathedSharp/option-berth@main/install.sh | sh
```

Windows 安装器同样支持镜像回退，也可以用代理入口启动：

```powershell
irm https://ghfast.top/https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.ps1 | iex
```

第三方代理能看到下载流量，也可能被替换。需要严格来源时用 `--version` 固定版本，并对照
Releases 里的 `SHA256SUMS`；发布包签名校验尚未提供。

## 一行脚本（Windows）

```powershell
irm https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.ps1 | iex
```

| 内容 | 位置 |
|---|---|
| 二进制 | `%LOCALAPPDATA%\option-berth\bin\oberth.exe` |
| 许可与构建清单 | `%LOCALAPPDATA%\option-berth` |
| PATH | 当前用户的 PATH（不改系统 PATH） |
| 运行状态 | `%USERPROFILE%\.option-berth` |

固定版本、不动 PATH 或跳过 hooks 与 setup：`.\install.ps1 -Version v4.0.0 -NoModifyPath -NoHooks -NoSetup`。
Windows 安装器在替换文件前会检查 `oberth` 是否正在运行；正在运行就先执行 `oberth runtime service stop`，再重新安装。安装完成后默认尽力执行 `oberth hooks install --agent detected --global`，传 `-NoHooks` 或设 `BERTH_INSTALL_NO_HOOKS=1` 可跳过。接着在控制台可交互、标准输入输出都未被重定向时给出两项可选的安装后引导；传 `-NoSetup` 或设 `BERTH_INSTALL_NO_SETUP=1` 可跳过，重定向控制台或 CI 静默跳过。

## 首次安装引导

在 macOS / Linux 上首次完成二进制安装并注册后台服务后，只要连着可交互终端，安装器会直接进入内置的四步方向键引导 TUI（`Agents -> Attention -> Feedback -> Ready`）。包管理器或手动压缩包安装无法在安装期交互，首次在交互终端运行裸命令 `oberth` 时会自动弹出同一套引导一次，完成后不再重复打扰：

1. **编程助手接线（Agents）：** 自动探测并默认勾选本机已安装的编程助手（`claude`、`codex`、`cursor`、`grok`、`pi`、`omp`、`agy`），回车即可一次性全局接入 hooks、`oberth mcp` 与内置 skill，全部取消勾选即可跳过。
2. **Attention 模型分诊（默认关闭）：** 选择是否开启模型辅助异常过滤。选择启用后会留在同一个 TUI 会话内完成服务商、模型、自治模式、密钥与实时连通性探活，失败可在页内重试或换密钥。
3. **改进报告（默认关闭）：** 自动检测本机 `gh` 登录态。已登录 `gh` 时可选择通过 `gh` 提交脱敏问题报告（每次发送前都会页内预览并确认）；未安装或未登录 `gh` 时无需安装任何额外 CLI，直接启用编程助手提单指引与浏览器预填链接。
4. **就绪总览（Ready）：** 汇总已接入助手、后台 Runtime Service、Attention 与反馈状态；无 `gh` 且开启反馈时会给出可直接粘贴给编程助手的提单提示词，并列出新项目（`oberth init`）或已有清单项目（`oberth up --wait`）的下一步命令。

- macOS / Linux 上只有首次安装、标准错误是终端且 `/dev/tty` 可读可写时才启动安装期引导；非交互管道、CI 或 `--no-setup`（`BERTH_INSTALL_NO_SETUP=1`）会跳过 TUI，并自动执行非交互式助手接线（除非同时传 `--no-hooks`）。
- 升级安装（在已有二进制上重跑 `install.sh` 或 `install.ps1`）会跳过向导，只为此前已全局接入的助手静默刷新 hooks 与内置 skill（保留仅 MCP 或无 MCP 选择），并打印两行升级回执。
- Windows 上首次交互安装提供对应的 PowerShell 交互引导（`-NoSetup` 或 `BERTH_INSTALL_NO_SETUP=1` 可跳过）。
- 首次引导完成后，事后修改任一项直接运行对应命令即可：`oberth hooks`、`oberth attn config` 或 `oberth feedback`。设置 `BERTH_NO_ONBOARDING=1` 可关闭首次裸 `oberth` 自动引导。

## 手动下载发布包

不想执行脚本时，从 [Releases](https://github.com/SheathedSharp/option-berth/releases)
下载对应平台的压缩包，先核对 `SHA256SUMS`，再把 `oberth` 放到 PATH 中的目录：

```sh
# darwin-arm64 and v4.0.0 as an example
curl -fLO https://github.com/SheathedSharp/option-berth/releases/download/v4.0.0/option-berth-v4.0.0-darwin-arm64.tar.gz
curl -fLO https://github.com/SheathedSharp/option-berth/releases/download/v4.0.0/option-berth-v4.0.0-darwin-arm64.tar.gz.sha256
shasum -a 256 -c option-berth-v4.0.0-darwin-arm64.tar.gz.sha256
tar -xzf option-berth-v4.0.0-darwin-arm64.tar.gz
install -m 0755 option-berth-v4.0.0-darwin-arm64/oberth ~/.local/bin/oberth
```

压缩包内的 `LICENSE`、`licenses/` 与 `build-manifest.json` 建议保留；手动安装时它们不会自动复制。

## Linux 安装包（.deb / .rpm）

自 `v1.1.2` 起的每个 Release 都会随压缩包一同发布 amd64 与 arm64 的 `.deb` 与 `.rpm` 安装包：

```sh
# Debian / Ubuntu
sudo apt install ./option-berth_4.0.0_amd64.deb
sudo apt remove option-berth

# Fedora / RHEL
sudo dnf install ./option-berth-4.0.0-1.x86_64.rpm
sudo dnf remove option-berth
```

安装包把 `oberth` 放到 `/usr/bin`，许可与构建清单放到
`/usr/share/doc/option-berth`。系统安装包不注册用户级常驻服务，只有 `install.sh` 会。
`apt remove` / `dnf remove` 不删除 `~/.option-berth` 运行状态；
确认不再需要后再执行 `oberth runtime service stop` 并删除该目录。arm64 使用 `_arm64.deb` 与
`.aarch64.rpm` 文件名。

## 卸载

macOS / Linux：

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.sh | sh
```

Windows：

```powershell
irm https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.ps1 | iex
```

卸载器会：

- 先注销用户级常驻服务并删除单元文件，避免 supervisor 去启动一个马上要被删掉的二进制；
- 在改动 hooks 或二进制前先用 `oberth runtime service stop` 停掉仍在运行的进程，避免停机失败时 hooks 已被提前删掉；
- 尽力运行 `oberth hooks remove --agent all --global`，只移除 oberth 自身的 hook、MCP 与受管 skill 条目，不动无关的助手配置（`--keep-hooks` / `-KeepHooks` / `BERTH_INSTALL_KEEP_HOOKS=1` 可跳过）；
- 删除 `oberth`；
- 删除安装器放在 `~/.local/share/option-berth` 的许可与构建清单；
- 删除安装器写进 shell 启动文件的那一行（只删自己写的精确行，不动其他 PATH 配置）。

默认**保留** `~/.option-berth` 运行状态（数据库、日志、runs、配置）。确认不再需要时：

```sh
# macOS / Linux: remove runtime state along with the install
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.sh | sh -s -- --purge-state
```

```powershell
# Windows
.\uninstall.ps1 -PurgeState
```

`--purge-state` / `-PurgeState` 不可恢复；使用 `BERTH_HOME` 的项目请确认它指向的就是要删除的目录。
只想保留 PATH 配置时用 `--keep-path` / `-KeepPath`；自定义目录用 `--dir` / `-Dir` 与
`--data-dir` / `-DataDir`。

手动卸载等价于：

```sh
oberth runtime service stop
rm -f ~/.local/bin/oberth
rm -rf ~/.local/share/option-berth
# Remove runtime state only when needed
rm -rf ~/.option-berth
```

然后从 shell 启动文件里删掉安装器加的那一行 PATH。

## 升级

重新执行对应平台的安装命令即可替换二进制。替换前安装器会先停止仍在运行的旧 runtime service（即使传了 `--no-service` 也会停止）；未传 `--no-service` 时还会卸载、重写并启动用户级单元，确保运行的是新构建。Windows 安装器同样在替换 `oberth.exe` 前先停止运行中的 `oberth` 后台服务。需要固定版本时使用 `--version` / `-Version`。

`oberth` 首屏会显示本机版本；有更新时底部直接给出本平台的安装命令和 `oberth runtime service stop`。
其他输出给人看的终端命令也会以同样的两行升级提示收尾，同一发布只提示一次。
也可以随时运行 `oberth version --check` 主动检查。自动检查只读发布元数据，不下载、不安装任何东西：
成功结果缓存 5 分钟，被自身预算掐断的检查 2 分钟后重试，发布源不可达或应答不是发布标签则记 30 分钟。
首屏最多等待 2 秒，因为版本正是在这里被问到的；其他命令最多等待 250 毫秒，只取已经就绪的答案，
`oberth version --check` 最多等待 6 秒。`BERTH_NO_UPDATE_CHECK=1` 可关闭自动提示。
所有发布来源都不作答时，首屏会说明更新检查不可用并给出 `oberth version --check`；
任何终端路径都不会把本机版本当成最新版。

## 尚未提供的渠道

- **Scoop**：需要单独的 bucket 仓库，本仓库不维护。
- **winget**：需要向 microsoft/winget-pkgs 提交并过审，每个版本更新。
- **Chocolatey**：需要社区包仓库与审核，和 winget 类似。

当前可用方式见上面的脚本、手动发布包与 Linux `.deb`/`.rpm`。Windows MSI 暂未提供。

## 平台边界

完整服务场景在 **macOS / Linux** 验证。Windows 有独立原生构建、冒烟和部分事实/持久化测试，
但不是完整生命周期支持，也没有用户级常驻单元：那里的 runtime service 由
`oberth runtime service run --detach` 启动。各平台都不提供自动升级守护进程或后台更新器。
