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

Keep the distinction between experimental `mnt --live-on` and `sshore sh`
disconnect protection visible in task feedback. A shell survives for
reattachment. A live-on mount preserves its client entry and opens a new
file session after disconnect or `sshore kill`.

Give users a way to verify a pending local approval from a trusted local action.
A remote program can draw a fake approval prompt without requesting approval, so
the remote input lock never starts. Treat suspicious prompts as remote output and
check from a separate local terminal before proceeding.

## Platform gaps

- Validate macOS hosted shell lifecycle, SSH deployment and mounts on Apple Silicon.
- Add client and host builds for Intel macOS.
- Support handle-based canonical paths for Windows directory mounts.
- Allow a Windows hosted shell to act as the intermediate hop in a nested shell route.

## Out of scope

- Evaluating or implementing a macFUSE FSKit backend for macOS mounts.
- Split panes and tiled terminal layouts.
- Backward compatibility guarantees before v1.0.
