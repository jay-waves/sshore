# Native PTY worker handoff

## Decision and scope

Go owns terminal emulation, escape sequences, key bindings, layout, pane identity and
attachment policy. The daemon owns registered work. Native code owns PTYs, child processes,
signals, output draining and process-tree cleanup. One pane uses one SSH session channel.
All routes use standard SSH, including local IPC and WSL. Only dialing changes.

The first milestone is an interactive shell or command with resize, input, output and exit
reporting. Multiple independent channels may share a connection. Keep the owning connection
alive across UI detaches. SSH alone cannot reattach a new connection to an old channel.
Defer recovery after daemon restart, history replay, custom SSH requests and forwarding.

## What runs today

The opt-in Windows x64 prototype is separate from the Go runtime. From the repository root,
follow [Windows setup](../BUILD.md) and run

```bash
cmake --preset pty
cmake --build --preset pty
target/pty/bin/ssho-pty.exe --help
```

- [main.cpp](native/main.cpp) uses [Corosio/Capy](../common/coroutines.hpp) and the existing
  [SSH client](../common/ssh_client.cpp). It handles one session and polls every 5 ms when idle.
- [local.cpp](native/local.cpp) starts a Windows child in a kill-on-close Job Object using the
  existing [CorePTY DLL](corepty/corepty.h). The DLL remains a separate build artifact.
- The temporary stdin format is a tag, big-endian uint16 length and payload. D carries bytes.
  R carries two big-endian uint16 values for columns and rows. SSH mode reads a secret line
  first. Stdout carries raw output. Closing stdin ends input while output drains.
- Windows supports TERM and KILL via Job termination. Send Ctrl-C as input.
- `--wsl DISTRO --worker COMMAND` passes redirected stdin, stdout and stderr directly to
  WslLaunch as the distro default user. The caller drains stderr separately. The command
  must be trusted. For a prototype session use the installed Linux worker with `--local`.
  This launcher does no SSH negotiation or framing itself.
- [local_linux.cpp](native/local_linux.cpp) implements Linux sessions. There is no SSH server
  or Go daemon integration here yet.
  [Libssh.cmake](../cmake/Libssh.cmake) enables WITH_SERVER for PTY builds. The worker acts as an SSH
  client for remote shells. Retire the temporary framing when the SSH server path works.
- [Live process identity](../common/process.hpp) has Windows and Linux implementations.
  Linux checks ownership and reads starttime through one procfs directory descriptor.
  Daemon callers still need migration.

## Target connection model

| Route | Byte stream used for SSH | PTY owner |
| --- | --- | --- |
| Local Windows | User-restricted named pipe | Windows worker |
| Local Linux | Unix socket in a private runtime directory | Linux worker |
| WSL | Raw duplex stdio into the selected distro | Linux worker in that distro |
| Remote | TCP to an SSH server | Remote server or native worker |

The Go daemon opens the stream and runs the same SSH client on every route. The UI uses
the daemon's session handle. An existing remote SSH server can satisfy the channel contract
directly. Native process-tree guarantees apply only where our worker owns the child.

For local and WSL workers, provision a trusted host key and authorize the daemon's client
key through a protected bootstrap path. Verify both peers. Scope trust to the user and
endpoint, including distro identity. Keep credentials out of argv and SSH bytes out of logs.
Use existing remote known-hosts or pin policy for TCP.

## API contract

The [Go API](pty.go) is a contract only. The [old Go sources](legacy/) preserve
their original paths for remaining parity work. Remove each ported file.
Imports and callers are intentionally unresolved.
Import `github.com/jay-waves/sshore/pty` directly. Native sources live in [native/](native/).

Configure a Backend for WSL, SSH, PlainShell or LocalShell. Dial once per connection,
then Open and Start per pane. PlainShell uses the destination SSH server directly.
For required tree ownership, assert ProcessControl before opening a managed session.
Reject unsupported routes. Never infer containment from SSH signal support.

Go operations map directly to SSH. Each channel accepts one successful start.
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

Evolve [session.hpp](native/session.hpp) into a private backend interface for spawn, asynchronous
read/write, resize, signal, wait and close. Keep SSH parsing outside platform code. Serialize
libssh calls per connection, bound queued bytes per channel and keep draining during shutdown.
A slow pane must not stall other channels. Reap each child once and make cleanup idempotent.

## Platform mechanisms

[process_tree](../common/process_tree.hpp) owns one task tree. The worker reaps the
leader and drains terminal output. Tree shutdown waits up to two seconds for
[Job Object](../common/process_tree_windows.cpp) active processes or
[cgroup v2](../common/process_tree_linux.cpp) subtree population to reach zero.
Linux requires an already delegated parent. Acquiring delegation from systemd remains
in the [Go reference](legacy/internal/sys/cgroup_systemd_linux.go).

### Windows

Reuse CorePTY open, resize and close. Attach the pseudoconsole and Job Object at process
creation. Close the job on cancellation, drain the output pipe through CoreHost shutdown
and release handles in owner order. Document supported signal mappings explicitly.

### Linux

Allocate a PTY master/slave pair. Start a new session, acquire the slave as controlling
terminal, set initial termios and window size, connect descriptors 0–2 and exec. Close the
unused ends. Use nonblocking master I/O, TIOCSWINSZ for resize and the foreground process
group for interactive signals. Drain remaining output and reap the child even on disconnect.

The shared process tree uses clone3 and CLONE_INTO_CGROUP at creation.
On cancellation kill the group, wait for it to empty and remove it. Check delegation before managed spawn.
Report missing capabilities explicitly. A process group cannot contain all descendants.

### WSL

Reuse [WslLaunch transport](../internal/wsl/transport.go) with multiplexing disabled.
Launch the Linux worker in the requested distro as the intended Linux user. Reserve stdin
and stdout for SSH from the first byte and drain stderr separately. SSH multiplexes channels.
Avoid an outer Windows PTY, an extra smux layer and a listening TCP port.

Use the Linux PTY backend unchanged. Probe cgroup v2 delegation inside the distro even if
systemd is present. Distinguish a missing worker, unavailable delegation, authentication
failure and distro shutdown. The daemon owns the launcher and closes it after SSH teardown.

## Next implementation and acceptance checks

1. Verify server support in the pinned libssh build and test its socket requirements.
   Bridge pipes or stdio to a supported duplex socket if necessary. Keep SSH on the wire.
2. Exercise a local SSH client/server pair with host-key rejection, failed authentication,
   shell and exec, binary input, resize, final output, nonzero exit and two isolated channels.
3. Verify [Linux tree ownership](../common/process_tree_linux.cpp) through WSL stdio. Include an escaping
   descendant, missing cgroup delegation, daemon disconnect and UI detach while work runs.
4. Compare [tmux](../tests/integration/tmux_linux_test.go) and
   [cgroup](../tests/integration/cgroup_linux_test.go) behavior before replacing Go paths.
