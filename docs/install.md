# Install and uninstall

English | [中文](install.zh.md)

## Choose an installation method

The script and manual-package methods below are alternatives, not a sequence. First-time users should install the CLI, check `oberth version --json`, then follow the [quick start](quickstart.md). Existing users should read the protocol-switch warning before replacing anything. Installation does not start project services. For failures, use [troubleshooting](troubleshooting.md).

This page covers installing, upgrading and uninstalling the engine CLI. The bundled coding-agent skill ships
inside the engine binary and is installed by `oberth hooks` (see below).

Protocol 4 (`4.1.0`) is the current host interface. Upgrading from a v3 host is handled directly: `oberth runtime service stop`, `oberth runtime service restart`, `oberth doctor --fix`, and the installer stop a protocol-3 host cleanly before starting v4. Upgrading from a retired v2 host still requires stopping it with the matching v2 CLI first; never delete locks, sockets or data to force a second instance. Persistent data stays in the same home/database. See [the switch contract](cli/infrastructure.md#runtime-service-protocol-switch).

## One-line script (macOS / Linux)

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.sh | sh
```

The script resolves the latest release, picks darwin/linux and amd64/arm64 from `uname`, downloads
`option-berth-vX.Y.Z-<os>-<arch>.tar.gz`, verifies the same-named `.sha256`, then installs:

| Content | Location |
|---|---|
| Binaries | `~/.local/bin/oberth` |
| Licenses and build manifest | `~/.local/share/option-berth` |
| PATH | One line added to an existing shell startup file (never a new one) |
| Runtime state | `~/.option-berth` (on macOS created for the unit's log; otherwise untouched) |

Pin a version, change the directory, or leave PATH alone:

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

The installer writes no Git state and needs no administrator rights. On macOS and Linux it registers the user-level runtime service described below (`--no-service` skips that). On a fresh install attached to an interactive terminal it launches the built-in four-step onboarding TUI (Agents, Attention, Feedback, Ready); pass `--no-hooks` to skip Step 1 or `--no-setup` to skip the TUI. On an upgrade install, the wizard never re-opens: already-wired agents' hooks and bundled skill refresh silently and a compact two-line upgrade receipt prints instead. In non-interactive fresh installs, CI jobs, or with `--no-setup`, detected coding agents wire automatically via `oberth hooks install --agent detected --global` (unless `--no-hooks` or `BERTH_INSTALL_NO_HOOKS=1` is set). After installing, run `oberth version` and `oberth doctor` to confirm.

### The runtime service unit

Once `oberth version` runs, the installer registers the runtime service as a user-level unit and starts
it: a launchd LaunchAgent (`~/Library/LaunchAgents/com.sheathedsharp.option-berth.runtime.plist`) on
macOS, a systemd user unit (`~/.config/systemd/user/option-berth-runtime.service`) on Linux. The unit
runs `oberth runtime service run --persistent`, so one runtime service stays up across logins instead of
being started ad hoc by whichever command needed one; its lifecycle belongs to
[the runtime service page](runtime-service.md).

- Registration happens only when `oberth doctor --only listener_observation` exits 0: a machine that
  cannot see listeners should not get a permanent runtime service that cannot see them either;
- `--no-service` or `BERTH_INSTALL_NO_SERVICE=1` skips it; an existing unit is then left running, and the
  installer says so;
- a release that predates `--persistent` is not registered: `--version` can pin an older build, and the
  installer removes a unit left by a newer release rather than leave it crashlooping;
- a missing or refusing supervisor is a warning: the unit file stays and is loaded at the next login;
- nothing here needs root, and an unavailable supervisor does not fail the install.

### Slow downloads or network restrictions

`github.com`, `raw.githubusercontent.com` and `api.github.com` are reachable per domain, and the common
symptom is a connection timeout rather than an explicit error. The installer does not sit waiting on the
official host:

- It probes the official host for about 5 seconds and switches to the mirror list when unreachable;
- When the official host is reachable but transfer stays under 200KB/s for 15 seconds (mirrors: 50KB/s,
  20 seconds), it abandons that source for the next one;
- Checksums download before the archive; with a mirror, a second source must report the same SHA256
  before it continues;
- The default mirrors are `https://ghfast.top` and `https://gh-proxy.com`. Use your own with
  `BERTH_INSTALL_MIRRORS='https://your-proxy'`; set it to an empty string to use only the official host.

When the script itself cannot be fetched, jsDelivr serves the same file (content from this repository's
`main`):

```sh
curl -fsSL https://cdn.jsdelivr.net/gh/SheathedSharp/option-berth@main/install.sh | sh
```

The Windows installer supports the same mirror fallback, and can also be launched through a proxy entry:

```powershell
irm https://ghfast.top/https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.ps1 | iex
```

A third-party proxy can see download traffic and can be replaced. When you need a strict origin, pin the
version with `--version` and compare against the `SHA256SUMS` in Releases; release-archive signature
verification is not available yet.

## One-line script (Windows)

```powershell
irm https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.ps1 | iex
```

| Content | Location |
|---|---|
| Binaries | `%LOCALAPPDATA%\option-berth\bin\oberth.exe` |
| Licenses and build manifest | `%LOCALAPPDATA%\option-berth` |
| PATH | The current user's PATH (the system PATH is never modified) |
| Runtime state | `%USERPROFILE%\.option-berth` |

Pin a version, leave PATH alone, or skip hooks and setup: `.\install.ps1 -Version v4.0.0 -NoModifyPath -NoHooks -NoSetup`.
Before replacing files, the Windows installer checks whether `oberth` is running; if it is, it runs `oberth runtime service stop` first and then reinstalls. After installation, it runs `oberth hooks install --agent detected --global` best-effort unless `-NoHooks` or `BERTH_INSTALL_NO_HOOKS=1` is set. It then runs the optional post-install prompts when the console is interactive and neither input nor output is redirected; `-NoSetup` or `BERTH_INSTALL_NO_SETUP=1` skips them, and a redirected console or CI skips them quietly.

## First-run onboarding

On a fresh install on macOS and Linux, right after installing `oberth` and registering the background service, the installer launches the built-in four-step arrow-key onboarding TUI (`Agents -> Attention -> Feedback -> Ready`) inside an interactive terminal. Package-manager and manual-archive installs cannot prompt during installation; running bare `oberth` for the first time in an interactive terminal opens the exact same guide once, then never again:

1. **Agents:** shows detected coding agents (`claude`, `codex`, `cursor`, `grok`, `pi`, `omp`, `agy`) pre-checked; press Enter to wire hooks, `oberth mcp`, and the bundled skill globally, or uncheck all to skip.
2. **Attention (off by default):** choose whether to enable model-assisted anomaly triage. Picking enable stays in the same TUI session for Provider, Model, Mode, Key, and a live connectivity probe with in-page retry on failure.
3. **Feedback (off by default):** detects whether `gh` is signed in. With `gh`, offers redacted GitHub issue filing (always previewed first). Without `gh`, enables reporting through your coding agent or a prefilled browser link with zero extra CLI tools to install.
4. **Ready summary:** displays wired agents, runtime service status, Attention and feedback states, a copyable coding-agent reporting prompt when `gh` is absent, and next commands for new (`oberth init`) or existing (`oberth up --wait`) projects.

- On macOS and Linux, installer onboarding runs only on a fresh install when stderr is a terminal and `/dev/tty` is readable and writable; non-interactive shells, CI jobs, or `--no-setup` (`BERTH_INSTALL_NO_SETUP=1`) skip the TUI and wire detected agents non-interactively unless `--no-hooks` is also set.
- Upgrades (`install.sh` or `install.ps1` over an existing binary) skip the onboarding wizard, refresh hooks and the bundled skill only for agents already wired globally (preserving MCP-only and no-MCP choices), and print a two-line upgrade receipt.
- On Windows, fresh interactive installs run a PowerShell equivalent (`-NoSetup` or `BERTH_INSTALL_NO_SETUP=1` skips it).
- After first-run onboarding, adjust any piece directly with its own command: `oberth hooks`, `oberth attn config`, or `oberth feedback`. Setting `BERTH_NO_ONBOARDING=1` suppresses first-run bare `oberth` onboarding.

## Download a release manually

When you would rather not run a script, download the archive for your platform from
[Releases](https://github.com/SheathedSharp/option-berth/releases), verify `SHA256SUMS` first, then put
`oberth` in a directory on PATH:

```sh
# darwin-arm64 and v4.0.0 as an example
curl -fLO https://github.com/SheathedSharp/option-berth/releases/download/v4.0.0/option-berth-v4.0.0-darwin-arm64.tar.gz
curl -fLO https://github.com/SheathedSharp/option-berth/releases/download/v4.0.0/option-berth-v4.0.0-darwin-arm64.tar.gz.sha256
shasum -a 256 -c option-berth-v4.0.0-darwin-arm64.tar.gz.sha256
tar -xzf option-berth-v4.0.0-darwin-arm64.tar.gz
install -m 0755 option-berth-v4.0.0-darwin-arm64/oberth ~/.local/bin/oberth
```

Keeping the archive's `LICENSE`, `licenses/` and `build-manifest.json` is recommended; a manual install
does not copy them for you.

## Linux packages (.deb / .rpm)

Each release from `v1.1.2` onward publishes `.deb` and `.rpm` packages for amd64 and arm64 alongside the archives:

```sh
# Debian / Ubuntu
sudo apt install ./option-berth_4.0.0_amd64.deb
sudo apt remove option-berth

# Fedora / RHEL
sudo dnf install ./option-berth-4.0.0-1.x86_64.rpm
sudo dnf remove option-berth
```

The package puts `oberth` in `/usr/bin` and the licenses and build manifest in
`/usr/share/doc/option-berth`. A package install registers no user-level unit; only `install.sh` does.
`apt remove` / `dnf remove` do not delete `~/.option-berth` runtime
state; once you are sure it is no longer needed, run `oberth runtime service stop` and delete that directory.
arm64 uses the `_arm64.deb` and `.aarch64.rpm` file names.

## Uninstall

macOS / Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.sh | sh
```

Windows:

```powershell
irm https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.ps1 | iex
```

The uninstaller:

- Unregisters the user-level runtime service and deletes its unit file first, so the supervisor cannot
  start a binary that is about to be removed;
- Stops what is still running with `oberth runtime service stop` before touching hooks or binaries, so a stop failure never leaves hooks removed while an old process is still running;
- Runs `oberth hooks remove --agent all --global` best-effort to remove oberth's hook, MCP and managed skill entries without touching unrelated agent settings (`--keep-hooks` / `-KeepHooks` / `BERTH_INSTALL_KEEP_HOOKS=1` skips this);
- Removes `oberth`;
- Removes the licenses and build manifest the installer placed in `~/.local/share/option-berth`;
- Removes the exact line the installer wrote into a shell startup file (only that line; other PATH
  configuration is untouched).

By default it **keeps** `~/.option-berth` runtime state (database, logs, runs, configuration). When you
are sure it is no longer needed:

```sh
# macOS / Linux: remove runtime state along with the install
curl -fsSL https://raw.githubusercontent.com/SheathedSharp/option-berth/main/uninstall.sh | sh -s -- --purge-state
```

```powershell
# Windows
.\uninstall.ps1 -PurgeState
```

`--purge-state` / `-PurgeState` is irreversible; projects using `BERTH_HOME` should confirm that it
points at the directory being deleted. To keep only the PATH configuration, use
`--keep-path` / `-KeepPath`; for custom directories use `--dir` / `-Dir` and
`--data-dir` / `-DataDir`.

A manual uninstall is equivalent to:

```sh
oberth runtime service stop
rm -f ~/.local/bin/oberth
rm -rf ~/.local/share/option-berth
# Remove runtime state only when needed
rm -rf ~/.option-berth
```

Then delete the PATH line the installer added from your shell startup file.

## Upgrade

Rerun the install command for your platform to replace the binaries. Before replacing them, the installer stops any running previous runtime service (including when `--no-service` is passed); unless `--no-service` was passed, it also unloads, rewrites and starts the user-level unit so the new build is what runs. On Windows, the installer stops the running `oberth` runtime service before replacing `oberth.exe`. Pin a version with `--version` / `-Version`.

`oberth`'s first screen shows the local version; when an update exists, its footer gives the install
command for this platform and `oberth runtime service stop`. Every other terminal command that writes human
output ends with the same upgrade information as a two-line footer, once per release. You can also run
`oberth version --check` at any time. The automatic check reads release metadata only and downloads or
installs nothing: a success is cached for 5 minutes, a check that ran out of its own budget is retried
after 2 minutes, and an unreachable feed or an answer that is not a release is remembered for 30 minutes.
The first screen may wait up to 2 seconds for the answer, because that is where you asked for the
version; any other command waits at most 250 milliseconds for an answer that is already there, and
`oberth version --check` waits up to 6 seconds. `BERTH_NO_UPDATE_CHECK=1` disables the automatic notices.
When no release source answers, the first screen says the update check is unavailable and names
`oberth version --check`; no terminal path ever presents the local version as the latest.

## Channels not yet available

- **Scoop**: needs a separate bucket repository, which this repository does not maintain.
- **winget**: needs a submission to microsoft/winget-pkgs and review for every version update.
- **Chocolatey**: needs a community package repository and review, similar to winget.

The currently available paths are the scripts above, manual release downloads and the
Linux `.deb`/`.rpm`. A Windows MSI is not available yet.

## Platform boundaries

Full service scenarios are verified on **macOS / Linux**. Windows has an independent native build, smoke
tests and some fact/persistence tests, but is not full lifecycle support, and it has no user-level service
unit: there the runtime service is started with `oberth runtime service run --detach`. No platform provides
an auto-upgrade runtime service or a background updater.
