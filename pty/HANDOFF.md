# Remaining PTY work

## WSL

- [Managed clients](../cmd/sshore/wsl_shell_windows.go) use the regular guest service for
  setup and [native Yamux flows](../tunnel/tunnel_client.cpp) for daemon data. The guest
  daemon still owns task identity, retention, switch and attach. Keep this path working
  until the direct SSH route supports the same operations.
- Hand the native [WSL worker](native/routes.cpp) to the guest account daemon before
  spawning a PTY. Obtain a delegated cgroup v2 scope, bind the session to the daemon's
  task ID and use daemon-provisioned worker keys. The standalone integration fixture uses
  a systemd scope and temporary keys. Do not use that fixture for production startup.
- Verify detach, reattach, same-host switches, parent death and cleanup with missing
  delegation. Then retire the separate pipe setup and callback bridge for PTY clients.
  Audit non-PTY services, commands, UNC home expansion and status before removing Go WslLaunch.

## Other platforms and shared work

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
