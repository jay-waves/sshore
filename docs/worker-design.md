# Worker interfaces and ownership

The CLI, worker arguments and remote protocols remain stable. This document describes
the current launch boundaries and a proposed follow-up for PTY scheduling.

## Where ownership changes

| Operation | Local owner and child | Ready evidence | Stop |
| --- | --- | --- | --- |
| Managed PTY | Workspace shares `ssho-pty` | First PID report | Close control, drain output |
| Direct tunnel | CLI runs capture | Validated virtual IP | End process and return status |
| Reverse tunnel | Daemon runs forwarder | Validated virtual IP | Cancel process context |
| Import | Daemon runs mount | Virtual volume and authorized directory | Revoke grant |
| Reverse export | Daemon runs exporter | Remote mount point | Close stdin |
| Incoming reverse mount | Dial handler holds lease | Mount RPC | Close inherited stop pipe |

There are three distinct decisions. A child can be ready to serve, the initiator can commit
ownership to the daemon, and a remote peer can reconnect to an existing task. Only the second
decision belongs in the daemon's startup exchange. Keep SSH reconnect in
[with_ssh](../common/ssh_client.cpp) and peer identity checks in
[mount_main](../mount/mount_main.cpp). Never re-run the CLI operation on a lost reply.

## Native lifecycle

The [daemon](../cmd/ssho/daemon_tasks.go) assigns the task ID and owns the commit decision.
The [CLI connection](../cmd/ssho/resources.go) handles authentication prompts and
acknowledgements. The launchers receive a working directory, environment, diagnostic writer
and prompt function. They do not read CLI messages or wait for a commit.

The [tunnel launcher](../cmd/ssho/tun.go) returns a validated address and a
[running worker](../cmd/ssho/native_worker.go). The direct CLI and daemon use the same
address parser. Only the daemon maps the reverse tunnel address into its task record.
The foreground CLI prints the address and forwards the worker's exit code.

The [mount launcher](../cmd/ssho/mnt.go) prepares the mount metadata and optional shell route.
The first import reserves the remote hostname. [Later imports](../cmd/ssho/mount_scopes.go)
share the volume when their SSH configuration and policies match. Each committed task adds
one directory authorization. A stop releases only that grant. The final grant closes stdin.
The exporter resolves overlapping directories against the most specific active root.
FUSE and WinFsp mount the same virtual tree. Only the exporter lists virtual ancestors.
An automatic volume starts with the first task ID and reports the volume root at readiness.
Reverse exports expose a single fixed grant at /.
A reverse export sends the daemon-assigned identity to the remote host.
Neither operation requires the daemon to relay filesystem traffic.

```text
CLI                 daemon                           native child
launch ──────────►  admit, reserve UID
prompt ◄─────────►  resolve credentials
                    start ─────────────────────────► read secret
                    [import only] ◄───────────────── prepare host, address, paths
                    reserve hostname
                    [import only] ─────────────────► mount
                    validate result ◄─────────────── ready
ready ◄───────────  await commit or exit
commit ──────────►  install stop and publish mount
started ◄─────────  release CLI connection
                    wait, remove task ◄───────────── exit
```

The launcher reaps a child that fails during startup. After readiness a single goroutine
drains stdout, calls `Cmd.Wait` and signals completion. The owner can observe completion
while waiting for a commit. A worker already known to have exited cannot be published,
even if it exited successfully.

Before commit, CLI loss or rejection cancels the child and the daemon waits for cleanup.
The daemon serializes publication with stop requests and checks cancellation again under
the stop lock. Shell path lookup and environment imports see the final mount point only
after publication. Losing the final reply leaves a committed worker running.
See the [commit and process tests](../cmd/ssho/native_worker_test.go).

### Limits of further separation

- Serialize initial launches per host. Later grants use the existing command pipe after CLI
  commit. Only the exporter handles filesystem path selection.
- Moving a foreground tunnel into the daemon would change its lifetime and exit status
  handling. Keep it directly attached to its CLI.
- A shared process can couple unrelated failures and credential lifetimes. The shared Go
  launcher starts the child, writes credentials and reaps the process. Each native process owns its protocol, SSH
  reconnect policy and cleanup.

## Native stdin

[NativeWorkerHandoff](../internal/ssh/native_worker.go) assembles arguments and supplies
a credential line after excluding CR, LF and NUL. Launchers clear the credential buffer
after use and on failure. The mount timeout includes authentication. The tunnel readiness
timeout begins after authentication setup, before spawning the child.

| Child | After secret |
| --- | --- |
| Capture or forward over SSH | Close stdin |
| Managed mount | Read preparation, reserve host, write `mount`, then update grants |
| Managed exporter | Write bounded registration JSON and keep stdin open |

Keep small role-specific decoders. A tunnel emits `READY` with an address. A mount emits
`ready` with a path that may contain spaces. Preserve line limits and surface the scanner
error with the failed phase. Drain remaining stdout before `Cmd.Wait` when using StdoutPipe.
Keep diagnostics on stderr. Do not introduce a common JSON envelope for these few lines.

Incoming mounts use stdin and stdout for binary traffic. Retain the independent stop pipe,
the lease through filesystem teardown and the WSL channel pump that avoids waiting for input
EOF from a peer waiting for exit status. See [runChannelMount](../cmd/ssho/mnt.go).

## PTY sessions

[Workspace](../cmd/ssho/workspace.go) uses the [session API](../internal/pty/transport.go)
for input, resizing, signals and inspection. Concurrent inspections share one request.
The decoder consumes late reports before accepting another query. The workspace replaces
a failed connection on demand and closes the worker on shutdown.

On Linux, the daemon starts each PTY worker directly in a private cgroup and keeps the
kill handle. Each shell runs in its own subgroup. After the worker exits, even by SIGKILL,
the daemon kills any remaining descendants and removes the subtree. If both processes
are killed, cleanup depends on the host service manager.

The [session handler](../cmd/ssho-pty/session.go) consumes Yamux requests. Separate data
and control streams allow input half-close, cancellation during backpressure and output
drain after exit.

### Isolate blocking operations in a separate change

The single workspace loop synchronously waits for the first PID and can spend five seconds
writing input to a stalled session. Reproduce with two sessions before changing scheduling.
Move startup I/O outside the loop only after reserving a unique task ID and recording the
frontend generation. Return completion to the loop. If the frontend detached, changed turn
or the daemon began draining, cancel and reap the pending session. Never replay a start.

For input, keep a bounded byte budget per session and one ordered writer. When full, apply
backpressure to the sending frontend outside the workspace loop. Keep control independent.
Test ordering across focus changes and ensure a blocked session cannot stall a sibling.
This scheduling change carries more risk than encapsulating the protocol.

## Migration gates

Land each row independently with tests first. Run the matching platform CMake preset.

| Change | Failure cases to pin down | Existing coverage |
| --- | --- | --- |
| Credentials | Bad delimiters, write failure, stalled reader | [SSH][auth], [args][args] |
| Ownership | Early exit, commit vs stop, lost reply, one reap | [Tunnel][tun], [mount][mnt] |
| PTY API | Late inspect, partial pair, exit before drain | [Transport][pty], [worker][adapter] |
| Scheduling | Stalled start or input, detach, sibling progress | [Loop][loop], [ConPTY][win] |

[auth]: ../tests/integration/native_ssh_test.go
[args]: ../cmd/ssho/worker_args_test.go
[tun]: ../tests/integration/tunnel_ssh_test.go
[mnt]: ../tests/integration/mount_native_test.go
[pty]: ../internal/pty/transport_test.go
[adapter]: ../tests/integration/worker_windows_test.go
[loop]: ../cmd/ssho/server_test.go
[win]: ../tests/integration/client_windows_test.go

Use controllable pipes and explicit barriers for race tests. Run `integration-ssh`,
`integration-tunnel` and `integration-mount` after native changes. Exercise real platform
PTY and WSL paths separately. Keep reconnect identity, interrupted writes, nested grant
revocation and cleanup during reconnect backoff in the regression set.
