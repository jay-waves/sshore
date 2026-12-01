# TODO

Parse selected SSH connection options directly in the CLI for SSH-capable commands.
Before implementation, review the SSH options and features and explicitly decide which
to support and which to reject. Pay particular attention to options that change PTY
allocation, session lifetime, or routing, and to conflicts with sshore options.

Directory synchronization (`pull` / `push`) remains a proposal. Revisit deletion
opt-in, conflict handling and optional watching before implementing it.

Add an optional foreground editor shortcut for launch review and other multiline
editors. Use the invoking shell's `EDITOR`, return to preview after editing, and
keep `e` for inline readline editing.

Run explicit `bash -c` in the command console on the host and in the directory
shown by the prompt.

## Platform gaps

- Diagnose intermittent WSL 1 downloads on the Windows Server 2025 runner. The CLI
  reported success, then `cmp` saw no destination. The fixture captures directory entries
  on failure. Native Windows 11 with WSL 1 passed 120 raw and 120 compressed SFTP downloads.
- Add a macFUSE FSKit backend that preserves `CGO_ENABLED=0`.
- Support handle-based canonical paths for Windows directory mounts.
- Allow a Windows hosted shell to act as the intermediate hop in a nested shell route.
