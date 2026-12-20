#!/bin/sh
set -eu

action=all
case "${1:-}" in
    build|test)
        action=$1
        shift
        ;;
esac
ci=
if [ "${1:-}" = --ci ]; then
    ci=--ci
    shift
fi
pattern=${1:-}
if [ "$#" -gt 1 ] || [ "${pattern#-}" != "$pattern" ] ||
    { [ "$action" = build ] && [ -n "$pattern" ]; } ||
    { [ "$action" = test ] && [ -n "$ci" ]; }; then
    echo 'usage: ssh_docker.sh build [--ci] | test [GO_TEST_RUN_PATTERN] | [--ci] [GO_TEST_RUN_PATTERN]' >&2
    exit 2
fi
container=${CONTAINER_ENGINE:-docker}
cd "$(dirname "$0")/../.."
state=${SSHO_DOCKER_STATE:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ssshore-integration}
if [ "$action" = all ]; then
    state=$(mktemp -d)
    trap 'rm -rf "$state"' EXIT
fi
fixture=$state
payload=$fixture/payload
build_fixture() {
    mkdir -p "$payload/repo/tests/integration"
    chmod 755 "$fixture" "$payload"
    cp tests/integration/fedora_fixture.sh "$fixture/"
    cmake --preset linux-x64
    cmake --build --preset linux-x64 --target integration
    if [ -n "$ci" ]; then
        ctest --preset linux-x64 -R '^go-unit$' --no-tests=error
    fi
    cmake --install target/linux-x64 --component ssho --prefix "$payload"
    cmake --install target/linux-x64 --component fixture --prefix "$payload"
    "$container" build --platform linux/amd64 --iidfile "$fixture/image-id" \
        -f tests/integration/fedora.Dockerfile "$fixture"
}
run_tests() {
    if [ ! -f "$fixture/image-id" ] || [ ! -d "$payload" ]; then
        echo 'integration fixture is missing; run ssh_docker.sh build first' >&2
        exit 1
    fi
    if [ -n "$pattern" ]; then
        printf '%s\n' "$pattern" > "$payload/pattern"
    fi
    image=$(cat "$fixture/image-id")
    # AppArmor permits fusermount3 to search private SSH home directories
    # with DAC_READ_SEARCH, which Docker's default capability set omits.
    "$container" run --rm --init --cgroupns private --network none --device /dev/fuse \
        --cap-add BPF --cap-add SYS_ADMIN --cap-add NET_ADMIN --cap-add DAC_READ_SEARCH \
        --security-opt apparmor=unconfined --security-opt seccomp=unconfined \
        -v "$payload:/fixture:ro,Z" "$image"
}

case "$action" in
    build) build_fixture ;;
    test) run_tests ;;
    all)
        build_fixture
        run_tests
        ;;
esac
