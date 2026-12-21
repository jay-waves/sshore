# Native PTY handoff

## Ownership and routing

```mermaid
flowchart TD
    D["Go daemon · TaskID and attachments"] --> M["pty.Manager"]
    M -->|stdin and stdout| C["ssho-pty · C++ SSH client"]
    C -->|Linux · Unix socket pair| L["ssho-shell · Linux"]
    C -->|Windows · inherited pipes| W["ssho-shell.exe · Windows"]
    G["WSL guest daemon"] -->|guest task| M
    C -. standalone VSOCK .-> L
    C -->|TCP · direct SSH| R["Remote SSH endpoint"]
    L --> P["Linux PTY + cgroup v2"]
    W --> J["CorePTY + Job Object"]
    R --> T["Endpoint owns the PTY and processes"]
```

[TaskID](../internal/taskid/id.go) belongs to the account daemon. The [Go adapter](pty.go)
starts one client process per task. The [session](../internal/tmux/task.go) retains the worker
and observes output while detached. The [attachment](../internal/tmux/attachment.go) owns an
input lease. Closing input sends EOF. Closing the task requests cancellation.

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

The [account daemon](../cmd/sshore/shell_task.go) creates two Ed25519 key pairs on first use
in a private directory. It passes the directory to both local workers via SSHO_WORKER_KEYS,
strips it from the terminal environment and removes it on orderly shutdown. Standalone workers
default to .ssh/ssho_client and .ssh/ssho_host with the corresponding .pub files.
A standalone WSL connection requires an explicit guest host public key.

Managed [WSL shells](../cmd/sshore/wsl_shell_windows.go) register in the guest daemon.
The [hosted route](../cmd/sshore/ssh_task.go) uses the service for task registration and
attachment. Only ordinary unpinned shells may fall back to plain SSH if the service is unavailable.

The [Linux daemon](../internal/sys/cgroup_systemd_linux.go) requests one delegated user
scope before publishing its listeners. Linux workers inherit the subtree and create one
child cgroup per pane. Standalone launches need an already delegated parent.

## Worker protocol

[Go](pty.go) and the [native client](native/main.cpp) use a tag, a big-endian uint16 length
and a payload. Stdin carries data D, resize R, signal S, metadata request I, EOF E and cancel X.
Output with --framed-output starts with R. A managed channel then sends I before any data D.
The final frame distinguishes numeric status C, exit signal S, missing status M and cancellation X.
The worker process exit code reports transport failures. Standalone stdout remains raw by default.

[ssho-shell](native/server.cpp) accepts SSHO_INFO=1 to negotiate process reports on SSH extended
data. Each report has a big-endian uint16 length and four NUL-separated fields for PID, shell,
working directory and foreground name. INFO@sshore requests a refresh. Plain SSH keeps both
output streams as terminal data. A failed attachment never closes stdin on a retained session.

## Remaining work

- Move Linux master readiness to Corosio posix_stream_descriptor. Keep controlling terminal,
  foreground signals, termios and clone3 ownership in [local_linux.cpp](native/local_linux.cpp).
- Replace the native polling loops and check backpressure during cancellation and detach.
- Connect remaining [process identity](../common/process.hpp) consumers.
- Migrate the Windows integration harness away from its old internal/pty dependency.
- Validate concurrent channels, abrupt disconnect, daemon crash cleanup and missing WSL delegation.
- Compare [tmux](../tests/integration/tmux_linux_test.go) and
  [cgroup](../tests/integration/cgroup_linux_test.go) workflows.
