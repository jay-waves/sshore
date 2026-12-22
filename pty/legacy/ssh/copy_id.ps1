$ErrorActionPreference = 'Stop'
try {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    $admins = 'S-1-5-32-544'
    $system = 'S-1-5-18'
    $member = $id.Groups.Value -contains $admins
    if ($shared -and !$member) { throw '--windows-admins requires an administrator account' }
    if ($member -and !$shared) {
        throw 'Windows OpenSSH uses a shared key file for administrators by default. To authorize this key for the administrators group, rerun copy-id with --windows-admins.'
    }
    if ($shared) {
        $dir = Join-Path $env:ProgramData 'ssh'
        $name = 'administrators_authorized_keys'
        $trusted = @($admins, $system)
    } else {
        $dir = Join-Path $env:USERPROFILE '.ssh'
        $name = 'authorized_keys'
        $trusted = @($id.User.Value, $admins, $system)
        [void][IO.Directory]::CreateDirectory($dir)
    }
    $path = Join-Path $dir $name
    foreach ($item in @(Get-Item -LiteralPath $dir -Force) + @(Get-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue)) {
        if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "Reparse point: $item" }
    }
    $acl = [Security.AccessControl.FileSecurity]::new()
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($sid in $trusted) {
        $who = [Security.Principal.SecurityIdentifier]::new($sid)
        $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($who,'FullControl','Allow'))
    }
    if ($shared) { $acl.SetOwner([Security.Principal.SecurityIdentifier]::new($admins)) }
    $rights = [Security.AccessControl.FileSystemRights]'Read, Write, ReadPermissions'
    if ($shared) { $rights = $rights -bor [Security.AccessControl.FileSystemRights]::ChangePermissions }
    $deadline = [DateTime]::UtcNow.AddSeconds(10)
    while ($true) {
        try {
            $f = [IO.FileStream]::new($path,'OpenOrCreate',$rights,'Read',4096,'None',$acl)
            break
        } catch [IO.IOException] {
            $cause = $_.Exception.GetBaseException()
            if (($cause.HResult -band 65535) -ne 32) { throw }
            if ([DateTime]::UtcNow -ge $deadline) {
                throw "Another process is blocking writes to $path. Retry after it releases the file."
            }
            Start-Sleep -Milliseconds 50
        }
    }
    try {
        $existing = $f.GetAccessControl()
        $sidType = [Security.Principal.SecurityIdentifier]
        if ($trusted -notcontains $existing.GetOwner($sidType).Value) { throw "Untrusted owner: $path" }
        $raw = [Security.AccessControl.RawSecurityDescriptor]::new($existing.GetSecurityDescriptorBinaryForm(), 0)
        if ($null -eq $raw.DiscretionaryAcl) { throw "Missing DACL: $path" }
        foreach ($r in $existing.GetAccessRules($true,$true,$sidType)) {
            if ($r.AccessControlType -eq 'Allow' -and $trusted -notcontains $r.IdentityReference.Value) { throw "Check ACL: $path" }
        }
        if ($shared -and !$existing.AreAccessRulesProtected) {
            $existing.SetAccessRuleProtection($true, $true)
            $f.SetAccessControl($existing)
        }
        if (!$expected) {
            # Full chunks are multiples of three, so only EOF can emit Base64 padding.
            $reader = [IO.BinaryReader]::new($f)
            while (($part = $reader.ReadBytes(49152)).Length) {
                if ([Array]::IndexOf($part, [byte]0) -ge 0) { throw "Expected an OpenSSH text file: $path" }
                [Console]::WriteLine([Convert]::ToBase64String($part))
            }
        } else {
            $hash = [Security.Cryptography.SHA256]::Create()
            try { $digest = [BitConverter]::ToString($hash.ComputeHash($f)).Replace('-', '') }
            finally { $hash.Dispose() }
            if ($digest -ne $expected) { throw 'authorized_keys changed during installation. Run copy-id again.' }
            if ($f.Length) {
                [void]$f.Seek(-1, [IO.SeekOrigin]::End)
                if ($f.ReadByte() -ne 10) { $f.WriteByte(10) }
            }
            $line = [Text.Encoding]::ASCII.GetBytes($key + [char]10)
            $f.Write($line,0,$line.Length)
        }
    } finally { $f.Dispose() }
} catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }
