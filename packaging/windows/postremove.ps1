$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:ProgramFiles 'ssho'
$service = 'WinFsp+ssho'
$key = "HKLM:\SYSTEM\CurrentControlSet\Services\$service"
$image = '\??\' + (Join-Path $installDir 'winfsp_x64.sys')
if (Test-Path -LiteralPath $key) {
    $driver = Get-ItemProperty -LiteralPath $key
    if ($driver.Type -eq 2 -and $driver.ImagePath -ieq $image) {
        & sc.exe stop $service
        if ($LASTEXITCODE -notin 0, 1062) { throw "Cannot stop $service ($LASTEXITCODE)" }
        & sc.exe delete $service
        if ($LASTEXITCODE) { throw "Cannot unregister $service ($LASTEXITCODE)" }
    }
}
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
$entries = @($path -split ';' | Where-Object { $_ -and $_.TrimEnd('\') -ine $installDir.TrimEnd('\') })
[Environment]::SetEnvironmentVariable('Path', ($entries -join ';'), 'Machine')
