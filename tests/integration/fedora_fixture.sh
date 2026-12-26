#!/bin/sh
set -eu
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

fixture=$(mktemp -d)
chmod 755 "$fixture"
cp /fixture/ssho /fixture/ssho-pty /fixture/ssho-mount /fixture/ssho-export \
    /fixture/ssho-capture /fixture/ssho-forward "$fixture/"
install -d /usr/lib/ssho
install -m 755 /fixture/ssho-capture /fixture/ssho-forward /usr/local/bin/
install -m 755 /fixture/ssho-pty /usr/lib/ssho/
install -m 755 /fixture/ssho-mount /fixture/ssho-export /usr/local/bin/
install -o root -g root -m 755 /fixture/ssho /usr/local/bin/ssho
# Match the Linux package's eBPF capabilities for the SSH-side tunnel worker.
setcap cap_bpf,cap_net_admin+ep /usr/local/bin/ssho-capture
mkdir -p /run/sshd
# Docker exposes the FUSE device to the container. Allow the SSH test account
# to open it for unprivileged mounts through fusermount.
chmod 0666 /dev/fuse
# The root mirror test verifies access through the unprivileged SSH account.
chmod 0700 /root
ssh-keygen -q -t ed25519 -N '' -f "$fixture/identity"
ssh-keygen -q -t ed25519 -N '' -f "$fixture/host"
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity.pub" /home/sshore-fixture/authorized_keys
{
    printf '[127.0.0.1]:2222 '
    cat "$fixture/host.pub"
    printf '[198.18.0.2]:2223 '
    cat "$fixture/host.pub"
    printf '[198.18.0.6]:2224 '
    cat "$fixture/host.pub"
} > "$fixture/known_hosts"
# The disposable SSH account can also initiate an independent login.
install -o sshore-fixture -g sshore-fixture -m 600 "$fixture/identity" /home/sshore-fixture/nested-key
# Sudo searches system directories and only authorizes this fixture's port list.
cat > /etc/sudoers.d/sshore-fixture <<'EOF'
Defaults:sshore-fixture secure_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
Cmnd_Alias SSHO_PORTS = /usr/local/bin/ssho lsof, /usr/local/bin/ssho lsof *
sshore-fixture ALL=(root) NOPASSWD: SSHO_PORTS
EOF
chmod 0440 /etc/sudoers.d/sshore-fixture
# Docker mounts the private cgroup subtree read-only. Change the mount flags
# in this namespace without mounting the cgroup filesystem again.
cg=/sys/fs/cgroup
mount -o remount,bind,rw "$cg"
[ -f "$cg/cgroup.controllers" ] || { echo 'fixture requires cgroup v2' >&2; exit 1; }
# Give the SSH test account its own subtree.
ssh_uid=$(id -u sshore-fixture)
ssh_slice="$cg/user.slice/user-$ssh_uid.slice"
mkdir -p "$ssh_slice"
ssh_group="$ssh_slice/ssshore-fixture"
mkdir "$ssh_group"
chown sshore-fixture:sshore-fixture "$ssh_group" "$ssh_group/cgroup.procs" "$ssh_group/cgroup.subtree_control" "$ssh_group/cgroup.threads"
test_group="$cg/user.slice/user-0.slice"
mkdir -p "$test_group"
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec /usr/sbin/sshd -E "$fixture/sshd.log" -f /dev/null -p 2222 -h "$fixture/host" \
        -o ListenAddress=127.0.0.1 -o AuthorizedKeysFile=authorized_keys \
        -o 'SetEnv=SSHO_ID=bbbbbbbb SSHO=cccccccc SSHO_STATE_DIR=stale SSHO_ENV_TEST=retained' \
        -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o PermitRootLogin=no \
        -o PerSourcePenalties=no -o LogLevel=VERBOSE -o AllowUsers=sshore-fixture \
        -o 'Subsystem=sftp internal-sftp'
)
# The peer namespace serves both loopback and LAN targets. Port 2224
# listens only on the LAN address so a hard-coded loopback dial fails.
ip netns add sshore-peer
ip link add sshore-host type veth peer name sshore-peer0
ip link set sshore-peer0 netns sshore-peer
ip addr add 198.18.0.1/30 dev sshore-host
ip link set sshore-host up
ip netns exec sshore-peer ip link set lo up
ip netns exec sshore-peer ip addr add 198.18.0.2/30 dev sshore-peer0
ip addr add 198.18.0.5/30 dev sshore-host
ip netns exec sshore-peer ip addr add 198.18.0.6/30 dev sshore-peer0
ip netns exec sshore-peer ip link set sshore-peer0 up
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec ip netns exec sshore-peer /usr/sbin/sshd -E "$fixture/peer-sshd.log" \
        -f /dev/null -p 2223 -h "$fixture/host" \
        -o ListenAddress=198.18.0.2 -o ListenAddress=127.0.0.1 \
        -o AuthorizedKeysFile=authorized_keys -o PasswordAuthentication=no \
        -o KbdInteractiveAuthentication=no -o PermitRootLogin=no \
        -o PerSourcePenalties=no -o LogLevel=VERBOSE \
        -o AllowUsers=sshore-fixture -o 'Subsystem=sftp internal-sftp'
) &
(
    echo 0 > "$ssh_group/cgroup.procs"
    exec ip netns exec sshore-peer /usr/sbin/sshd -E "$fixture/peer-sshd-2.log" \
        -f /dev/null -p 2224 -h "$fixture/host" \
        -o ListenAddress=198.18.0.6 \
        -o AuthorizedKeysFile=authorized_keys -o PasswordAuthentication=no \
        -o KbdInteractiveAuthentication=no -o PermitRootLogin=no \
        -o PerSourcePenalties=no -o LogLevel=VERBOSE \
        -o AllowUsers=sshore-fixture -o 'Subsystem=sftp internal-sftp'
) &

export PATH="$fixture:$PATH"
export SSHO_SFTP_PROBE=/fixture/ssho-sftp-probe SSHO_FS_SERVER=/fixture/ssho-export
export SSHO_TEST_OPENSSH="$fixture/ssho" SSHO_TEST_CGROUP="$fixture/ssho"
export SSHO_TEST_MOUNT="$fixture/ssho-mount"
export SSHO_HOME="$fixture/.ssho" TERM=xterm NO_COLOR=1
cd /fixture/repo/tests/integration
/bin/sh -c 'echo $$ > "$1"; shift; exec "$@"' \
    set-cgroup "$test_group/cgroup.procs" /fixture/session.test \
    -test.run '^TestTerminal(Session|SlowAttach|WorkerLifecycle)$' -test.v -test.timeout 45s
/bin/sh -c 'echo $$ > "$1"; shift; exec "$@"' \
    set-cgroup "$test_group/cgroup.procs" /fixture/integration.test \
    -test.run "$(cat /fixture/pattern)" -test.v -test.timeout 90s || {
    status=$?
    cat "$fixture/sshd.log" >&2
    for log in /home/sshore-fixture/.ssho/logs/daemon.log "$SSHO_HOME/logs/daemon.log"; do
        if [ -f "$log" ]; then tail -n 60 "$log" >&2; fi
    done
    exit "$status"
}
