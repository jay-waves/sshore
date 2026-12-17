# SFTP transport

Native mounts use the standard SSH SFTP subsystem. Reverse mounts check the ssho service
protocol, then carry ordinary SFTP packets over the authenticated stream. The native client
uses libssh's request matching and a single session owner. The reverse export uses a bounded
`os.Root` and rejects parent traversal and mount-management paths.

See [native mount behavior](mount.md), the [client](../mount/mount_sftp.cpp), and the
[export handler](../internal/mnt/export.go).
