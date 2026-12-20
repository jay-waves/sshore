# Native PTY worker handoff

## Decision and scope

Go owns terminal emulation, escape sequences, key bindings, layout, pane identity and
attachment policy. The daemon owns registered work. C++ owns SSH connections and channels,
PTYs, child processes, signals, output draining and process-tree cleanup.
One pane uses one SSH session channel.
All routes use standard SSH, including local IPC and WSL. Only dialing changes.

The first milestone is an interactive shell or command with resize, input, output and exit
reporting. Multiple independent channels may share a connection. Keep the owning connection
alive across UI detaches. SSH alone cannot reattach a new connection to an old channel.
Defer recovery after daemon restart, history replay, custom SSH requests and forwarding.

## Temporary worker boundary

[main.cpp](native/main.cpp) currently serves one session. Replace its temporary framing
once the native SSH server path works. Frames carry a tag and big-endian uint16 length.
D carries bytes, R carries two big-endian uint16 cell dimensions and S carries an SSH
signal name. Stdout carries raw output. The prototype uses 255 when SSH supplies no
numeric status. Windows supports TERM and KILL via Job termination.

## Target connection model

| Route | Byte stream used for SSH | PTY owner |
| --- | --- | --- |
| Local Windows | User-restricted named pipe | Windows worker |
| Local Linux | Unix socket in a private runtime directory | Linux worker |
| WSL | Raw duplex stdio into the selected distro | Linux worker in that distro |
| Remote | TCP to an SSH server | Remote server or native worker |

The daemon requests a native connection. C++ runs the SSH client on every route. The UI uses
the daemon's session handle. An existing remote SSH server can satisfy the channel contract
directly. Native process-tree guarantees apply only where our worker owns the child.

For local and WSL workers, provision a trusted host key and authorize the daemon's client
key through a protected bootstrap path. Verify both peers. Scope trust to the user and
endpoint, including distro identity. Keep credentials out of argv and SSH bytes out of logs.
Use existing remote known-hosts or pin policy for TCP.

## API contract

The [Go API](pty.go) describes the binding to the native worker. The [old Go sources](legacy/) preserve
their original paths for remaining parity work. Remove each ported file.
Imports and callers are intentionally unresolved.
Import `github.com/jay-waves/sshore/pty` directly. Native sources live in [native/](native/).

Configure a Backend for WSL, SSH, PlainShell or LocalShell. Dial once per connection,
then Open and Start per pane. PlainShell uses the destination SSH server directly.
For required tree ownership, assert ProcessControl before opening a managed session.
Reject unsupported routes. Never infer containment from SSH signal support.

Native operations map directly to SSH. Each channel accepts one successful start.
Validate size in cells (1 through 32767 per axis) before narrowing to native types.

| Operation | SSH mechanism |
| --- | --- |
| Dial(endpoint) | Stream, SSH handshake, host verification and user authentication |
| Open(size, term, modes) | Open session channel, request pty-req and await success |
| Start(shell or command) | Request shell or exec and await success |
| Read / Write | Channel data with SSH flow control, merged PTY output |
| Resize(cols, rows) | window-change, pixel dimensions optional |
| Signal(name) | signal using an SSH signal name without SIG |
| CloseWrite | Channel EOF, continue reading output |
| Wait | Drain data, collect exit-status or exit-signal, then channel close |
| Close | Cancel this channel and release its resources |

Exec carries a command string. Define quoting at the target shell boundary. Send ordinary
keystrokes, including Ctrl-C, as data so the terminal line discipline can interpret them.
EOF is directional and does not imply process exit. Report missing exit information as
unknown. Never replay a start request automatically after transport loss.

Keep SSH parsing outside platform code. Serialize libssh calls per connection and bound
queued bytes per channel. A slow pane must not stall other channels.

## Remaining platform work

- Linux needs systemd delegation acquisition from the
  [Go reference](legacy/internal/sys/cgroup_systemd_linux.go) and SSH terminal mode decoding.
- Migrate daemon process identity callers to [process.hpp](../common/process.hpp).
- Connect the WSL launcher to the authenticated Linux worker. Keep SSH on raw stdio,
  drain stderr separately and distinguish missing worker, missing delegation, authentication
  failure and distro shutdown. The daemon owns the launcher through SSH teardown.

## Next implementation and acceptance checks

1. Implement the native libssh server and verify socket requirements.
   Bridge pipes or stdio to a supported duplex socket if necessary. Keep SSH on the wire.
2. Exercise a local SSH client/server pair with host-key rejection, failed authentication,
   shell and exec, binary input, resize, final output, nonzero exit and two isolated channels.
3. Verify [Linux tree ownership](../common/process_tree_linux.cpp) through WSL stdio.
   Include an escaping descendant, missing cgroup delegation, daemon disconnect and UI detach while work runs.
4. Compare [tmux](../tests/integration/tmux_linux_test.go) and
   [cgroup](../tests/integration/cgroup_linux_test.go) behavior before replacing Go paths.
