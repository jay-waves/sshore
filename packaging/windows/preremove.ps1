$ErrorActionPreference = 'Stop'
$setup = Join-Path $env:ProgramFiles 'ssho\ssho-setup.exe'
& $setup remove
if ($LASTEXITCODE) { throw "ssho driver removal failed ($LASTEXITCODE)" }
