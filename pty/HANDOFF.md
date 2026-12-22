# Remaining PTY work

## Managed shell transport

- Keep [the remote contract](../docs/network.md#ssh-commands) fixed across TCP and WSL.
  Replace the private `ssho daemon shell-stdio` handoff with direct daemon IPC when the
  native worker can perform setup. Keep task ownership in the daemon.

- [WSL managed shells](../cmd/sshore/wsl_managed.go) use native SSH for service exec and
  loopback forwarding. Each stream starts its own worker. Reuse one authenticated connection
  for sibling channels, propagate SSH exit status and verify half-close and cancellation.
- [legacy/ssh](legacy/ssh/worker.go) still serves other WSL account operations through
  [dialAccount](../cmd/sshore/wsl_shell.go). Delete this bridge and the raw --service relay
  once those callers and their integration fixtures migrate. Keep the general Go SSH client
  in [internal/ssh](../internal/ssh/) for TCP connections, trust, copy-id and ping.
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
