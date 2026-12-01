#!/bin/sh
# Hold the lock across the snapshot and the client's append decision.
set -eu
umask 077
for tool in flock base64 tail; do
    command -v "$tool" >/dev/null || { printf 'copy-id requires %s on the remote host\n' "$tool" >&2; exit 1; }
done
directory="${HOME:?}/.ssh"
file="$directory/authorized_keys"
if [ -L "$directory" ]; then
    printf 'copy-id: %s is a symbolic link; use an account directory\n' "$directory" >&2
    exit 1
fi
mkdir -p "$directory"
chmod 700 "$directory"
if [ -L "$file" ]; then
    printf 'copy-id: %s is a symbolic link; use a regular authorized_keys file\n' "$file" >&2
    exit 1
fi
if [ -e "$file" ] && [ ! -f "$file" ]; then
    printf 'copy-id: %s exists but is not a regular file; check the remote path\n' "$file" >&2
    exit 1
fi
exec 9>>"$file"
flock -x 9
chmod 600 "$file"
printf '%s\n' 'sshore-copy-id'
base64 "$file"
printf '.\n'
IFS= read -r key
[ -n "$key" ] || exit 0
if [ -s "$file" ] && [ -n "$(tail -c 1 "$file")" ]; then
    printf '\n' >&9
fi
printf '%s\n' "$key" >&9
