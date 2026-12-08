# Runtime state handoff

Single working map for simplifying `internal/ipc`, `internal/tmux`, and `cmd/sshore`.
Update this file in place; it records the current design, not a protocol contract.

## State and dispatch

| State | Owner → readers / dispatch | Current simplification result or remaining coupling |
| --- | --- | --- |
| Wire | `shellproto.Message` is the one shell-control schema shared by `cmd/sshore` and tmux; mnt has SFTP messages; tun has its own config. | `ipc` now provides generic framing, streams and version checks. Business fields no longer live in the transport package. |
| Daemon | Owner lock + `daemonRecord`; `runDaemon` publishes/removes; `ensureLocalDaemonContext` locates/starts. | Host info is immutable before publication. Lock, endpoint and process have distinct jobs. |
| HTTP admission | `serveDaemon`: `pending` bounds header sockets, `active` counts admitted handlers, `stopping` closes admission. | Task registry `draining` separately rejects task creation during reviewed shutdown. Keep these gates distinct. |
| Task registry | `entries[TaskID]` → stop/open/inventory/admin/workers; registry lock owns registration and names. | One live-task source of truth. Host-mount identity updates are atomic; nested stops happen after unlock. Names are user-supplied only. |
| Shell | `daemonTasks` allocates TaskID; `shellTask` dispatches/authenticates; `tmux.Session` owns process, terminal, attach and tree state. | Session keeps the typed TaskID; removed its duplicate from `shellTask`. The opaque node key remains the route key. Keep daemon routing out of tmux. |
| Shell tree | `forest` owns parent/child edges and input/held reservations; attach reserves, commits or rolls back; detach releases. | One claim phase enum. Reservation identity is kept through attach; parent pointer and child set remain under forest lock. |
| Attachment | `Attachment` owns streams and input lease; input lease owns its forest claim. | Removed duplicate `Session.claim`; endpoint code merged into `attachment.go`. Route and approval policy stay in client. |
| Retention | Session owns pin deadline/timer, scope loss, owner claim, and parent exit; snapshots expose retained children. | Former retention file merged into `lifecycle.go`; only collapse states with transition coverage. |
| Inventory | Registry is live truth; history stores observations/routes; `resourceView` separates UID, kind, optional name. | UID selects/stops; explicit name labels. CLI merges history without making it live state. |
| Resource | `runDaemonResource` registers UID, starts worker, commits readiness, then owns stop/cleanup. | One typed stop callback handles kill or session-suspend and reports retention; removed the separate suspend callback. Record startup remains mutable until commit. |
| Peer lease | Owner `(account ID, UID)` projects into one registry task; mount/network/reverse route create leases; stop fans out. | Registry lock owns identity and lease list; last lease removes projection. No synthetic owner or latest-connection state. |
| Tunnel | Account task owns logical tunnel; Linux/Windows helper owns OS routes; SSH agent or reverse stream carries traffic. | Stop follows task → worker → OS cleanup. `tunnel.go` and `tunnel_rev.go` share the same task lifecycle. |
| Resource route | `ResourceRoute` carries authenticated shell-parent hops; `Instance` selects the shell endpoint; `Peer` identifies the resource owner projected there. | These are distinct identities. Relays trim only the consumed hop and preserve `Peer`; endpoint lease provides stop fan-out. |
| Selection | `taskQuery` reads live tasks; saved observations supplement them; ID wins over explicit alias. | Two-pass candidate building keeps history read-only. Display helpers and hosted resolution moved to their owners. |
| Client transition | Pending reply → input barrier → detach request → confirmed detach; only confirmation dispatches switch/approval. | `inputClosed` and `sent` encode separate writer and deadline facts; no safe collapse found. |
| Compatibility | IPC version range, exact release checks, SSH hello and mount compatibility flag. | Gates belong to different protocol boundaries; review each at its producer/consumer. |

## Design target

- One account registry owns each task. Cross-account identity is `(account ID, TaskID)`;
  `Name` is optional and never generated.
- Remote visibility is a projection with an authenticated stop route, not another owner.
- Shell process state stays in tmux; resource worker state stays with its registry task.
- Inventory, selection and display derive from live snapshots plus separate read-only history.
- Keep wire validation at the dispatch owner. One shell protocol is shared by cmd/tmux; mnt and tun own theirs. `ipc` provides generic framing and version checks. Avoid duplicate liveness counters and live state files.

## Ablation and evidence

1. ✓ Peer lease identity, fan-out stop and last-lease cleanup; local and Fedora checks pass.
2. ✓ Tmux claim/lifecycle simplification and merges; input lease owns tree claim; Session owns typed TaskID without a `shellTask` copy.
3. ✓ Selection projection and display-file merge; TaskID remains metadata, route key remains opaque.
4. ✓ Moved the shared shell schema to `internal/shellproto` without changing JSON fields. Continue its field/verb audit, cross-end owner/stop audit, and remaining `cmd/sshore` scan.
5. Merge files only when ownership has collapsed; keep this map concise and edit it in place.

Local `go run ./scripts go test ./...`, `go run ./scripts go vet ./...`, and `git diff --check`
pass after the shared shell protocol move, typed Session TaskID, and unified resource stop callback. Fedora `TestOpenSSH` passed on the earlier integrated refactor;
the current rerun timed out connecting to Fedora. `TestTmuxSession` needs `SSHO_TEST_CGROUP`.
Race testing is unavailable on this Windows setup (`CGO_ENABLED=0`).
