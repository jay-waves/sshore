# Daemon transport handoff

## Current design

- The account daemon owns one task registry and publishes two loopback endpoints: ARPC for
  control, smux for data. No daemon HTTP listener, routes, JSON HTTP client, upgrade, or
  hijack path remains.
- ARPC methods own inventory, task/resource stop, mount lookup/preparation, hosted shell
  creation, and reviewed daemon shutdown. `Peer.Inventory` combines the remote daemon snapshot
  with local resources for that host in one control request; the CLI presents and approves it.
  Each request carries the daemon token and release; the server checks both before dispatch.
- Each data connection owns one smux session and one stream. Its bounded handshake selects
  launch, lease, breakaway, shell task, or native shell, then gives the stream to that
  operation. Shell and SFTP bytes do not pass through ARPC.
- Shell setup, owner lease, task and terminal use channels on the existing shell SSH connection.
  Mount and tunnel keep their existing data paths.
- The local daemon lazily opens one authenticated SSH connection and one ARPC client per
  peer route for remote stop and administration. The CLI supplies SSH prompts and confirms
  shutdown or reset. The daemon releases unused links after 30 seconds and opens a fresh
  link on the next call after disconnect. It never replays a mutation.
- Tunnel multiplexing stays scoped to its own tunnel connection. The daemon data listener
  does not share a bulk stream between unrelated operations.

## Remaining work

1. Remote `--reset` sends the approved snapshot to a one-shot state-clear command; that command
   preserves startup/owner lock ordering. Keep it one-shot unless a daemon-owned transaction can
   preserve that ordering on Windows too. Avoid adding a second task router.
2. Exercise the new control/data split on Windows and Fedora, including remote attach, mount,
   tunnel stop, shutdown, and ARPC latency during bulk transfer. Check daemon restart behavior
   for locator files written by the former HTTP architecture.
