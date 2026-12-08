# Daemon transport handoff

## Current design

- The account daemon owns one task registry and publishes two loopback endpoints: ARPC for
  control and one TCP connection per data request. No daemon HTTP listener, routes, JSON HTTP client, upgrade, or
  hijack path remains.
- ARPC methods own inventory, task/resource stop, mount lookup/preparation, hosted shell
  creation, and reviewed daemon shutdown. The CLI combines the remote daemon snapshot with
  local resources for that host before asking for approval.
  Each request carries the daemon token and release; the server checks both before dispatch.
- The top-level remote service and shell setup check release compatibility before feature
  dispatch. The SFTP handshake carries only mount options and approval data; it does not repeat
  release negotiation.
- Each data connection starts with a bounded handshake that selects
  launch, lease, breakaway, shell task, or native shell, then gives the stream to that
  operation. Shell and SFTP bytes do not pass through ARPC.
- Shell setup, owner lease, task and terminal use channels on the existing shell SSH connection.
  Mount and tunnel keep their existing data paths.
- A remote kill command opens one authenticated SSH connection and uses it for discovery,
  review and execution. The CLI closes it when the command ends. List reads local inventory
  and previously observed remote shells.
- Tunnel multiplexing stays scoped to its own tunnel connection. The daemon data listener
  does not share a bulk stream between unrelated operations.

## Remaining work

- Remote `--reset` stays a one-shot state-clear command to preserve startup/owner lock ordering;
  do not add another task router.
- The Linux OpenSSH integration starts a daemon from an HTTP-era locator and checks that it
  publishes a new ID and both current endpoints. Control and data use separate listeners and
  connections, so bulk bytes do not share ARPC framing or connection-level flow control. Fedora
  host runtime remains unverified; the local Fedora SSH target was unreachable.
