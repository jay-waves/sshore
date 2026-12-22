# Remaining PTY work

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
