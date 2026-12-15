$ErrorActionPreference = 'Stop'
$setup = Join-Path $env:ProgramFiles 'ssho\ssho-setup.exe'
& $setup install
if ($LASTEXITCODE) { throw "ssho driver setup failed ($LASTEXITCODE)" }
