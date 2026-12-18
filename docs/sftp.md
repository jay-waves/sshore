# SFTP transport

Native mounts use the standard SSH SFTP subsystem. Reverse mounts check the ssho service
protocol, then carry ordinary SFTP packets over the authenticated stream. The native client
uses libssh's request matching and a single session owner. The reverse export runs in
`ssho-export`. The daemon relays the authenticated stream and retains task ownership.
Home exports hide the mount tree and the account management directory.

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp), and the
[export handler](../mount/mount_server.cpp).
