#!/bin/sh
set -eu

cd "$(dirname "$0")/../.."
container=${CONTAINER_ENGINE:-docker}
payload=$(mktemp -d)
trap 'rm -rf "$payload"' EXIT
mkdir -p "$payload/repo/tests/integration"
chmod 755 "$payload"
cmake --preset linux-x64
cmake --build --preset linux-x64 --target integration
cmake --install target/linux-x64 --component ssho --prefix "$payload"
cmake --install target/linux-x64 --component fixture --prefix "$payload"
image=$("$container" build -q -f tests/integration/fedora.Dockerfile tests/integration)
# AppArmor permits fusermount3 to search private SSH home directories
# with DAC_READ_SEARCH, which Docker's default capability set omits.
"$container" run --rm --init --cgroupns private --network none --device /dev/fuse \
    --cap-add BPF --cap-add SYS_ADMIN --cap-add NET_ADMIN --cap-add DAC_READ_SEARCH \
    --security-opt apparmor=unconfined --security-opt seccomp=unconfined \
    -v "$payload:/fixture:ro,Z" "$image"
