# SFTP transport

| Direction | Local SSH initiator | Remote command |
| --- | --- | --- |
| Import | `ssho-mount` | `ssho-export` |
| Reverse export | `ssho-export` | `ssho-mount` |

Each direction uses one libssh exec channel. The [initiator](../mount/mount_link.cpp)
sends a versioned greeting with flags and a length-prefixed root or source hostname.
The mount sends INIT. The export returns VERSION and handles filesystem operations.
The account daemon starts the local worker and owns its control pipe.
Home exports hide the mount tree and the account management directory.

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp), and the
[export handler](../mount/mount_server.cpp).
