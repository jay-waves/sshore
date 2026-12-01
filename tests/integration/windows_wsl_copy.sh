#!/bin/sh
set -eu

tmp=$(mktemp -d)
release_server=
trap 'if [ -n "$release_server" ]; then kill "$release_server" 2>/dev/null || true; wait "$release_server" || true; fi; rm -rf "$tmp"' EXIT
cp "$1" "$tmp/sshore"
cp "$2" "$tmp/key"
cp "$3" "$tmp/hosts"
cp "$4" "$tmp/release-server"
chmod 700 "$tmp/release-server"
"$tmp/release-server" "$5" &
release_server=$!
chmod 700 "$tmp/sshore"
chmod 600 "$tmp/key"
cd "$tmp"
tries=0
until wget -q -O /dev/null http://127.0.0.1:22221/v0.0.0/SHA256SUMS; do
    tries=$((tries + 1))
    if [ "$tries" -ge 10 ]; then
        echo 'Release fixture did not start' >&2
        exit 1
    fi
    sleep 1
done

copy() {
    ./sshore cp "$@" --ssh -F none -p 22222 -l sshore-fixture -i "$tmp/key" \
        -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o "UserKnownHostsFile=$tmp/hosts"
}

check_download() {
    if cmp original "$1"; then
        return 0
    fi
    # Capture names and inode numbers in the private WSL fixture immediately
    # after a reported success, while any surviving staged file is still visible.
    pwd >&2
    ls -lai . >&2
    return 1
}

printf 'WSL to Windows\000\377\r\n' > original
if ! copy original '127.0.0.1:~/WSL transfer.bin' 2>deploy.log; then
    cat deploy.log >&2
    exit 1
fi
cat deploy.log >&2
grep -F 'Downloading sshore_0.0.0_windows_amd64.zip' deploy.log
copy '127.0.0.1:C:/Users/sshore-fixture/WSL transfer.bin' downloaded
check_download downloaded

printf 'replacement\n' > replacement
if copy replacement '127.0.0.1:~/WSL transfer.bin' > overwrite.log 2>&1; then
    echo 'Windows cp-agent overwrote an existing file' >&2
    exit 1
fi
cat overwrite.log
grep -F 'destination already exists' overwrite.log
copy --no-compress '127.0.0.1:~/WSL transfer.bin' after-refusal
check_download after-refusal

echo 'Windows OpenSSH copy from WSL passed'
