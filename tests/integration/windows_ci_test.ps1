$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$testRoot = Join-Path $env:RUNNER_TEMP 'ssho-windows-tests'
$testExe = Join-Path $testRoot 'integration.test.exe'
$env:SSHO_TEST_WINDOWS_CLIENT = Join-Path $testRoot 'ssho.exe'
$env:SSHO_TEST_FAST_DAEMON = Join-Path $testRoot 'fast-daemon.exe'
Set-Location $root

$bundle = Get-ChildItem -LiteralPath (Join-Path $root 'packages') -Filter 'ssho_*_windows_amd64_setup.exe' |
    Select-Object -First 1
$log = Join-Path $env:RUNNER_TEMP 'ssho-setup.log'
$process = Start-Process $bundle.FullName -ArgumentList '/quiet', '/norestart', '/log', ('"{0}"' -f $log) -Wait -PassThru
if ($process.ExitCode -ne 0) {
    Get-Content -LiteralPath $log -Tail 40 -ErrorAction SilentlyContinue
    throw "Setup bundle failed: $($process.ExitCode)"
}

$env:Path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
ssho --version

$env:SSHO_TEST_WINDIVERT = '1'
& $testExe '-test.run=^TestWinDivert(BatchLoopback|VirtualAddress)$' '-test.timeout=20s' '-test.v'
$env:SSHO_TEST_WINDIVERT = $null

$testNames = @(
    'CLI'
    'ServiceProtocol'
    'ShellStartupExpiresWithoutAttachment'
    'WindowsConPTY'
    'WindowsInventoryReadPreservesDatabasePermissions'
    'WindowsBreakaway'
    'WindowsInstallWaitsForExecutable'
    'WindowsMount'
    'WindowsMountFileOperations'
    'MountDirectoryWatch'
    'MountRealPathStat'
    'MountRemovesFilesAndEmptyDirectories'
    'ReadOnlyMountRejectsServerMutation'
    'SSHHostCertificateTrust'
    'SSHFileTrust'
    'SSHPublicKeyAuthentication'
) -join '|'
& $testExe "-test.run=^Test($testNames)$" '-test.count=1' '-test.timeout=90s' '-test.v'

& (Join-Path $PSScriptRoot 'windows_sshd.ps1')
& $testExe '-test.run=^TestWindowsOpenSSH$' '-test.count=1' '-test.timeout=120s' '-test.v'
