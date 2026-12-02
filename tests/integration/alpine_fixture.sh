#!/bin/sh
set -eu
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

fixture=$(mktemp -d)
chmod 755 "$fixture"
cp /fixture/sshore /fixture/sshore-other "$fixture/"
mkdir -p /run/sshd
ssh-keygen -q -t ed25519 -N '' -f "$fixture/identity"
ssh-keygen -q -t ed25519 -N '' -f "$fixture/host"
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity.pub" /home/sshore-fixture/authorized_keys
{
    printf '[127.0.0.1]:2222 '
    cat "$fixture/host.pub"
} > "$fixture/known_hosts"
# The disposable SSH account can also initiate an independent login.
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity" /home/sshore-fixture/nested-key
# Sudo searches system directories and only authorizes this fixture's port list.
cat > /etc/sudoers.d/sshore-fixture <<'EOF'
Defaults:sshore-fixture secure_path="/usr/sbin:/usr/bin:/sbin:/bin"
Cmnd_Alias SSHORE_PORTS = /home/sshore-fixture/.sshore/clients/*/0.0.0/sshore lp, \
    /home/sshore-fixture/.sshore/clients/*/0.0.0/sshore lp --udp
sshore-fixture ALL=(root) NOPASSWD: SSHORE_PORTS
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
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec /usr/sbin/sshd -E "$fixture/sshd.log" -f /dev/null -p 2222 -h "$fixture/host" \
        -o ListenAddress=127.0.0.1 -o AuthorizedKeysFile=authorized_keys \
        -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o PermitRootLogin=no \
        -o LogLevel=VERBOSE -o AllowUsers=sshore-fixture -o 'Subsystem=sftp internal-sftp'
)

export PATH="$fixture:$PATH"
export SSHORE_TEST_OPENSSH="$fixture/sshore" SSHORE_STATE_DIR="$fixture/state" TERM=xterm NO_COLOR=1
export SSHORE_TEST_CGROUP="$fixture/sshore"
cd /fixture/repo/tests/integration
/fixture/integration.test -test.run "$(cat /fixture/pattern)" -test.v -test.timeout 90s || {
    status=$?
    cat "$fixture/sshd.log" >&2
    exit "$status"
}
