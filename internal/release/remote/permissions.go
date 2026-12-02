package remote

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
)

const linuxMetadata = `metadata() { stat -c '%u %a' -- "$1"; }
`

// An ACL can grant access beyond the Unix mode. Permit deny-only ACLs such
// as the standard macOS home directory's "everyone deny delete" entry.
const darwinMetadata = `metadata() {
  listing=$(/bin/ls -bden "$1") || return 1
  printf '%s\n' "$listing" | /usr/bin/awk 'NR > 1 && $0 !~ / deny( [a-z_,]+)?[[:blank:]]*$/ { exit 1 }' || return 1
  /usr/bin/stat -f '%u %OLp' "$1"
}
`

// Check each parent before creating or trusting its child.
const unixPermissions = `set -eu
umask 077
uid=$(id -u)
p=$1
create=$2
shift 2
check() {
  [ ! -L "$p" ] && owner_mode=$(metadata "$p") &&
    [ "${owner_mode%% *}" = "$uid" ] && [ $((0${owner_mode#* } & $1)) -eq 0 ]
}
[ -d "$p" ] && check 022 || exit 1
while [ "$#" -gt 1 ]; do
  p="$p/$1"
  shift
  if [ "$create" = yes ] && [ ! -d "$p" ]; then mkdir -- "$p" || [ -d "$p" ]; fi
  [ -d "$p" ] && check 077 || exit 1
done
if [ "$create" = no ]; then p="$p/$1"; [ -f "$p" ] && check 022 || exit 1; fi
`

const windowsPermissions = `
$ErrorActionPreference = 'Stop'
$trusted = @([Security.Principal.WindowsIdentity]::GetCurrent().User.Value, 'S-1-5-18', 'S-1-5-32-544')
function Check-Path($p, $directory) {
  $item = Get-Item -Force -LiteralPath $p
  if ($item.PSIsContainer -ne $directory -or ($item.Attributes -band 1024)) { throw 'Unexpected deployment entry' }
  $acl = Get-Acl -LiteralPath $p
  if ($trusted -notcontains $acl.GetOwner([Security.Principal.SecurityIdentifier]).Value) { throw 'Untrusted owner' }
  $raw = [Security.AccessControl.RawSecurityDescriptor]::new($acl.GetSecurityDescriptorBinaryForm(), 0)
  if ($null -eq $raw.DiscretionaryAcl) { throw 'Missing DACL' }
  foreach ($ace in $raw.DiscretionaryAcl) {
    if ($ace.AceType -eq 'AccessDenied') { continue }
    if ($ace.AceType -ne 'AccessAllowed') { throw 'Unsupported access rule' }
    $sid = $ace.SecurityIdentifier.Value
    if ($trusted -contains $sid) { continue }
    if ($sid -eq 'S-1-3-0' -and ($ace.AceFlags -band 8)) { continue }
    # Write data/attributes, delete, change permissions/owner, generic write/all.
    if ($ace.AccessMask -band 0x500D0156) { throw 'Untrusted write access' }
  }
}
Check-Path $p $true
foreach ($part in $parts[0..($parts.Length-2)]) {
  $p = [IO.Path]::Combine($p, $part)
  if ($create) { [void][IO.Directory]::CreateDirectory($p) }
  Check-Path $p $true
}
if (!$create) { Check-Path ([IO.Path]::Combine($p, $parts[-1])) $false }
`

func checkDeployment(ctx context.Context, client *sshio.Client, platform, home, relative string, create bool) error {
	parts := strings.Split(relative, "/")
	var command string
	if platform == "windows" {
		// Keep path data out of PowerShell syntax, including smart quotes.
		quote := func(s string) string {
			return "[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('" + base64.StdEncoding.EncodeToString([]byte(s)) + "'))"
		}
		for i := range parts {
			parts[i] = quote(parts[i])
		}
		script := fmt.Sprintf("$p=%s\n$parts=@(%s)\n$create=$%t\n", quote(strings.TrimPrefix(home, "/")), strings.Join(parts, ","), create) + windowsPermissions
		command = shell.PowerShellCommand(script)
	} else {
		mode := "no"
		if create {
			mode = "yes"
		}
		args := append([]string{home, mode}, parts...)
		for i := range args {
			args[i] = shell.QuotePOSIX(args[i])
		}
		metadata := linuxMetadata
		if platform == "darwin" {
			metadata = darwinMetadata
		}
		command = "sh -c " + shell.QuotePOSIX(metadata+unixPermissions) + " sh " + strings.Join(args, " ")
	}
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()
	if err := session.Run(command); err != nil {
		return fmt.Errorf("remote deployment permission check failed for %q: check ownership and write access: %w", relative, err)
	}
	return nil
}
