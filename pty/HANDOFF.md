# Remaining PTY work

## Managed shell transport

- Verify [dial](../cmd/sshore/server_stdio.go) on TCP and WSL, including concurrent exec,
  half-close, cancellation and exit status on sibling channels.
- Verify [local worker sharing](../internal/pty/managed.go) across terminals, environment
  isolation, worker crash recovery and cleanup after the last channel closes.
- The removed Go patch skipped the unsigned public-key query for one explicitly selected
  unencrypted key, saving one RTT. Verify native direct signing with Ed25519 and RSA SHA-2.
  Keep encrypted keys locked until accepted. Buffered banner reads saved calls, not an RTT.
- Automatic Go probes and ServerAliveInterval/ServerAliveCountMax support were removed.
  Explicit ping remains. TCP keepalive cannot detect an unresponsive SSH process.
  Decide which native connections need SSH probes. The former policy counted only validated
  inbound packets as activity (15 s idle by default) and required an outstanding probe to
  receive a reply within three intervals. Test silent peers and active transfers.

## WSL

- Validate managed create, detach, attach from a separate guest login, inventory and kill.
  Check concurrent SSH channels, abrupt disconnect and guest daemon crash cleanup.
- Verify that missing guest cgroup delegation fails at PTY creation and leaves no stale task.
- Check guest service startup with a missing or incompatible Linux installation.

## Other platforms and shared work

- Move Linux master readiness to Corosio posix_stream_descriptor. Keep controlling terminal,
  foreground signals and termios in [local.cpp](posix/local.cpp), and clone3
  ownership in [terminal_linux.hpp](posix/terminal_linux.hpp).
- Replace the native polling loops and check backpressure during cancellation and detach.
- Connect remaining [process identity](../common/process.hpp) consumers.
- Compile `ssho-darwin-pty` on macOS arm64 and verify child cleanup and process identity
  before enabling native workers.
- Migrate the Windows integration harness away from its old internal/pty dependency.
- Compare [tmux](../tests/integration/tmux_linux_test.go) and
  [cgroup](../tests/integration/cgroup_linux_test.go) workflows.
