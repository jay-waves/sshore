# Remaining PTY work

- Move Linux master readiness to Corosio posix_stream_descriptor. Keep controlling terminal,
  foreground signals, termios and clone3 ownership in [local_linux.cpp](native/local_linux.cpp).
- Replace the native polling loops and check backpressure during cancellation and detach.
- Connect remaining [process identity](../common/process.hpp) consumers.
- Port the Darwin arm64 terminal and process queries before enabling native workers on macOS.
  The previous Go implementations are in `24284c0:pty/legacy/internal`.
- Migrate the Windows integration harness away from its old internal/pty dependency.
- Validate concurrent channels, abrupt disconnect, daemon crash cleanup and missing WSL delegation.
- Compare [tmux](../tests/integration/tmux_linux_test.go) and
  [cgroup](../tests/integration/cgroup_linux_test.go) workflows.
