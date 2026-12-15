$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:ProgramFiles 'ssho'
# The DLL reads ssho.sxs and opens only this side-by-side driver service.
$service = 'WinFsp+ssho'
$key = "HKLM:\SYSTEM\CurrentControlSet\Services\$service"
$image = '\??\' + (Join-Path $installDir 'winfsp_x64.sys')
if (Test-Path -LiteralPath $key) {
    $driver = Get-ItemProperty -LiteralPath $key
    if ($driver.Type -ne 2 -or $driver.ImagePath -ine $image) {
        throw "Another installation owns $service"
    }
} else {
    & sc.exe create $service type= filesys start= demand binPath= $image
    if ($LASTEXITCODE) { throw "Cannot register $service ($LASTEXITCODE)" }
    # Ordinary users must be able to start the driver and query its version.
    & sc.exe sdset $service 'D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;CCLCRP;;;AU)'
    if ($LASTEXITCODE) {
        & sc.exe delete $service
        throw "Cannot grant access to $service"
    }
}
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
$entries = @($path -split ';' | Where-Object { $_ -and $_.TrimEnd('\') -ine $installDir.TrimEnd('\') })
[Environment]::SetEnvironmentVariable('Path', (($entries + $installDir) -join ';'), 'Machine')
