& {
    if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') { return }
    $reportDirectory = [System.EventHandler[System.Management.Automation.LocationChangedEventArgs]] {
        if ($PWD.Provider.Name -eq 'FileSystem') {
            $esc = [char]27
            [Console]::Write("$esc]9;9;" + '"' + $PWD.ProviderPath + '"' + "$esc\")
        }
    }
    $invocation = $ExecutionContext.SessionState.InvokeCommand
    $invocation.LocationChangedAction = [Delegate]::Combine($reportDirectory, $invocation.LocationChangedAction)
    $reportDirectory.Invoke($null, $null)

    # Leave existing profile commands in control.
    if (Test-Path Function:ssho) { return }
    function global:ssho {
        if ($MyInvocation.ExpectingInput) {
            $input | ssho.exe @args
            return
        }
        $index = if ($args.Count -and $args[0] -cin '-v', '--verbose') { 1 } else { 0 }
        if ($args.Count -le $index -or $args[$index] -cnotin 'mount', 'mnt') {
            ssho.exe @args
            return
        }

        # Only a successful local import emits a tagged path. Never evaluate
        # command output as PowerShell code, even for paths containing quotes.
        $previous = $env:SSHO_PWSH_MOUNT
        $prefix = 'ssho:cd:'
        $destination = $null
        try {
            $env:SSHO_PWSH_MOUNT = '1'
            ssho.exe @args | ForEach-Object {
                if ($_.StartsWith($prefix, [StringComparison]::Ordinal)) {
                    $destination = $_.Substring($prefix.Length)
                    $destination
                } else {
                    $_
                }
            }
        } finally {
            $env:SSHO_PWSH_MOUNT = $previous
        }
        if ($LASTEXITCODE -eq 0 -and $destination) {
            Set-Location -LiteralPath $destination
        }
    }
}
