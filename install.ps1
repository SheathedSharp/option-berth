#Requires -Version 5.1
<#
.SYNOPSIS
Install the released option-berth CLI on Windows without a Go toolchain.

.DESCRIPTION
Resolves the latest engine release, downloads the Windows archive for this
machine, verifies its SHA256 sidecar, and installs oberth.exe
into %LOCALAPPDATA%\option-berth\bin. It starts no services and writes no Git data.

When the official GitHub host is unreachable, downloads fall back to a short list
of GitHub proxies. The checksum is still verified and, when it comes from a
mirror, corroborated by a second source. Set BERTH_INSTALL_MIRRORS='' to use only
the official host.

.EXAMPLE
irm https://raw.githubusercontent.com/SheathedSharp/option-berth/main/install.ps1 | iex

.EXAMPLE
.\install.ps1 -Version v1.0.0 -Dir C:\tools\berth -NoModifyPath
#>
[CmdletBinding()]
param(
    [string]$Version = $env:BERTH_INSTALL_VERSION,
    [string]$Dir = $env:BERTH_INSTALL_DIR,
    [switch]$NoModifyPath,
    [switch]$NoHooks,
    [switch]$NoSetup
)

$ErrorActionPreference = 'Stop'

function Install-Oberth {
    $repo = if ($env:BERTH_INSTALL_REPO) { $env:BERTH_INSTALL_REPO } else { 'SheathedSharp/option-berth' }
    $baseUrl = if ($env:BERTH_INSTALL_BASE_URL) { $env:BERTH_INSTALL_BASE_URL } else { "https://github.com/$repo/releases/download" }
    $latestUrl = if ($env:BERTH_INSTALL_LATEST_URL) { $env:BERTH_INSTALL_LATEST_URL } else { "https://api.github.com/repos/$repo/releases/latest" }
    $mirrorSetting = if ($null -ne $env:BERTH_INSTALL_MIRRORS) {
        $env:BERTH_INSTALL_MIRRORS
    }
    else {
        'https://ghfast.top https://gh-proxy.com'
    }
    $mirrors = @($mirrorSetting -split '\s+' | Where-Object { $_ } | ForEach-Object { $_.TrimEnd('/') })
    $officialReachable = $true
    if ($mirrors.Count -gt 0 -and -not $env:BERTH_INSTALL_BASE_URL) {
        try {
            $null = Invoke-WebRequest -Uri "https://github.com/$repo/releases/latest" -Method Head `
                -UseBasicParsing -MaximumRedirection 0 -TimeoutSec 5 -ErrorAction Stop
        }
        catch {
            $resp = $_.Exception.Response
            if (-not $resp) { $officialReachable = $false }
        }
    }
    $mirrorAssetBases = @($mirrors | ForEach-Object { "$_/https://github.com/$repo/releases/download" })
    $assetBases = if ($officialReachable) { @($baseUrl) + $mirrorAssetBases } else { $mirrorAssetBases + @($baseUrl) }
    $latestUrls = @()
    if ($officialReachable) {
        $latestUrls += $latestUrl
        if (-not $env:BERTH_INSTALL_LATEST_URL) {
            # The API and the redirect are different hosts; keep both.
            $latestUrls += "https://github.com/$repo/releases/latest"
        }
    }
    $latestUrls += @($mirrors | ForEach-Object { "$_/https://github.com/$repo/releases/latest" })
    if (-not $officialReachable) {
        $latestUrls += $latestUrl
    }

    if ($env:OS -ne 'Windows_NT') {
        throw 'this installer is for Windows; use install.sh on macOS or Linux'
    }

    $architecture = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture
    switch ($architecture) {
        'X64' { $arch = 'amd64' }
        'Arm64' { $arch = 'arm64' }
        default { throw "unsupported architecture: $architecture" }
    }

    if (-not $Version) {
        foreach ($candidate in $latestUrls) {
            try {
                $response = Invoke-WebRequest -Uri $candidate -UseBasicParsing -MaximumRedirection 5 `
                    -TimeoutSec 20 -Headers @{ 'User-Agent' = 'option-berth-installer' }
            }
            catch {
                continue
            }
            $tag = $null
            try { $tag = ($response.Content | ConvertFrom-Json).tag_name } catch { }
            if (-not $tag) {
                # A mirror answers releases/latest with a redirect to the tag page.
                $last = $response.BaseResponse
                $finalUri = if ($last.PSObject.Properties['ResponseUri']) { $last.ResponseUri } else { $last.RequestMessage.RequestUri }
                if ($finalUri) { $tag = "$finalUri".TrimEnd('/').Split('/')[-1] }
            }
            if ($tag -and $tag -match '^v?\d+\.\d+\.\d+$') {
                $Version = $tag
                break
            }
        }
        if (-not $Version -and -not $env:BERTH_INSTALL_LATEST_URL) {
            # jsDelivr mirrors the repository file and is reachable from hosts
            # where the GitHub API is not.
            try {
                $body = Invoke-RestMethod -Uri "https://cdn.jsdelivr.net/gh/$repo@main/VERSION" `
                    -UseBasicParsing -TimeoutSec 20
                if ("$body".Trim() -match '^\d+\.\d+\.\d+$') { $Version = "v$("$body".Trim())" }
            }
            catch { }
        }
        if (-not $Version) {
            throw 'could not resolve the latest release from any source; pass -Version vX.Y.Z'
        }
    }
    if ($Version -notmatch '^v?\d+\.\d+\.\d+$') {
        throw "invalid version: $Version"
    }
    if ($Version -notmatch '^v') {
        $Version = "v$Version"
    }

    if (-not $Dir) {
        $Dir = if ($env:LOCALAPPDATA) { Join-Path $env:LOCALAPPDATA 'option-berth\bin' } else { Join-Path $HOME '.local\bin' }
    }
    $DataDir = if ($env:BERTH_INSTALL_DATA_DIR) {
        $env:BERTH_INSTALL_DATA_DIR
    }
    elseif ($env:LOCALAPPDATA) {
        Join-Path $env:LOCALAPPDATA 'option-berth'
    }
    else {
        Join-Path $HOME '.local\share\option-berth'
    }

    function Invoke-Download {
        param([string]$Relative, [string]$Destination, [int]$TimeoutSec)
        foreach ($base in $assetBases) {
            $url = "$base/$Relative"
            Write-Host "install:   $url"
            try {
                Invoke-WebRequest -Uri $url -OutFile $Destination -UseBasicParsing -TimeoutSec $TimeoutSec
                return $true
            }
            catch {
                if (Test-Path -LiteralPath $Destination) {
                    Remove-Item -LiteralPath $Destination -Force -ErrorAction SilentlyContinue
                }
            }
        }
        return $false
    }

    $archive = "option-berth-$Version-windows-$arch.zip"
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ('berth-install-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "install: $repo $Version (windows/$arch)"
        $archivePath = Join-Path $tmp $archive

        # Fetch the sidecar first. The official one is authoritative; a mirror
        # checksum must be confirmed by a second, different source before the
        # archive from that mirror is trusted.
        $expected = $null
        $index = 0
        foreach ($base in $assetBases) {
            $sumPath = Join-Path $tmp "checksum.$index"
            $index++
            try {
                Invoke-WebRequest -Uri "$base/$Version/$archive.sha256" -OutFile $sumPath `
                    -UseBasicParsing -TimeoutSec 20
            }
            catch { continue }
            $line = ([string](Get-Content -Raw $sumPath)).Trim()
            if ($line -notmatch '^([0-9a-fA-F]{64})\s+\*?(.+)$') { continue }
            $digest = $Matches[1]
            $recorded = $Matches[2]
            if ($recorded -ne $archive) { continue }
            if (-not $expected) {
                $expected = $digest
                if ($base -eq $baseUrl) { break }
            }
            elseif ($digest -ne $expected) {
                throw "checksum sources disagree for ${archive}: $base reports $digest"
            }
            else {
                break
            }
        }
        if (-not $expected) {
            throw 'could not download a valid checksum from any source'
        }

        if (-not (Invoke-Download -Relative "$Version/$archive" -Destination $archivePath -TimeoutSec 30)) {
            Write-Host 'install: no source was fast enough; retrying without the short timeout'
            if (-not (Invoke-Download -Relative "$Version/$archive" -Destination $archivePath -TimeoutSec 900)) {
                throw "could not download $archive from any source"
            }
        }
        $actual = (Get-FileHash -Algorithm SHA256 -Path $archivePath).Hash
        if ($actual -ne $expected) {
            throw "SHA256 mismatch for $archive"
        }

        Expand-Archive -Path $archivePath -DestinationPath $tmp -Force
        $root = Join-Path $tmp "option-berth-$Version-windows-$arch"
        foreach ($name in 'oberth.exe') {
            if (-not (Test-Path -LiteralPath (Join-Path $root $name) -PathType Leaf)) {
                throw "archive is missing $name"
            }
        }

        $installed = Join-Path $Dir 'oberth.exe'
        $isUpgrade = Test-Path -LiteralPath $installed -PathType Leaf
        $prevVersion = ''
        if ($isUpgrade) {
            try {
                $verLine = (& $installed --version 2>$null) -join ' '
                $parts = @($verLine -split '\s+' | Where-Object { $_ })
                if ($parts.Count -ge 2) { $prevVersion = $parts[1] }
            }
            catch { }
            # Stop any running runtime service with the existing CLI before replacing
            # oberth.exe so locked-binary upgrades (including v3 -> v4) succeed cleanly.
            try {
                & $installed runtime service stop --json *> $null
            }
            catch { }
        }

        # A running executable is locked on Windows; refuse before replacing
        # either file so the install cannot end up half old and half new.
        $running = @(Get-Process -Name 'oberth' -ErrorAction SilentlyContinue)
        if ($running.Count) {
            throw 'oberth is running; stop its services before installing'
        }

        New-Item -ItemType Directory -Force -Path $Dir | Out-Null
        foreach ($name in 'oberth.exe') {
            $target = Join-Path $Dir $name
            try {
                Copy-Item -LiteralPath (Join-Path $root $name) -Destination $target -Force
            }
            catch {
                throw "could not replace $target; stop any running oberth service and try again"
            }
        }

        # Keep the licence and per-target notices beside the installed binaries.
        New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
        $licence = Join-Path $root 'LICENSE'
        if (Test-Path -LiteralPath $licence -PathType Leaf) {
            Copy-Item -LiteralPath $licence -Destination (Join-Path $DataDir 'LICENSE') -Force
        }
        $notices = Join-Path $root 'licenses'
        if (Test-Path -LiteralPath $notices -PathType Container) {
            New-Item -ItemType Directory -Force -Path (Join-Path $DataDir 'licenses') | Out-Null
            Copy-Item -Path (Join-Path $notices '*') -Destination (Join-Path $DataDir 'licenses') -Recurse -Force
        }
        $manifest = Join-Path $root 'build-manifest.json'
        if (Test-Path -LiteralPath $manifest -PathType Leaf) {
            Copy-Item -LiteralPath $manifest -Destination (Join-Path $DataDir 'build-manifest.json') -Force
        }
    }
    finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }

    Write-Host "installed  $Dir"
    Write-Host "notices    $DataDir"
    if ($NoModifyPath -or $env:NO_MODIFY_PATH -eq '1') {
        Write-Host "PATH       not modified. Add this directory to PATH: $Dir"
    }
    else {
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $entries = @($userPath -split ';' | Where-Object { $_ })
        if ($entries -notcontains $Dir) {
            [Environment]::SetEnvironmentVariable('Path', (($entries + $Dir) -join ';'), 'User')
            Write-Host "PATH       added $Dir to the user PATH - open a new terminal to use it"
        }
        else {
            Write-Host "PATH       $Dir is already on the user PATH - nothing changed"
        }
    }

    Write-Host ''
    $installed = Join-Path $Dir 'oberth.exe'
    & $installed version
    if ($LASTEXITCODE -ne 0) {
        throw "installed $installed, but it did not run"
    }

    $skipHooks = $NoHooks -or $env:BERTH_INSTALL_NO_HOOKS -eq '1'
    $hasOnboard = $false
    try {
        & $installed __onboard --help *> $null
        if ($LASTEXITCODE -eq 0) { $hasOnboard = $true }
    }
    catch {
        $hasOnboard = $false
    }

    if ($skipHooks) {
        Write-Host 'hooks      skipped (-NoHooks)'
    }
    elseif ($isUpgrade -and $hasOnboard) {
        # Handled silently in the post-upgrade refresh below.
    }
    else {
        $hasHooksInstall = $false
        $hasInitHooks = $false
        try {
            $helpOut = (& $installed hooks install --help 2>$null) -join "`n"
            if ($LASTEXITCODE -eq 0 -and $helpOut -match 'detected') {
                $hasHooksInstall = $true
            }
        }
        catch {
            $hasHooksInstall = $false
        }
        if (-not $hasHooksInstall) {
            try {
                $helpOut = (& $installed init-hooks --help 2>$null) -join "`n"
                if ($LASTEXITCODE -eq 0 -and $helpOut -match 'detected') {
                    $hasInitHooks = $true
                }
            }
            catch {
                $hasInitHooks = $false
            }
        }
        if ($hasHooksInstall) {
            try {
                & $installed hooks install --agent detected --global
                if ($LASTEXITCODE -ne 0) {
                    Write-Warning "hooks install failed (installation still succeeded); run ``$installed hooks install --agent detected --global``"
                }
            }
            catch {
                Write-Warning "hooks install failed (installation still succeeded): $($_.Exception.Message)"
            }
        }
        elseif ($hasInitHooks) {
            try {
                & $installed init-hooks --agent detected --global
                if ($LASTEXITCODE -ne 0) {
                    Write-Warning "hooks init-hooks failed (installation still succeeded); run ``$installed init-hooks --agent detected --global``"
                }
            }
            catch {
                Write-Warning "hooks init-hooks failed (installation still succeeded): $($_.Exception.Message)"
            }
        }
        else {
            Write-Warning 'hooks not run: this release predates hooks installation; upgrade and rerun, or pass -NoHooks'
        }
    }

    # First-time installs prompt interactively on a real console; upgrades skip
    # the wizard, silently refresh already-wired hooks/skills, and print a short
    # upgrade receipt.
    $skipSetup = $NoSetup -or $env:BERTH_INSTALL_NO_SETUP -eq '1'
    if ($isUpgrade) {
        if ($hasOnboard) {
            Write-Host ''
            $upArgs = @('__onboard', '--upgrade')
            if ($prevVersion) { $upArgs += @('--from', $prevVersion) }
            if ($skipHooks) { $upArgs += '--no-hooks' }
            try {
                & $installed @upArgs
                if ($LASTEXITCODE -ne 0) {
                    Write-Warning "upgrade refresh exited $LASTEXITCODE (binary updated)"
                }
            }
            catch {
                Write-Warning 'upgrade post-upgrade refresh did not complete (binary updated)'
            }
        }
    }
    elseif ($skipSetup) {
        if ($hasOnboard) {
            try { & $installed __onboard --mark-skipped *> $null } catch { }
        }
        Write-Host "onboarding skipped (-NoSetup); adjust anytime with 'oberth hooks', 'oberth attn config', or 'oberth feedback'"
    }
    elseif ($env:CI) {
        Write-Host 'onboarding skipped (CI)'
    }
    elseif ([Environment]::UserInteractive -and -not [Console]::IsInputRedirected -and -not [Console]::IsOutputRedirected) {
        try {
            $useColor = -not [string]::IsNullOrEmpty($env:TERM) -and $env:TERM -ne 'dumb'
            if ($null -ne $env:NO_COLOR) { $useColor = $false }
            function Write-CardOpen([string]$Title) {
                if ($useColor) {
                    Write-Host ('+- ' + $Title + ' ' + ('-' * 36)) -ForegroundColor DarkGray
                }
                else {
                    Write-Host ('+- ' + $Title + ' ' + ('-' * 36))
                }
            }
            function Write-CardLine([string]$Text, [string]$Color = '') {
                if ($useColor -and $Color) {
                    Write-Host '|  ' -NoNewline -ForegroundColor DarkGray
                    Write-Host $Text -ForegroundColor $Color
                }
                else {
                    Write-Host "|  $Text"
                }
            }
            function Write-CardClose() {
                if ($useColor) {
                    Write-Host ('+' + ('-' * 64)) -ForegroundColor DarkGray
                }
                else {
                    Write-Host ('+' + ('-' * 64))
                }
            }

            $agentsSummary = "none detected (run 'oberth hooks' anytime)"
            if ($skipHooks) {
                $agentsSummary = 'skipped (-NoHooks)'
            }
            else {
                try {
                    $probes = (& $installed hooks status --json 2>$null) -join "`n" | ConvertFrom-Json
                    $wired = @($probes | Where-Object { $_.hook_configured_global -or $_.mcp_configured -or $_.skill_configured_global } | ForEach-Object { $_.slug })
                    if ($wired.Count -gt 0) {
                        $agentsSummary = ($wired -join ', ') + ' (hooks · mcp · skill)'
                    }
                }
                catch { }
            }
            $attnSummary = 'off (run ''oberth attn'' anytime)'
            $fbSummary = 'off (run ''oberth feedback'' anytime)'

            Write-Host ''
            Write-Host "option-berth $Version - 2 quick optional choices (press Ctrl-C to stop anytime)"
            Write-Host ''

            # [1/2] Attention
            $attnStatus = $null
            try { $attnStatus = (& $installed attn status --json 2>$null) -join "`n" | ConvertFrom-Json } catch { }
            if ($null -ne $attnStatus) {
                Write-CardOpen '1/2 - Attention (optional, off by default)'
                if ($attnStatus.enabled) {
                    $attnModel = if ($attnStatus.model) { " ($($attnStatus.model))" } else { '' }
                    Write-CardLine "Already on$attnModel. Run 'oberth attn' anytime to change." 'Green'
                    $attnSummary = "on$attnModel"
                }
                else {
                    Write-CardLine 'Uses a small model to watch background services and alert your coding agent'
                    Write-CardLine 'only when an issue affects its work. Never sends source code or secrets.'
                    $ans = Read-Host '|  > Enable Attention now? [y/N]'
                    if ($ans -match '^(?i)y(es)?$') {
                        while ($true) {
                            $preset = (Read-Host '|  > Provider (openrouter, typesafe, openai, anthropic, ollama, or custom) [openai]').Trim()
                            if (-not $preset) { $preset = 'openai' }
                            $cfgArgs = @('attn', 'config')
                            $needsKey = $true
                            if ($preset -eq 'custom') {
                                $endpoint = (Read-Host '|  > Endpoint URL').Trim()
                                $protocol = (Read-Host '|  > Protocol (openai_chat, anthropic, decisions) [openai_chat]').Trim()
                                if (-not $protocol) { $protocol = 'openai_chat' }
                                $modelName = (Read-Host '|  > Model name').Trim()
                                $cfgArgs += @('--endpoint', $endpoint, '--protocol', $protocol, '--model', $modelName)
                                if ($endpoint -match '^https?://(127\.0\.0\.1|localhost|\[::1\])(:|/)') { $needsKey = $false }
                            }
                            else {
                                $cfgArgs += @('--preset', $preset)
                                $modelName = (Read-Host '|  > Model name (press Enter for preset default)').Trim()
                                if ($modelName) { $cfgArgs += @('--model', $modelName) }
                                if ($preset -eq 'ollama') { $needsKey = $false }
                            }
                            if ($needsKey) {
                                $sec = Read-Host '|  > API key (input hidden)' -AsSecureString
                                $bstr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($sec)
                                try { $plainKey = [Runtime.InteropServices.Marshal]::PtrToStringAuto($bstr) } finally { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($bstr) }
                                $cfgArgs += '--key-stdin'
                                $plainKey | & $installed @cfgArgs
                            }
                            else {
                                & $installed @cfgArgs
                            }
                            if ($LASTEXITCODE -eq 0) {
                                & $installed attn on | Out-Null
                                Write-CardLine 'Attention is on.' 'Green'
                                $attnSummary = 'on'
                                break
                            }
                            $retry = Read-Host '|  > Connection check failed. Try again? [y/N]'
                            if ($retry -notmatch '^(?i)y(es)?$') {
                                Write-CardLine "Skipped Attention (run 'oberth attn' anytime)."
                                break
                            }
                        }
                    }
                    else {
                        Write-CardLine "Skipped Attention (run 'oberth attn' anytime)."
                    }
                }
                Write-CardClose
                Write-Host ''
            }

            # [2/2] Feedback
            $fbStatus = $null
            try { $fbStatus = (& $installed feedback status --json 2>$null) -join "`n" | ConvertFrom-Json } catch { }
            if ($null -ne $fbStatus) {
                Write-CardOpen '2/2 - Help improve option-berth (optional, off by default)'
                if ($fbStatus.disabled_by_env) {
                    Write-CardLine 'Disabled by BERTH_NO_FEEDBACK.'
                    $fbSummary = 'disabled by BERTH_NO_FEEDBACK'
                }
                elseif ($fbStatus.decision -eq 'enabled') {
                    Write-CardLine "Already enabled. Run 'oberth feedback' anytime to change." 'Green'
                    $fbSummary = 'enabled'
                }
                elseif ($fbStatus.channel -eq 'gh') {
                    $who = if ($fbStatus.github.account) { "GitHub CLI (@$($fbStatus.github.account))" } else { 'GitHub CLI (gh)' }
                    Write-CardLine "Found $who." 'Cyan'
                    Write-CardLine 'When oberth itself hits a bug, it can file a short, redacted GitHub issue'
                    Write-CardLine 'under your account - it always shows the exact text and asks first.'
                    $ans = Read-Host '|  > Allow bug reports via gh? [y/N]'
                    if ($ans -match '^(?i)y(es)?$') {
                        & $installed feedback on | Out-Null
                        Write-CardLine 'Enabled improvement reports via gh.' 'Green'
                        $fbSummary = 'enabled (gh)'
                    }
                    else {
                        & $installed feedback off | Out-Null
                        Write-CardLine 'Kept improvement reports off.'
                    }
                }
                else {
                    Write-CardLine "GitHub CLI (gh) isn't set up here - no need to install it." 'Cyan'
                    Write-CardLine 'You can still send a redacted report through your coding agent or a browser link.'
                    $ans = Read-Host '|  > Enable feedback and show how to report with your coding agent? [y/N]'
                    if ($ans -match '^(?i)y(es)?$') {
                        & $installed feedback on | Out-Null
                        Write-CardLine 'Report a bug with your coding agent (Claude Code, Codex, Cursor, ...):' 'Green'
                        Write-CardLine '  Ask: "Run ''oberth feedback report --dry-run'' and help me file the redacted issue at SheathedSharp/option-berth."'
                        Write-CardLine 'Or open a prefilled issue in your browser anytime:'
                        Write-CardLine '  oberth feedback report --open'
                        $fbSummary = 'enabled (coding agent / browser)'
                    }
                    else {
                        & $installed feedback off | Out-Null
                        Write-CardLine 'Kept improvement reports off.'
                    }
                }
                Write-CardClose
                Write-Host ''
            }

            Write-CardOpen 'Ready'
            Write-CardLine "agents     $agentsSummary"
            Write-CardLine "attention  $attnSummary"
            Write-CardLine "feedback   $fbSummary"
            Write-CardLine "new repo   cd <project> && oberth init" 'Green'
            Write-CardLine "existing   cd <project> && oberth up --wait" 'Green'
            Write-CardLine "Check or change settings anytime: 'oberth hooks', 'oberth attn config', 'oberth feedback'."
            Write-CardClose
        }
        catch {
            Write-Warning "onboarding did not complete (installation still succeeded); adjust anytime with 'oberth hooks', 'oberth attn config', or 'oberth feedback'"
        }
    }
    else {
        Write-Host "onboarding skipped (non-interactive); run 'oberth' in a terminal to finish setup"
    }
}

try {
    Install-Oberth
}
catch {
    throw "install failed: $($_.Exception.Message)"
}
