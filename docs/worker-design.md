# Worker interfaces and ownership

Design proposal against `eec90a09`. Keep the CLI, worker arguments, remote protocols and
data paths stable during the first migration.

## Where ownership changes

| Operation | Local owner and child | Ready evidence | Stop |
| --- | --- | --- | --- |
| Managed PTY | Workspace shares `ssho-pty` | First PID report | Close control, drain output |
| Direct tunnel | CLI runs capture | Validated virtual IP | End process and return status |
| Reverse tunnel | Daemon runs forwarder | Validated virtual IP | Cancel process context |
| Import | Daemon runs mount | Approved host and root, then local mount point | Close stdin |
| Reverse export | Daemon runs exporter | Remote mount point | Close stdin |
| Incoming reverse mount | Dial handler holds lease | Mount RPC | Close inherited stop pipe |

There are three distinct decisions. A child can be ready to serve, the initiator can commit
ownership to the daemon, and a remote peer can reconnect to an existing task. Only the second
decision belongs in the daemon's startup exchange. Keep SSH reconnect in
[with_ssh](../common/ssh_client.cpp) and peer identity checks in
[mount_main](../mount/mount_main.cpp). Never re-run the CLI operation on a lost reply.

## 1. Return a running resource to the daemon

Today [runDaemonResource](../cmd/ssho/daemon_tasks.go) passes a handoff callback down to
[mount](../cmd/ssho/mnt.go) and [reverse tunnel](../cmd/ssho/tun.go). Each launcher calls
back into the daemon and then waits. The tunnel passes an IP, cancel function and completion
channel through two layers. Mount keeps its cleanup and authentication timer on the stack
through the worker's lifetime. The daemon copies selected fields from a second Resource.

Have each launcher return a concrete value after validating readiness. Keep it private to
`cmd/ssho`. The following is the proposed shape.

```go
type runningResource struct {
    record Resource
    mount  *registeredMount
    stop   resourceStop
    wait   func() error
}
```

The resource launcher receives the admitted record, retaining its UID and account.
It owns every startup failure through process reap. On success the caller owns exactly one
wait. Mount transfers its live context with the result. Cancel it after wait, including on
rollback. Keep the startup timer separate so stopping the timer cannot cancel a running mount.

```text
CLI                 daemon                           native child
launch ──────────►  admit, reserve UID
prompt ◄─────────►  resolve credentials
                    start ─────────────────────────► read secret
                    [import only] ◄───────────────── prepare host, address, paths
                    reserve root and stop descendants
                    [import only] ─────────────────► mount
                    validate result ◄─────────────── ready
ready ◄───────────  await commit or exit
commit ──────────►  install stop and publish mount
started ◄─────────  release CLI connection
                    wait, remove task ◄───────────── exit
```

- Collapse `resourceHandoff` and `runReverseTun` into one daemon-owned commit path. Let the
  daemon own one waiter and a buffered completion channel. Race child completion against
  commit, cancellation and the existing acknowledgement timeout. Consume completion once.
  If exit is already observed, fail startup even for a zero exit. An exit after publication
  is a normal lifecycle event. No process check can guarantee future liveness.
- Before commit, CLI loss or rejection cancels the child and joins the waiter. After commit,
  losing `started` leaves the task running. Serialize stop installation with `requestStop`
  and recheck cancellation under the same lock. Release locks before waiting or writing.
- Keep the host reservation visible during preparation. Publish only validated result fields
  under the task lock. Avoid replacing the whole record from a stale copy. Expose the
  registered mount to path lookup only at commit.
- Keep the direct tunnel in the foreground. Share its launch and readiness parser with the
  reverse tunnel. Preserve exit codes and the WSL path without SSH credentials.

## 2. Give native stdin one writer

[NativeWorkerHandoff](../internal/ssh/native_worker.go) already assembles arguments and
credentials. Add a consuming `WriteSecret(io.Writer) error` there. Validate CR, LF and NUL
consistently, write the bytes and one newline, then clear the buffer on success or failure.
Keep cleanup for errors before the write. This removes both tunnel copies of the append,
capacity check and clear logic. The foreground caller currently omits the multiline check.

Use an explicit stdin pipe for SSH launches. Start cancellation monitoring before writing
so a child that never reads cannot strand startup. Preserve the mount timeout including
authentication and the tunnel readiness timeout beginning at process start.

| Child | After secret |
| --- | --- |
| Capture or forward over SSH | Close stdin |
| Managed mount | Read preparation, reserve root, write `mount` and keep stdin open |
| Managed exporter | Write bounded registration JSON and keep stdin open |

Keep small role-specific decoders. A tunnel emits `READY` with an address. A mount emits
`ready` with a path that may contain spaces. Preserve line limits and surface the scanner
error with the failed phase. Drain remaining stdout before `Cmd.Wait` when using StdoutPipe.
Keep diagnostics on stderr. Do not introduce a common JSON envelope for these few lines.

Incoming mounts use stdin and stdout for binary traffic. Retain the independent stop pipe,
the lease through filesystem teardown and the WSL channel pump that avoids waiting for input
EOF from a peer waiting for exit status. See [runChannelMount](../cmd/ssho/mnt.go).

## 3. Make a PTY session the workspace interface

[Workspace](../cmd/ssho/workspace.go) currently opens streams, builds requests and manages
per-session reports. [Dispatch](../cmd/ssho/dispatch.go) writes directly to Yamux.
Move the client-side protocol into [internal/pty](../internal/pty/transport.go).

- Expose start, input, resize, signal, inspect, cancel and wait. Keep the existing worker-side
  receive and notify adapter. Hide stream pairing, request encoding and deadlines from the
  workspace. Preserve the open lock and discard the mux on a partial pair.
- Keep separate data and control streams. Preserve half-close, cancellation while output is
  blocked, and output drain after exit. Keep SSH and Yamux adapters sharing
  [launch.run](../cmd/ssho-pty/session.go). Explicit SSH and VSOCK modes have integration
  callers even though the workspace uses only local pipes.
- Move inspect bookkeeping out of [shell](../cmd/ssho/server.go). Snapshot already queries
  outside the event loop. Today a late report can satisfy the next query after a 250 ms
  timeout. Allow one outstanding inspect per session. Share its result among concurrent
  callers, discard a late result if all left, and wake waiters on exit. Keep one decoder.
- Document worker lifetime explicitly. The current loop closes the worker on workspace
  shutdown and replaces a closed mux on demand. [Network](network.md) describes release on
  last session exit. Keep workspace lifetime for this migration and reconcile the docs
  and lifecycle test together.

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
| PTY API | Late inspect, partial pair, exit before drain | [Transport][pty], [SSH][adapter] |
| Scheduling | Stalled start or input, detach, sibling progress | [Loop][loop], [ConPTY][win] |

[auth]: ../tests/integration/native_ssh_test.go
[args]: ../cmd/ssho/worker_args_test.go
[tun]: ../tests/integration/tunnel_ssh_test.go
[mnt]: ../tests/integration/mount_native_test.go
[pty]: ../internal/pty/transport_test.go
[adapter]: ../tests/integration/worker_ssh_windows_test.go
[loop]: ../cmd/ssho/server_test.go
[win]: ../tests/integration/client_windows_test.go

Use controllable pipes and explicit barriers for race tests. Run `integration-ssh`,
`integration-tunnel` and `integration-mount` after native changes. Exercise real platform
PTY and WSL paths separately. Keep reconnect identity, interrupted writes, nested mount
replacement and cleanup during reconnect backoff in the regression set.
