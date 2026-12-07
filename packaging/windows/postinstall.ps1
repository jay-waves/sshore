$ErrorActionPreference = 'Stop'
$installDir = Join-Path $env:ProgramFiles 'ssho'
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
$entries = @($path -split ';' | Where-Object { $_ -and $_.TrimEnd('\') -ine $installDir.TrimEnd('\') })
[Environment]::SetEnvironmentVariable('Path', (($entries + $installDir) -join ';'), 'Machine')
