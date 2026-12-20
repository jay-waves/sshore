# Native PTY handoff

## Ownership and routing

```mermaid
flowchart TD
    D["Go daemon · TaskID and attachments"] -. pending integration .-> M["pty.Manager"]
    M -->|stdin and stdout| C["ssho-pty · C++ SSH client"]
    C -->|Linux · Unix socket pair| L["ssho-shell · Linux"]
    C -->|Windows · inherited pipes| W["ssho-shell.exe · Windows"]
    C -->|WSL 2 · SSH over VSOCK| L
    C -->|TCP · direct SSH| R["Remote SSH endpoint"]
    L --> P["Linux PTY + cgroup v2"]
    W --> J["CorePTY + Job Object"]
    R --> T["Endpoint owns the PTY and processes"]
```

[TaskID](../internal/taskid/id.go) belongs to the account daemon. The [Go adapter](pty.go)
starts one client process per task. The daemon must retain the worker and drain its output
while the UI is detached. Closing input sends EOF. Closing the task requests cancellation.

[ssho-pty](native/main.cpp) uses one SSH connection and channel per invocation.
[Transport selection](native/routes.cpp) changes how the client reaches its SSH peer.
The [plain shell launcher](../cmd/sshore/plain_shell.go) uses the same
[SSH client](../common/ssh_client.cpp) without registering a daemon task.
[Windows](native/shell_windows.cpp) and [Linux](native/local_linux.cpp) workers resolve
the shell and apply the [task environment](native/environment.cpp) in the target account.
On reattach, Manager.Redraw sends WINCH. CoreHost repaints at the current dimensions.
Linux briefly changes the width and restores it unless a newer resize won.
An ordinary remote SSH server cannot promise our descendant cleanup. Managed remote
operation needs a direct SSH endpoint backed by ssho-shell. Never nest SSH inside exec.

[ssho-shell](native/server.cpp) receives a connected socket or raw duplex stdio.
It authenticates a pinned user key, serves session channels and starts one PTY per pane.
[Corosio socket pairs](native/wire.cpp) adapt pipes to libssh. The Linux local path passes
the socket directly. The [WSL worker](../docs/wsl-transport.md) accepts one host
connection under the launching account.

Local key files default to .ssh/ssho_client and .ssh/ssho_host under the respective
accounts. Each peer needs the other public key with the .pub suffix. WSL requires
an explicit host public key for the chosen distro. Provision these files separately.

The [Linux daemon](../internal/sys/cgroup_systemd_linux.go) requests one delegated user
scope before publishing its listeners. Linux workers inherit the subtree and create one
child cgroup per pane. Standalone launches need an already delegated parent.

## Remaining work

- Wire daemon registration, detach, cancellation and output delivery to pty.Manager.
  Retire superseded [Go references](legacy/) as their callers migrate.
- Provision protected worker keys. Reject managed requests to ordinary remote servers.
- Replace temporary stdin framing and polling. D carries bytes, R dimensions, S a signal,
  E input EOF and X cancellation. Preserve exit signals and missing status across the CLI.
- Move Linux master readiness to Corosio posix_stream_descriptor. Keep controlling terminal,
  foreground signals, termios and clone3 ownership in [local_linux.cpp](native/local_linux.cpp).
- Connect daemon [process identity](../common/process.hpp) callers.
- Route WSL shell startup through the guest daemon so it inherits the guest scope.
- Validate concurrent channels, abrupt disconnect and missing WSL delegation.
- Compare [tmux](../tests/integration/tmux_linux_test.go) and
  [cgroup](../tests/integration/cgroup_linux_test.go) workflows before switching callers.
