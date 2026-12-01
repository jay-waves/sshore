# Local approval and the command console

## Local approval

A program in an attached shell can request a copy, mount or port forward through `::`.
The request contains bounded operation metadata and optional path or port suggestions. The
client leaves the remote attachment and presents the request in a local approval screen.
The screen also handles any SSH credentials needed to start a mount or forward.

File and mount requests show `Approve this request? [y/N]` before local endpoint
selection. For a single forward, submitting a valid local port approves the mapping. The
remote port is prefilled when the request omits the local port. A batch shows each mirrored
mapping and asks for one confirmation. Answer `y` or `yes` to approve. Each started mapping has its own task ID. For a
mount, edit the suggested mountpoint or press Enter on a blank line to allocate one
automatically.

Cancel, EOF or lack of an interactive terminal rejects the request without executing it.
Grants are single-use, and there is no pending request queue. Unsolicited transfer offers,
forward-add streams and reverse connection streams remain rejected.

Approval fixes the selected local endpoints. Each routed operation revalidates the original
detached shell identity and exact release, matches the stored operation, and consumes it
before starting work. All file endpoints in a batch are selected before execution.
With `cp -r`, the screen shows the requested directory tree and asks for its local
source or destination. A single grant covers that tree. The remote endpoint opens
the approved directory as its root and allows reading for downloads or creating
directories and new files for uploads.
An approved resource uses the scoped route described in the
[mount implementation](mount.md) and [network topology](network.md).

Remote output can imitate the local screen, and processes sharing a remote account can
submit requests. A request provides no evidence of who typed it. Verify the context before
entering credentials or granting access. Private records are within the local account's
trust boundary.

## Standalone browsers

`sshore lf` opens the current directory. With a host it opens the SSH home directory.
Use Tab to switch between machines. Space toggles a mark and moves down one row. Esc clears all marks.
The header shows their count and known size. Directory contents are counted only when copying.
Press `p` inside the destination directory to paste. Press `r` to refresh or use `:mv OLD NEW`
to rename. To mount, mark one directory and press `m` inside the directory on the opposite machine. The remote directory
is the source. On Linux and macOS the local directory is the mountpoint. On Windows,
`m` suggests a new mountpoint inside the local directory; a blank answer requests an available
drive letter. Use `s` to toggle name and modification-time sorting (newest first).
Use `w` or `$` to open a shell on the active machine.

Use `sshore lp [HOST]` to browse ports. In an attached shell, plain `sshore lp` starts on
the shell host. Tab shows the attached client’s listeners. The client runs the browser locally
and sends only the approved mappings to the host. Quitting returns to the shell.
It lists TCP listeners and bound UDP ports on IPv4 wildcard and loopback addresses. Filter
with `/`. With a paired host, use Space to mark ports, Tab to switch to the destination, and
`f` to forward. A single port prompts for its target number. A batch mirrors up to 16 ports
of one protocol at the same numbers. The destination shows the direction, protocol and ports.
After approval, every mapping is attempted. Successful forwards stay active and startup errors
identify the failed mappings.
Both browsers restore the terminal before running the chosen command.
Requests sent to `::` follow the same approval flow as the corresponding CLI command.

## Command console

`Ctrl+B s` or `Ctrl+B :` opens the local `sshore>` command console from an active shell.
The frontend temporarily owns input and screen output while the console is open. Terminal
output is buffered while the console is active. Leaving restores the application screen
and input modes.

`lf` opens a directory picker. In an attached shell it starts at the reported working
directory and requests listings on the existing authenticated control channel. Confirming
a directory starts a child shell through the normal `sh` handoff. While browsing, the
frontend routes input and screen output to the picker and pauses the command editor.
Cancelling restores the command prompt. With no shell attached, `lf` browses locally
and opens a local shell.
Windows hosted shells currently lack same-host child handoff.

An explicit console command uses the existing shell or task-control rules. Resource
requests from the attached shell still require the local approval flow above. Keep
console input, remote terminal bytes and approval messages on their existing paths.
Render remote names and errors as text before adding terminal styling.

## Implementation and checks

- [Local review](../cmd/sshore/review.go), [single-use requests](../cmd/sshore/review_store.go) and
  [route authorization](../cmd/sshore/resource_route_host.go) implement consent and scope.
- [Console routing](../cmd/sshore/client_console.go), [directory requests](../cmd/sshore/console_files.go)
  and [terminal ownership](../cmd/sshore/client.go) keep commands and screen rendering local.
- [OpenSSH integration scenarios](../tests/integration/openssh_linux_test.go) cover
  declined transfers, approved resources outliving their shell, and `lf` launching a shell.
