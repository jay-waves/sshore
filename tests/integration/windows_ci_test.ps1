$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
Set-Location $root

$msi = Get-ChildItem -LiteralPath (Join-Path $root 'packages') -Filter 'ssho_*_windows_amd64.msi' |
    Select-Object -First 1
function Invoke-SshoMsi([string]$operation) {
    $log = Join-Path $env:RUNNER_TEMP "ssho-msi-$operation.log"
    $arguments = @("/$operation", ('"{0}"' -f $msi.FullName), '/quiet', '/norestart', '/log', ('"{0}"' -f $log))
    $process = Start-Process msiexec.exe -WindowStyle Hidden -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0) {
        Get-Content -LiteralPath $log -Tail 40 -ErrorAction SilentlyContinue
        throw "MSI /$operation failed ($($process.ExitCode))"
    }
}

Invoke-SshoMsi i
try {
    & (Join-Path $env:ProgramFiles 'ssho/ssho.exe') --version
    ctest --test-dir target/windows-x64 -L integration-system --output-on-failure --no-tests=error
} finally {
    Invoke-SshoMsi x
}
