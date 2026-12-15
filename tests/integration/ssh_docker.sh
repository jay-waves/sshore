#!/bin/sh
set -eu

ci=
if [ "${1:-}" = --ci ]; then
    ci=--ci
    shift
fi
pattern=${1:-}
if [ "$#" -gt 1 ] || [ "${pattern#-}" != "$pattern" ]; then
    echo 'usage: ssh_docker.sh [--ci] [GO_TEST_RUN_PATTERN]' >&2
    exit 2
fi
container=${CONTAINER_ENGINE:-docker}
cd "$(dirname "$0")/../.."
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
payload=$fixture/payload
mkdir -p "$payload/repo/tests/integration"
chmod 755 "$fixture" "$payload"
cp tests/integration/alpine_fixture.sh "$fixture/"
SSHO_TEST_ALPINE=1 CGO_ENABLED=0 go run ./scripts test-build "$payload" $ci
if [ -n "$pattern" ]; then
    printf '%s\n' "$pattern" > "$payload/pattern"
fi

"$container" build --platform linux/amd64 --iidfile "$fixture/image-id" \
    -f tests/integration/alpine.Dockerfile "$fixture"
image=$(cat "$fixture/image-id")
# AppArmor permits fusermount3 to search private SSH home directories
# with DAC_READ_SEARCH, which Docker's default capability set omits.
"$container" run --rm --init --cgroupns private --network none --device /dev/fuse \
    --cap-add BPF --cap-add SYS_ADMIN --cap-add NET_ADMIN --cap-add DAC_READ_SEARCH \
    --security-opt apparmor=unconfined --security-opt seccomp=unconfined \
    -v "$payload:/fixture:ro,Z" "$image"
