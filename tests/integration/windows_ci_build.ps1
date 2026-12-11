$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$root = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$output = Join-Path $env:RUNNER_TEMP 'ssho-windows-tests'
New-Item -ItemType Directory -Path $output -Force | Out-Null
Set-Location $root

go run ./scripts go build -ldflags '-X main.version=0.0.0' -o (Join-Path $output 'ssho.exe') ./cmd/sshore
go run ./scripts go test -c -tags=integration -o (Join-Path $output 'integration.test.exe') ./tests/integration
Copy-Item -LiteralPath (Join-Path $root 'dist/WinDivert.dll') -Destination $output
Copy-Item -LiteralPath (Join-Path $root 'dist/WinDivert64.sys') -Destination $output
