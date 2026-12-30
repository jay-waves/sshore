#!/bin/sh
# A pre-delegated service needs no user manager. Check at launch because
# the package may have been installed offline or inside an image.
set -eu
worker="$(dirname "$0")/ssho-pty.bin"
delegated=no
while IFS= read -r line; do
    case "$line" in
        0::/*)
            dir="/sys/fs/cgroup/${line#0::/}"
            if [ -w "$dir" ] && [ -w "$dir/cgroup.procs" ]; then
                delegated=yes
            fi
            break ;;
    esac
done < /proc/self/cgroup
if [ "$delegated" = no ] && [ -d /run/systemd/system ] && command -v systemd-run >/dev/null; then
    exec systemd-run --user --scope --quiet -p Delegate=yes -- "$worker" "$@"
fi
exec "$worker" "$@"
