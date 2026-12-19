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

After a reverse mount becomes usable, the mount reports its actual path with an
EXTENDED request on the same channel. The [export](../mount/mount_link.cpp) accepts
one such notification. SSH stderr carries diagnostics only.
The account daemon starts the local worker and owns its control pipe.
Home exports hide the mount tree and the account management directory.

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp), and the
[export handler](../mount/mount_server.cpp).
