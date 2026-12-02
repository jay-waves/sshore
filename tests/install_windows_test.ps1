# Offline installer regression tests; no Pester dependency or real release downloads.
# Windows CI runs this with both Windows PowerShell 5.1 and PowerShell 7.
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot '..\install.ps1')
$root = Join-Path ([IO.Path]::GetTempPath()) ('sshore-installer-test-' + [Guid]::NewGuid().ToString('N'))
$oldPath = $env:PATH
$pathTargets = @('Process')
if ([Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT) { $pathTargets += 'User', 'Machine' }
$paths = @{}
foreach ($scope in $pathTargets) { $paths[$scope] = [Environment]::GetEnvironmentVariable('Path', $scope) }
$script:TestArchitecture = 'amd64'
$script:Downloads = @()

function Assert-True($Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}
function Assert-Fails([scriptblock]$Action, [string]$Message) {
    try { & $Action } catch {
        Assert-True ($_.Exception.Message -like "*$Message*") "Unexpected failure: $_"
        return
    }
    throw "Expected failure: $Message"
}
# Simulate the optional launcher service on either test host.
function Get-Service([string]$Name) { if ($Name -eq 'WinFsp.Launcher' -and $script:HasWinFsp) { return $true } }
function Get-SshoreArchitecture { return $script:TestArchitecture }
function Get-FileHash { throw 'Get-FileHash is unavailable in this session' }
function Receive-SshoreFile([uri]$Uri, [string]$Destination) {
    Assert-True ($Uri.Scheme -eq 'https') 'Installer requested non-HTTPS URL'
    $script:Downloads += $Uri.AbsoluteUri
    [IO.File]::Copy((Join-Path $root $Uri.Segments[-1]), $Destination, $true)
}
# Allow the same offline tests to run on a Linux development machine with pwsh.
# Production architecture detection rejects Linux; the fixture is a native binary.
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
    $script:VersionReader = ${function:Read-SshoreBinaryVersion}
    function Read-SshoreBinaryVersion([string]$Path) {
        & chmod +x $Path
        & $script:VersionReader $Path
    }
}
function New-TestRelease([string]$ReleaseVersion, [string]$Architecture, [string]$EntryName = 'sshore.exe') {
    $asset = "sshore_${ReleaseVersion}_windows_${Architecture}.zip"
    $archivePath = Join-Path $root $asset
    if ([IO.File]::Exists($archivePath)) { [IO.File]::Delete($archivePath) }
    $zip = [IO.Compression.ZipFile]::Open($archivePath, [IO.Compression.ZipArchiveMode]::Create)
    try { $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $fixture, $EntryName) }
    finally { $zip.Dispose() }
    $hash = (Microsoft.PowerShell.Utility\Get-FileHash -LiteralPath $archivePath -Algorithm SHA256).Hash
    [IO.File]::WriteAllText((Join-Path $root 'SHA256SUMS'), "$hash  $asset`r`n")
    return $archivePath
}

try {
    Assert-True ((Add-SshorePathDirectory '' 'C:\Tools') -ceq 'C:\Tools') 'Empty PATH not initialized'
    Assert-True ((Add-SshorePathDirectory 'C:\Other' 'C:\Tools') -ceq 'C:\Other;C:\Tools') 'Existing PATH not preserved'
    Assert-True ((Add-SshorePathDirectory 'C:\Other;' 'C:\Tools') -ceq 'C:\Other;C:\Tools') 'Trailing separator duplicated'
    Assert-True ((Add-SshorePathDirectory 'C:\Other;"c:/TOOLS/"' 'C:\Tools') -ceq 'C:\Other;"c:/TOOLS/"') 'Equivalent directory duplicated'
    Write-Host 'PASS: PATH addition preserves entries and avoids duplicates'
    $null = [IO.Directory]::CreateDirectory($root)
    Add-Type -AssemblyName System.Net.Http
    $bytes = [Text.Encoding]::ASCII.GetBytes('release payload')
    $streamFile = Join-Path $root 'streamed'
    $content = [Net.Http.StreamContent]::new([IO.MemoryStream]::new($bytes))
    try {
        Save-SshoreResponse $content $streamFile $bytes.Length ([Threading.CancellationToken]::None) 'Test release'
        Assert-True ([IO.File]::ReadAllText($streamFile) -ceq 'release payload') 'Streamed file differs from response'
    } finally { $content.Dispose() }
    $content = [Net.Http.StreamContent]::new([IO.MemoryStream]::new($bytes))
    try {
        # A body must still respect the limit when the advertised length is small.
        $content.Headers.ContentLength = 1
        Assert-Fails { Save-SshoreResponse $content $streamFile 2 ([Threading.CancellationToken]::None) 'Test release' } 'Download exceeds 2 bytes'
    } finally { $content.Dispose() }
    # Windows PowerShell 5.1 does not automatically load the ZIP core assembly.
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $source = Join-Path $root 'fixture.go'
    $fixture = Join-Path $root 'fixture.exe'
    [IO.File]::WriteAllText($source, @'
package main
import ("fmt"; "os"; "strings")
var version = "0.10.6"
func main() {
 action, prefix := "bootstrap", "here:"
 switch version {
 case "0.11.2": action, prefix = "install", ".:"
 case "0.12.6": action, prefix = "install", ":"
 }
 if len(os.Args) == 2 && os.Args[1] == "--version" { fmt.Println("sshore", version); return }
 if len(os.Args) != 4 || os.Args[1] != action || os.Args[2] != "--apply" || !strings.HasPrefix(os.Args[3], prefix) { os.Exit(2) }
 target := strings.TrimPrefix(os.Args[3], prefix)
 exe, err := os.Executable()
 if err == nil {
  var data []byte
  data, err = os.ReadFile(exe)
  if err == nil { err = os.WriteFile(target+".next", data, 0755) }
  if err == nil { err = os.Rename(target+".next", target) }
  os.Remove(target+".next")
 }
 if err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
}
'@)
    & go build -o $fixture $source
    if ($LASTEXITCODE -ne 0) { throw 'Cannot build installer fixture' }
    $installDirectory = Join-Path $root "directory with spaces and ' quote"
    $null = [IO.Directory]::CreateDirectory($installDirectory)
    $target = Join-Path $installDirectory 'sshore.exe'

    # Successful install/upgrade, pinned and latest URL selection, custom paths,
    # and PATH remaining unchanged are the user-visible installation contract.
    $null = New-TestRelease '0.10.6' 'amd64'
    [IO.File]::Copy($fixture, $target)
    $env:PATH = $installDirectory + [IO.Path]::PathSeparator + $oldPath
    $paths['Process'] = $env:PATH
    Assert-True ((Get-SshoreInstallDirectory) -eq $installDirectory) 'Did not select existing PATH installation'
    $warnings = @(Install-Sshore -Version '0.10.6' 3>&1)
    Assert-True ([bool]($warnings -like '*https://winfsp.dev/rel/*')) 'Missing WinFsp download hint'
    Assert-True ((Read-SshoreBinaryVersion $target) -eq 'sshore 0.10.6') 'Wrong installed binary'
    Assert-True ($script:Downloads[0] -like '*/download/v0.10.6/SHA256SUMS') 'Pinned URL not used'
    $script:TestArchitecture = 'amd64'
    $script:Downloads = @()
    $archivePath = New-TestRelease '0.10.6' 'amd64'
    $script:HasWinFsp = $true
    $warnings = @(Install-Sshore 3>&1)
    Assert-True (-not ($warnings -like '*https://winfsp.dev/rel/*')) 'Installed WinFsp reported missing'
    Assert-True ($script:Downloads[0] -like '*/latest/download/SHA256SUMS') 'Latest URL not used'
    Assert-True ($script:Downloads[1] -like '*/download/v0.10.6/*_windows_amd64.zip') 'Wrong architecture/version URL'
    foreach ($scope in $pathTargets) {
        Assert-True ([Environment]::GetEnvironmentVariable('Path', $scope) -ceq $paths[$scope]) "Changed $scope PATH"
    }
    Write-Host 'PASS: install/upgrade, release selection, PATH discovery and unchanged PATH'

    # Neither corrupted downloads nor malformed/mislabeled packages may replace
    # the existing executable. Verify actual contents, not implementation calls.
    $installedHash = (Microsoft.PowerShell.Utility\Get-FileHash -LiteralPath $target).Hash
    $stream = [IO.File]::OpenWrite($archivePath)
    try { $null = $stream.Seek(0, [IO.SeekOrigin]::End); $stream.WriteByte(1) } finally { $stream.Dispose() }
    Assert-Fails { Install-Sshore -Version '0.10.6' } 'SHA256 mismatch'
    $null = New-TestRelease '0.10.6' 'amd64' '../sshore.exe'
    Assert-Fails { Install-Sshore -Version '0.10.6' } 'exactly one root sshore.exe'
    $null = New-TestRelease '0.10.7' 'amd64'
    Assert-Fails { Install-Sshore -Version '0.10.7' } 'Binary version does not match'
    Assert-True ((Microsoft.PowerShell.Utility\Get-FileHash -LiteralPath $target).Hash -eq $installedHash) 'Existing binary changed on failure'
    Assert-True (@(Get-ChildItem -LiteralPath $installDirectory -Force).Count -eq 1) 'Installer left staging files'
    Write-Host 'PASS: failed verification preserves the existing executable'

    if ([Environment]::OSVersion.Platform -eq [PlatformID]::Win32NT) {
        $null = New-TestRelease '0.10.6' 'amd64'
        $locked = [IO.File]::Open($target, [IO.FileMode]::Open, [IO.FileAccess]::Read, [IO.FileShare]::Read)
        try {
            $downloadCount = $script:Downloads.Count
            Assert-Fails { Install-Sshore -Version '0.10.6' } 'installer exit code 1'
            Assert-True ($script:Downloads.Count -eq ($downloadCount + 2)) 'Replacement was not prepared before cleanup'
        } finally { $locked.Dispose() }
        Assert-True ((Microsoft.PowerShell.Utility\Get-FileHash -LiteralPath $target).Hash -eq $installedHash) 'Locked target was damaged'
        Write-Host 'PASS: locked executable fails without removing the installed version'
    }
    foreach ($version in '0.11.2', '0.12.6') {
        & go build -ldflags "-X main.version=$version" -o $fixture $source
        if ($LASTEXITCODE -ne 0) { throw 'Cannot build installer fixture' }
        $null = New-TestRelease $version 'amd64'
        if ($version -eq '0.11.2') { Install-Sshore -Version $version } else { Install-Sshore }
        Assert-True ((Read-SshoreBinaryVersion $target) -eq "sshore $version") "Wrong installed binary for $version"
    }
    Write-Host 'PASS: colon and dot installer arguments work without reading help'
} finally {
    $env:PATH = $oldPath
    if ([IO.Directory]::Exists($root)) { [IO.Directory]::Delete($root, $true) }
}

# The locked-target check intentionally runs an executable that returns 1.
# Actions uses LASTEXITCODE when the PowerShell script otherwise succeeds.
$global:LASTEXITCODE = 0
