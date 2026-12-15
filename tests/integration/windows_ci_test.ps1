$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$testRoot = Join-Path $env:RUNNER_TEMP 'ssho-windows-tests'
$testExe = Join-Path $testRoot 'integration.test.exe'
$env:SSHO_TEST_WINDOWS_CLIENT = Join-Path $testRoot 'ssho.exe'
$env:SSHO_TEST_FAST_DAEMON = Join-Path $testRoot 'fast-daemon.exe'
Set-Location $root

$msi = Get-ChildItem -LiteralPath (Join-Path $root 'packages') -Filter 'ssho_*_windows_amd64.msi' |
    Select-Object -First 1
function Invoke-SshoMsi([string]$operation) {
    $log = Join-Path $env:RUNNER_TEMP "ssho-msi-$operation.log"
    $arguments = @("/$operation", ('"{0}"' -f $msi.FullName), '/quiet', '/norestart', '/l*v', ('"{0}"' -f $log))
    $process = Start-Process msiexec.exe -WindowStyle Hidden -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0) {
        Get-Content -LiteralPath $log -Tail 40 -ErrorAction SilentlyContinue
        throw "MSI /$operation failed ($($process.ExitCode))"
    }
}

Invoke-SshoMsi i
$driverKey = 'HKLM:\SYSTEM\CurrentControlSet\Services\WinFsp+ssho'
if (-not (Test-Path -LiteralPath $driverKey)) { throw 'Missing ssho WinFsp service' }
$driver = Get-ItemProperty -LiteralPath $driverKey
$expectedImage = '\??\' + (Join-Path $env:ProgramFiles 'ssho\winfsp_x64.sys')
if ($driver.Type -ne 2 -or $driver.ImagePath -ine $expectedImage) {
    throw "Unexpected ssho WinFsp service configuration: type=$($driver.Type), image=$($driver.ImagePath)"
}
$installDir = Join-Path $env:ProgramFiles 'ssho'
$machinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (@($machinePath -split ';' | Where-Object { $_.TrimEnd('\') -ieq $installDir.TrimEnd('\') }).Count -ne 1) {
    throw 'MSI did not add the ssho directory exactly once to the machine PATH'
}
# Exercise the installed runtime with the test executable as well as the client.
foreach ($name in 'ssho-native.dll', 'ssho.sxs', 'WinDivert64.sys') {
    Copy-Item -LiteralPath (Join-Path $env:ProgramFiles "ssho\$name") -Destination $testRoot -Force
}

$env:Path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
ssho --version

$env:SSHO_TEST_WINDIVERT = '1'
& $testExe '-test.run=^TestWinDivert(BatchLoopback|VirtualAddress)$' '-test.timeout=20s' '-test.v'
$env:SSHO_TEST_WINDIVERT = $null

$pattern = Get-Content -LiteralPath (Join-Path $testRoot 'pattern') -Raw
& $testExe "-test.run=$pattern" '-test.count=1' '-test.timeout=90s' '-test.v'

& (Join-Path $PSScriptRoot 'windows_sshd.ps1')
& $testExe '-test.run=^TestWindowsOpenSSH$' '-test.count=1' '-test.timeout=120s' '-test.v'

$env:SSHO_TEST_MSI = 'installed'
& $testExe '-test.run=^TestWindowsMSIDriver$' '-test.v'
Invoke-SshoMsi x
$env:SSHO_TEST_MSI = 'removed'
try {
    & $testExe '-test.run=^TestWindowsMSIDriver$' '-test.v'
} catch {
    Select-String -LiteralPath (Join-Path $env:RUNNER_TEMP 'ssho-msi-x.log') -Pattern 'NfpmPreRemove' |
        Select-Object -ExpandProperty Line
    throw
}
$machinePath = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (@($machinePath -split ';' | Where-Object { $_.TrimEnd('\') -ieq $installDir.TrimEnd('\') }).Count) {
    throw 'Uninstall left the ssho directory in the machine PATH'
}
