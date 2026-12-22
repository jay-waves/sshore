# Remaining PTY work

## Replace and delete the legacy Go SSH client

[legacy/ssh](legacy/ssh/) is still compiled. Remove it after migrating its callers.

- Preserve the existing SSH-over-vsock route and [managed worker](native/main.cpp).
  [dialAccount](../cmd/sshore/wsl_shell.go) still uses the Go client over the worker
  bridge on WSL and Go SSH over TCP elsewhere. Move service exec, half-close, exit status
  and sibling direct-tcpip channels to native code. Verify reconnect and retained tasks.
- Move shared configuration and control framing out before deleting the package.
  Account for copy-id, host trust, jump hosts and explicit SSH ping.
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
  foreground signals, termios and clone3 ownership in [local_linux.cpp](native/local_linux.cpp).
- Replace the native polling loops and check backpressure during cancellation and detach.
- Connect remaining [process identity](../common/process.hpp) consumers.
- Port the Darwin arm64 terminal and process queries before enabling native workers on macOS.
  The previous Go implementations are in `24284c0:pty/legacy/internal`.
- Migrate the Windows integration harness away from its old internal/pty dependency.
- Compare [tmux](../tests/integration/tmux_linux_test.go) and
  [cgroup](../tests/integration/cgroup_linux_test.go) workflows.
