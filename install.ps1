#requires -Version 5.1
<#
.SYNOPSIS
Install the Windows ssho client without requiring elevation.
.DESCRIPTION
Windows amd64 only; supports PowerShell 5.1 and 7. Updates the first ssho.exe
on PATH; otherwise install to %LOCALAPPDATA%\ssho\bin. Add a new or explicit
install directory to the user and current session PATH. Verify SHA256SUMS and executable version before
replacement. Never modify system PATH, profiles or execution
policy; never elevate or create versioned backups. The installer stops the account daemon
before replacement after reviewing its tasks.
If replacement fails because the executable is in use, close its remaining clients and retry.
.PARAMETER Version
Published X.Y.Z version or oX.Y.Z plan9 version. Defaults to the latest stable release.
.EXAMPLE
.\install.ps1 -Version 0.3.4
#>
[CmdletBinding()]
param([string]$Version = '', [string]$Path = '')

function Get-SshoArchitecture {
    if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
        throw 'This installer supports Windows only; use install.sh on Linux or Apple Silicon macOS.'
    }
    if ([Environment]::OSVersion.Version.Build -lt 22000) {
        throw 'Windows 11 / Server 2025 or newer required.'
    }
    # OS architecture, not the bitness of the PowerShell process. The fallback
    # covers Windows PowerShell hosts without RuntimeInformation available.
    try { $architecture = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() }
    catch {
        $architecture = $env:PROCESSOR_ARCHITEW6432
        if (-not $architecture) { $architecture = $env:PROCESSOR_ARCHITECTURE }
    }
    switch ($architecture) {
        { $_ -in 'X64', 'AMD64' } { return 'amd64' }
        default { throw "Unsupported Windows architecture: $architecture (requires amd64; ARM is not supported)." }
    }
}

function Save-SshoResponse($Content, [string]$Destination, [long]$Limit,
        [Threading.CancellationToken]$Token, [string]$Activity) {
    $total = $Content.Headers.ContentLength
    if ($total -gt $Limit) { throw "Download exceeds $Limit bytes." }
    $body = $Content.ReadAsStreamAsync()
    $body.Wait($Token)
    $inputStream = $body.GetAwaiter().GetResult()
    $outputStream = [IO.File]::Create($Destination)
    $shown = $false
    try {
        $buffer = New-Object byte[] 65536
        $received = 0L
        $clock = [Diagnostics.Stopwatch]::StartNew()
        $lastUpdate = -200
        while ($true) {
            $read = $inputStream.ReadAsync($buffer, 0, $buffer.Length, $Token)
            # Waiting with the token also bounds reads on .NET Framework.
            $read.Wait($Token)
            $count = $read.GetAwaiter().GetResult()
            if ($count -eq 0) { break }
            $received += $count
            if ($received -gt $Limit) { throw "Download exceeds $Limit bytes." }
            $outputStream.Write($buffer, 0, $count)
            if ($clock.ElapsedMilliseconds - $lastUpdate -ge 200) {
                $percent = -1
                if ($total -gt 0) { $percent = [int][Math]::Min(100, [Math]::Floor(100.0 * $received / $total)) }
                Write-Progress -Activity $Activity -Status "$received bytes received" -PercentComplete $percent
                $shown = $true
                $lastUpdate = $clock.ElapsedMilliseconds
            }
        }
    } finally {
        $outputStream.Dispose()
        if ($shown) { Write-Progress -Activity $Activity -Completed }
    }
}

function Receive-SshoFile([uri]$Uri, [string]$Destination, [long]$Limit = [int]::MaxValue) {
    Add-Type -AssemblyName System.Net.Http
    $oldTls = [Net.ServicePointManager]::SecurityProtocol
    $handler = New-Object Net.Http.HttpClientHandler
    $handler.AllowAutoRedirect = $false
    $client = New-Object Net.Http.HttpClient($handler)
    $client.Timeout = [TimeSpan]::FromSeconds(180)
    $timeout = [Threading.CancellationTokenSource]::new($client.Timeout)
    try {
        [Net.ServicePointManager]::SecurityProtocol = $oldTls -bor [Net.SecurityProtocolType]::Tls12
        for ($redirect = 0; $redirect -le 10; $redirect++) {
            if (-not $Uri.IsAbsoluteUri -or $Uri.Scheme -ne 'https') {
                throw 'Downloads and redirects must use HTTPS.'
            }
            if ($redirect -eq 0) {
                $activity = "Downloading $($Uri.Segments[-1])"
                Write-Host $activity
            }
            $response = $client.GetAsync($Uri, [Net.Http.HttpCompletionOption]::ResponseHeadersRead, $timeout.Token).GetAwaiter().GetResult()
            try {
                if ([int]$response.StatusCode -in 301, 302, 303, 307, 308) {
                    if (-not $response.Headers.Location) { throw 'Redirect has no Location header.' }
                    $Uri = New-Object Uri($Uri, $response.Headers.Location)
                    continue
                }
                $null = $response.EnsureSuccessStatusCode()
                Save-SshoResponse $response.Content $Destination $Limit $timeout.Token $activity
                return
            } finally { $response.Dispose() }
        }
        throw 'Too many download redirects.'
    } finally {
        $timeout.Dispose()
        $client.Dispose()
        $handler.Dispose()
        [Net.ServicePointManager]::SecurityProtocol = $oldTls
    }
}

function Read-SshoBinaryVersion([string]$Path) {
    $lines = @(& $Path --version 2>$null)
    if ($LASTEXITCODE -ne 0) { throw "Version check failed: $Path" }
    return ($lines -join "`n")
}

function Get-SshoSha256([string]$Path) {
    $sha256 = [Security.Cryptography.SHA256]::Create()
    try {
        $stream = [IO.File]::OpenRead($Path)
        try { return [BitConverter]::ToString($sha256.ComputeHash($stream)).Replace('-', '') }
        finally { $stream.Dispose() }
    } finally { $sha256.Dispose() }
}

function Get-SshoInstallDirectory([ref]$FoundOnPath) {
    $command = Get-Command ssho.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($FoundOnPath) { $FoundOnPath.Value = [bool]$command }
    if ($command) { return [IO.Path]::GetDirectoryName($command.Path) }
    $localAppData = [Environment]::GetFolderPath('LocalApplicationData')
    if (-not $localAppData) { throw 'Cannot find LocalAppData.' }
    return Join-Path $localAppData 'ssho\bin'
}

function Add-SshoPathDirectory([string]$Path, [string]$Directory) {
    $normalized = $Directory.Replace('/', '\').TrimEnd('\')
    foreach ($entry in ($Path -split ';')) {
        $expanded = [Environment]::ExpandEnvironmentVariables($entry.Trim().Trim('"'))
        if ($expanded.Replace('/', '\').TrimEnd('\') -ieq $normalized) { return $Path }
    }
    if ([string]::IsNullOrEmpty($Path)) { return $Directory }
    return $Path.TrimEnd(';') + ';' + $Directory
}

function Install-Ssho([string]$Version = '', [string]$Path = '') {
    $ErrorActionPreference = 'Stop'
    $versionPattern = '(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
    $tagPrefix = 'v'
    if ($Version.StartsWith('o')) {
        $tagPrefix = 'o'
        $Version = $Version.Substring(1)
    }
    if ($Version -and $Version -cnotmatch "\A$versionPattern\z") {
        throw 'Version must be X.Y.Z or oX.Y.Z.'
    }
    $architecture = Get-SshoArchitecture
    $foundOnPath = $false
    if ($Path) {
        if ($Path -notmatch '\A([A-Za-z]:[\\/]|\\\\)') { throw 'Installation path must be absolute.' }
        $target = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Path)
        $directory = [IO.Path]::GetDirectoryName($target)
    } else {
        $directory = Get-SshoInstallDirectory ([ref]$foundOnPath)
        $directory = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($directory)
        $target = Join-Path $directory 'ssho.exe'
    }
    $existing = Get-Item -LiteralPath $target -Force -ErrorAction SilentlyContinue
    if ($existing -and ($existing.PSIsContainer -or ($existing.Attributes -band [IO.FileAttributes]::ReparsePoint))) {
        throw 'Installation target is a directory or reparse point; installation unchanged.'
    }
    $temp = Join-Path ([IO.Path]::GetTempPath()) ('ssho-install-' + [Guid]::NewGuid().ToString('N'))
    $null = [IO.Directory]::CreateDirectory($temp)
    try {
        $releases = 'https://github.com/jay-waves/sshore/releases'
        $manifestUrl = "$releases/latest/download/SHA256SUMS"
        if ($Version) { $manifestUrl = "$releases/download/$tagPrefix$Version/SHA256SUMS" }
        $manifest = Join-Path $temp 'SHA256SUMS'
        Receive-SshoFile $manifestUrl $manifest
        $entries = @(
            foreach ($line in [IO.File]::ReadAllLines($manifest)) {
                if ($line -cmatch "\A(?<hash>[0-9a-fA-F]{64})[ `t]+\*?(?<asset>ssho_(?<prefix>o?)(?<version>$versionPattern)_windows_(?<arch>amd64)\.zip)\z") {
                    $assetPrefix = if ($Matches.prefix) { 'o' } else { 'v' }
                    if ($Matches.arch -eq $architecture -and $assetPrefix -eq $tagPrefix -and (-not $Version -or $Matches.version -eq $Version)) {
                        [pscustomobject]@{ Hash = $Matches.hash; Asset = $Matches.asset; Version = $Matches.version; Prefix = $assetPrefix }
                    }
                }
            }
        )
        if ($entries.Count -ne 1) { throw 'Missing, invalid, or duplicate Windows checksum entry.' }
        $entry = $entries[0]
        $Version = $entry.Version
        $archivePath = Join-Path $temp 'release.zip'
        Receive-SshoFile "$releases/download/$($entry.Prefix)$Version/$($entry.Asset)" $archivePath
        if ((Get-SshoSha256 $archivePath) -ine $entry.Hash) {
            throw 'SHA256 mismatch; installation unchanged.'
        }
        # Windows PowerShell 5.1 does not automatically load the ZIP core assembly.
        Add-Type -AssemblyName System.IO.Compression
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        $archive = [IO.Compression.ZipFile]::OpenRead($archivePath)
        $payload = Join-Path $temp 'ssho.exe'
        $windivertDllPayload = Join-Path $temp 'WinDivert.dll'
        $windivertSysPayload = Join-Path $temp 'WinDivert64.sys'
        $windivertLicensePayload = Join-Path $temp 'WinDivert-LICENSE.txt'
        $windivertReadmePayload = Join-Path $temp 'WinDivert-README.txt'
        try {
            # Never extract archive paths: copy only one exact root executable.
            $executables = @($archive.Entries | Where-Object { $_.FullName -ceq 'ssho.exe' })
            if ($executables.Count -ne 1) { throw 'Release ZIP must contain exactly one root ssho.exe.' }
            $source = $executables[0].Open()
            try {
                $output = [IO.File]::Create($payload)
                try { $source.CopyTo($output) } finally { $output.Dispose() }
            } finally { $source.Dispose() }
            $windivertNames = @('WinDivert.dll', 'WinDivert64.sys', 'WinDivert-LICENSE.txt', 'WinDivert-README.txt')
            $windivertEntries = @(
                foreach ($name in $windivertNames) {
                    $matches = @($archive.Entries | Where-Object { $_.FullName -ceq $name })
                    if ($matches.Count -gt 1) { throw "Release ZIP contains duplicate $name entries." }
                    if ($matches.Count -eq 1) { [pscustomobject]@{ Name = $name; Entry = $matches[0] } }
                }
            )
            if ($windivertEntries.Count -ne $windivertNames.Count) {
                throw 'Release ZIP must contain all four root WinDivert runtime and notice files.'
            }
            $windivertPayloads = @{
                'WinDivert.dll' = $windivertDllPayload
                'WinDivert64.sys' = $windivertSysPayload
                'WinDivert-LICENSE.txt' = $windivertLicensePayload
                'WinDivert-README.txt' = $windivertReadmePayload
            }
            foreach ($item in $windivertEntries) {
                $source = $item.Entry.Open()
                try {
                    $output = [IO.File]::Create($windivertPayloads[$item.Name])
                    try { $source.CopyTo($output) } finally { $output.Dispose() }
                } finally { $source.Dispose() }
            }
        } finally { $archive.Dispose() }

        $null = [IO.Directory]::CreateDirectory($directory)
        $existing = Get-Item -LiteralPath $target -Force -ErrorAction SilentlyContinue
        if ($existing -and ($existing.PSIsContainer -or ($existing.Attributes -band [IO.FileAttributes]::ReparsePoint))) {
            throw 'Installation target is a directory or reparse point; installation unchanged.'
        }
        if ((Read-SshoBinaryVersion $payload) -cne "ssho $Version") {
            throw 'Binary version does not match release; installation unchanged.'
        }
        $windivertRuntimeFiles = @(
            [pscustomobject]@{ Path = $windivertDllPayload; Name = 'WinDivert.dll' }
            [pscustomobject]@{ Path = $windivertSysPayload; Name = 'WinDivert64.sys' }
            [pscustomobject]@{ Path = $windivertLicensePayload; Name = 'WinDivert-LICENSE.txt' }
            [pscustomobject]@{ Path = $windivertReadmePayload; Name = 'WinDivert-README.txt' }
        )
        foreach ($runtime in $windivertRuntimeFiles) {
            $runtimeTarget = Join-Path $directory $runtime.Name
            $runtimeStage = Join-Path $directory ('.runtime-' + [Guid]::NewGuid().ToString('N') + '.tmp')
            [IO.File]::Copy($runtime.Path, $runtimeStage)
            if (Test-Path -LiteralPath $runtimeTarget) {
                [IO.File]::Replace($runtimeStage, $runtimeTarget, [System.Management.Automation.Language.NullString]::Value)
            } else {
                [IO.File]::Move($runtimeStage, $runtimeTarget)
            }
        }
        & $payload install --apply ":$target"
        if ($LASTEXITCODE -ne 0) { throw "Installation stopped (installer exit code $LASTEXITCODE). See the error above." }
        Write-Host "Installed ssho $($entry.Prefix)$Version`: $target"
        if ($Path -or -not $foundOnPath) {
            try {
                $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
                $updatedPath = Add-SshoPathDirectory $userPath $directory
                if ($updatedPath -cne $userPath) {
                    [Environment]::SetEnvironmentVariable('Path', $updatedPath, 'User')
                }
                $env:Path = Add-SshoPathDirectory $env:Path $directory
            } catch {
                throw "Installed successfully, but PATH setup failed. Add '$directory' to your user PATH manually. $($_.Exception.Message)"
            }
            Write-Host 'Added to user and current session PATH. Restart other terminals to use ssho.'
        }
        if (-not (Get-Service -Name WinFsp.Launcher -ErrorAction SilentlyContinue)) {
            Write-Warning 'Optional for mount: download WinFsp from https://winfsp.dev/rel/'
        }
        Write-Host 'SHA256 verified. Managed SSH connections deploy the matching server automatically.'

    } finally {
        [IO.Directory]::Delete($temp, $true)
    }
}

# Dot-sourcing loads helpers for offline tests.
if ($MyInvocation.InvocationName -ne '.') {
    Install-Ssho -Version $Version -Path $Path
}
