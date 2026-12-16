# Native read-only mount worker

Configure the native CMake preset with `-DSSHO_MOUNT=ON` and build target `ssho-mount`.
Linux requires fuse3 development files and fusermount3. Windows uses ssho-native and WinFsp.
CMake enables the single-window read cache when it finds Snappy::snappy.

Run the worker directly. The public mount command still uses Go.

```
ssho-mount --ssh-host host --ssh-port 22 --user alice --known-hosts known_hosts \
  --auth publickey --identity-file id_ecdsa --secret-stdin \
  --remote-root /srv/files --mount-point /mnt/files
```

Supply one passphrase line on stdin, empty for an unencrypted key. On Windows use a drive
letter like X: and keep stdin open until unmount. On Linux use fusermount3 -u /mnt/files.

The worker shares SSH setup with tunnel and opens the standard SFTP subsystem directly.
It requires a trusted remote tree. The root is a path prefix, not a security boundary.
Only regular files and directories are supported. Use stable data for cache testing.
