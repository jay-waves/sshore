# Runtime state handoff

Single working map for simplifying `internal/ipc`, `internal/tmux`, and `cmd/sshore`.
Update this file in place; it records the current design, not a protocol contract.

## State and dispatch

| State | Owner → readers / dispatch | Current simplification result or remaining coupling |
| --- | --- | --- |
| Wire | `cmd/sshore` owns shell messages and dispatch; `internal/ipc` owns bounded framing; mnt has SFTP messages; tun has its own config. | Removed `shellproto`. IPC stream writes require only a writer and write deadline; attachment lifetime and read deadlines stay in cmd. Route, approval, heartbeat and message validation stay in cmd. |
| Daemon | Owner lock + UID-bearing `daemonRecord`; `runDaemon` publishes/removes; `ensureLocalDaemonContext` locates/starts. | Removed constant `Name:"daemon"`; UID now marks an absent endpoint. Host info remains the live inventory's source. Lock, endpoint and process have distinct jobs. |
| HTTP admission | `serveDaemon`: `pending` bounds header sockets, `active` counts admitted handlers, `stopping` closes admission. | Task registry `draining` separately rejects task creation during reviewed shutdown. Keep these gates distinct. |
| Task registry | `entries[TaskID]` → stop/open/inventory/admin/workers; registry lock owns registration and names. | One live-task source of truth. Host-mount identity updates are atomic; nested stops happen after unlock. Unnamed shells keep an empty Name; selection and routing use TaskID. |
| Shell | `daemonTasks` allocates TaskID; `shellTask` dispatches/authenticates; `tmux.Session` owns process, terminal, attach and tree state. | Session keeps the typed TaskID; removed its duplicate from `shellTask`. PTY sessions and pipe commands now share `shell.Process{Program, Args, Env, Dir}` and its builder. PTY launches enter the task registry. `--live-on` retains the terminal across disconnects. |
| Shell tree | `forest` owns parent/child edges and input/held reservations; attach reserves, commits or rolls back; detach releases. | One claim phase enum. Reservation identity is kept through attach; parent pointer and child set remain under forest lock. |
| Attachment | `Attachment` owns terminal/control stream lifetimes, byte offsets and input lease; input lease owns its forest claim. `shellTask` owns message loop, approval metadata and dispatch. | `attachmentControl` is cmd-owned; IPC writes through the narrower writer/deadline interface. Removed tmux message parsing, approval fields, heartbeat policy, detach handshakes and application callbacks. One cmd protocol reader/writer is used on both sides of the shell connection. |
| Retention | Session owns pin deadline/timer, scope loss, owner claim, and parent exit; snapshots expose retained children. | Former retention file merged into `lifecycle.go`; only collapse states with transition coverage. |
| Inventory | Registry is live truth; history stores observations/routes; `resourceView` separates UID, kind, optional name. | UID selects/stops; explicit name labels. CLI merges history without making it live state. |
| Resource | `runDaemonResource` registers UID, starts worker, commits readiness, then owns stop/cleanup. | `Resource != nil` selects resource launch; removed the duplicate string `Kind`. `Auth` is passed to workers as their SSH auth broker. One typed stop callback handles kill or suspend; batch replies keep each result together. |
| Peer lease | Owner `(account ID, UID)` projects into one registry task; mount/network/reverse route create leases; stop fans out. | Registry lock owns identity and lease list; last lease removes projection. No synthetic owner or latest-connection state. |
| Tunnel | Account task owns logical tunnel; Linux/Windows worker owns OS routes; SSH agent or reverse stream carries traffic. | Stop follows task → worker → OS cleanup. Removed the unused daemon-owned `tun.Network` and direct tunnel fallback; direct devices start only in platform workers. |
| Resource route | `ResourceRoute` carries authenticated shell-parent hops; `Instance` selects the shell endpoint; `Peer` identifies the resource owner projected there. | These are distinct identities. Relays trim only the consumed hop and preserve `Peer`; endpoint lease provides stop fan-out. |
| Selection | `taskQuery` reads live tasks; saved observations supplement them; ID wins over explicit alias. | Two-pass candidate building keeps history read-only. Kill batches carry one selection record per target instead of parallel ID/name/options slices. |
| Client transition | Pending reply → input barrier → detach request → confirmed detach; only confirmation dispatches switch/approval. | `inputClosed` and `sent` encode separate writer and deadline facts; no safe collapse found. |
| Compatibility | IPC version range, exact release checks, SSH hello and mount compatibility flag. | Gates belong to different protocol boundaries; review each at its producer/consumer. |

## Design target

- One account registry owns each task. Cross-account identity is `(account ID, TaskID)`;
  `Name` is optional and never generated.
- Remote visibility is a projection with an authenticated stop route, not another owner.
- Shell process state stays in tmux; resource worker state stays with its registry task.
- Inventory, selection and display derive from live snapshots plus separate read-only history.
- Keep wire validation at the dispatch owner. `cmd/sshore` owns its shell protocol; `ipc` provides generic framing. mnt and tun own theirs. Avoid duplicate liveness counters and live state files.

## Ablation and evidence

1. ✓ Peer lease identity, fan-out stop and last-lease cleanup; local and Fedora checks pass.
2. ✓ Tmux claim/lifecycle simplification and merges; input lease owns tree claim; Session owns typed TaskID without a `shellTask` copy.
3. ✓ Selection projection and display-file merge; TaskID remains metadata, route key remains opaque.
4. ✓ Moved the shell schema and dispatch into `cmd/sshore`; tmux no longer parses shell messages. `setup_ready` has no action field; removed the duplicate frame-size constant. Message fields all have an observed producer/consumer; low-count offset, liveness and shutdown fields preserve distinct outcomes. Continue the cross-end owner/stop audit.
5. ✓ Pipe and PTY launches share one process description; standard SSH exec/PTY selection stays distinct from retention. Pipe commands use SSH channel EOF and have no daemon task; generated shell-name aliases are removed. Ordinary commands follow SSH session cleanup; disconnect does not guarantee process exit.

On `268c284`, local tests, vet, and diff checks passed; CI run
[47985866152](https://github.com/jay-waves/sshore/actions/runs/47985866152) passed package builds,
Linux Alpine OpenSSH/FUSE integration, and Windows OpenSSH integration. On `9944346`, native and Linux
amd64 command builds, vet, and CI run
[47987432143](https://github.com/jay-waves/sshore/actions/runs/47987432143) passed. After the IPC
interface narrowing, native and Linux amd64 command builds, vet, and diff checks pass. Fedora
`TestOpenSSH` passed on the earlier integrated refactor; the latest rerun timed out connecting to
Fedora. `TestTmuxSession` needs `SSHO_TEST_CGROUP`. Race testing is unavailable on this Windows setup
(`CGO_ENABLED=0`).
