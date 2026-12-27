# SFTP transport

See [Mount RPC](mount-rpc.md) for the operation mapping and experimental Capy client.

| Direction | Local SSH initiator | Remote command |
| --- | --- | --- |
| Import | `ssho-mount` | `ssho-export` |
| Managed reverse export | `ssho-export` | `ssho dial --stdio` with `mount` |

Both directions use one libssh exec channel. For a managed reverse export, the exporter
first forwards one length-prefixed task record. The [remote service](../cmd/ssho/mnt_peer.go)
leases that identity from its account daemon and passes stdin and stdout directly to
`ssho-mount`. An unmanaged export starts `ssho-mount` directly without a task record.
The mount starts the SFTP exchange with INIT. Each reverse mount stdio read or packet write
has a 30-second deadline, including during negotiation. Idle mounts have no pending read.
Closing the control pipe interrupts pending I/O. A failed transfer ends the stream with an
error, so the worker cannot replay a create or write whose result is unknown.

The [mount extension](../mount/mount_protocol.hpp) carries the access mode and UTF-8
root for imports. On a reverse mount it requests the directory already open on the exporter.
VERSION returns the effective permissions, statistics flag and source hostname. An import
also receives the platform, home and resolved root for conflict checks and reconnects.

Both directions offer `snappy@jay-waves.github.io` version 1 in INIT. Only after VERSION
confirms it may DATA and WRITE set bit 31 of the data string length. The lower 31 bits
count the wire bytes, including a big-endian 32-bit decoded length followed by a standard
Snappy stream with checksummed blocks of up to 64 KiB. Offsets and limits count decoded
bytes. The EOF marker remains outside the string. Other packets keep their v3 layout.
The [codec](../mount/snappy_frame.cpp) skips payloads below 1 KiB and sends plain data
when framing would erase the savings. Decoding is bounded by the 256 KiB transfer block
and the size of the pending read.

After a reverse mount becomes usable, the mount reports its actual path with an
EXTENDED request on the same channel. The [export](../mount/mount_link.cpp) accepts
one such notification. SSH stderr carries diagnostics only.
The account daemon starts the local worker and owns its control pipe.
Home exports hide the mount tree and the account management directory.

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp),
[batched transfers](../mount/mount_transfer.cpp), [export handler](../mount/mount_server.cpp),
and [packet encoding](../mount/export_packet.hpp).
