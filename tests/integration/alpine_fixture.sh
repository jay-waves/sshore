#!/bin/sh
set -eu
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

fixture=$(mktemp -d)
chmod 755 "$fixture"
cp /fixture/ssho /fixture/ssho-other "$fixture/"
mkdir -p /run/sshd
ssh-keygen -q -t ed25519 -N '' -f "$fixture/identity"
ssh-keygen -q -t ed25519 -N '' -f "$fixture/host"
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity.pub" /home/sshore-fixture/authorized_keys
{
    printf '[127.0.0.1]:2222 '
    cat "$fixture/host.pub"
    printf '[198.18.0.2]:2223 '
    cat "$fixture/host.pub"
} > "$fixture/known_hosts"
# The disposable SSH account can also initiate an independent login.
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity" /home/sshore-fixture/nested-key
# Sudo searches system directories and only authorizes this fixture's port list.
cat > /etc/sudoers.d/sshore-fixture <<'EOF'
Defaults:sshore-fixture secure_path="/usr/sbin:/usr/bin:/sbin:/bin"
Cmnd_Alias SSHO_PORTS = /home/sshore-fixture/.ssho/clients/*/0.0.0/ssho lsof, \
    /home/sshore-fixture/.ssho/clients/*/0.0.0/ssho lsof :udp
sshore-fixture ALL=(root) NOPASSWD: SSHO_PORTS
EOF
chmod 0440 /etc/sudoers.d/sshore-fixture
# Docker mounts the private cgroup subtree read-only. Change the mount flags
# in this namespace without mounting the cgroup filesystem again.
cg=/sys/fs/cgroup
if [ "${1:-}" = --mount-cgroup ]; then
    mount -o remount,bind,rw "$cg"
fi
[ -f "$cg/cgroup.controllers" ] || { echo 'fixture requires cgroup v2' >&2; exit 1; }
# Give the SSH test account its own subtree.
ssh_group="$cg/sshore-fixture"
mkdir "$ssh_group"
chown sshore-fixture:sshore-fixture "$ssh_group" "$ssh_group/cgroup.procs" "$ssh_group/cgroup.subtree_control" "$ssh_group/cgroup.threads"
test_group="$cg/user.slice/user-0.slice"
mkdir -p "$test_group"
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec /usr/sbin/sshd -E "$fixture/sshd.log" -f /dev/null -p 2222 -h "$fixture/host" \
        -o ListenAddress=127.0.0.1 -o AuthorizedKeysFile=authorized_keys \
        -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o PermitRootLogin=no \
        -o LogLevel=VERBOSE -o AllowUsers=sshore-fixture -o 'Subsystem=sftp internal-sftp'
)
# A second SSH endpoint in its own network namespace lets the integration
# test verify that eBPF redirects real-IP traffic before ordinary routing.
ip netns add sshore-peer
ip link add sshore-host type veth peer name sshore-peer0
ip link set sshore-peer0 netns sshore-peer
ip addr add 198.18.0.1/30 dev sshore-host
ip link set sshore-host up
ip netns exec sshore-peer ip link set lo up
ip netns exec sshore-peer ip addr add 198.18.0.2/30 dev sshore-peer0
ip netns exec sshore-peer ip link set sshore-peer0 up
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec ip netns exec sshore-peer /usr/sbin/sshd -E "$fixture/peer-sshd.log" \
        -f /dev/null -p 2223 -h "$fixture/host" \
        -o ListenAddress=198.18.0.2 -o ListenAddress=127.0.0.1 \
        -o AuthorizedKeysFile=authorized_keys -o PasswordAuthentication=no \
        -o KbdInteractiveAuthentication=no -o PermitRootLogin=no -o LogLevel=VERBOSE \
        -o AllowUsers=sshore-fixture -o 'Subsystem=sftp internal-sftp'
) &

export PATH="$fixture:$PATH"
export SSHO_TEST_OPENSSH="$fixture/ssho" SSHO_HOME="$fixture/.ssho" TERM=xterm NO_COLOR=1
cd /fixture/repo/tests/integration
/bin/sh -c 'echo $$ > "$1"; shift; exec "$@"' \
    set-cgroup "$test_group/cgroup.procs" /fixture/integration.test \
    -test.run "$(cat /fixture/pattern)" -test.v -test.timeout 90s || {
    status=$?
    cat "$fixture/sshd.log" >&2
    exit "$status"
}
