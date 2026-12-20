# SFTP transport

| Direction | Local SSH initiator | Remote command |
| --- | --- | --- |
| Import | `ssho-mount` | `ssho-export` |
| Reverse export | `ssho-export` | `ssho-mount` |

Both directions use one libssh exec channel. The mount always sends SFTP INIT first.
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

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp), and the
[export handler](../mount/mount_server.cpp).
