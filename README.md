# sshore

[![CI](https://github.com/jay-waves/sshore/actions/workflows/ci.yml/badge.svg)](https://github.com/jay-waves/sshore/actions/workflows/ci.yml)
[![Linux amd64 and Windows amd64](.github/badges/platforms.svg)](#os-and-shell-support)

Start a shell on this computer or over SSH, detach, and pick up where you left
off. Copy files, forward TCP or UDP ports, and mount remote directories.

## Install the client

Download a [release package](https://github.com/jay-waves/sshore/releases), or run:

**Linux**

```sh
curl -fsSL https://raw.githubusercontent.com/jay-waves/sshore/main/install.sh | sh
```

**Windows** — PowerShell 5.1 or 7:

```powershell
irm https://raw.githubusercontent.com/jay-waves/sshore/main/install.ps1 | iex
```

The client deploys the matching server over SSH and SFTP when a remote
operation needs it.

## OS and shell support

| Shell on OS (amd64) | Shell / reattach | File copy | SFTP mount | TCP / UDP forward |
| --- | --- | --- | --- | --- |
| bash / sh / zsh / fish on Linux | ✓ | ✓ | ✓ | ✓ |
| PowerShell / cmd on Win11 or Server 2025 and newer | ✓ | ✓ | ✓ | ✓ |

Managed remote shells require SSH TCP forwarding to loopback.
See the [development notes](docs/ARCHITECTURE.md#terminal-and-mux-design-scope)
for experimental Apple Silicon support.

## Open a shell or run a program

| To… | Run | PTY |
| --- | --- | --- |
| Open a shell | `sshore sh pi` | Yes |
| Run a program in a script or pipeline | `sshore go pi -- make -j4` | No |
| Use Bash process substitution | `sshore go pi -- bash -c 'diff <(sort before.txt) <(sort after.txt)'` | No |
| Run an interactive program | `sshore go -t pi -- vim notes.txt` | Yes, with terminal stdin |

Use `-tt` to allocate a PTY even with redirected stdin, or `-T` to explicitly
disable it. See the [SSH channel map](docs/network.md#ssh-commands).

Omit `pi` to run locally. `go` passes each argument directly to the program.
Omit the program to open the launch review. `start` and `go` are aliases for
the same command.

```sh
sshore sh            # Open a local shell
sshore sh pi -J jump # Open a remote shell through a jump host
```

### Detach and reconnect

To resume a terminal later, detach before leaving or add `--pin` at launch
to survive an unexpected disconnect. Reconnect with `sshore attach ID`.

```sh
sshore detach           # From the managed terminal you want to leave
sshore list             # Find the task ID
sshore attach 7b3a91    # Resume that task

sshore sh pi --pin   # Keep the remote shell after disconnect
```

`Ctrl+B d` also detaches and keeps the task running. While a parent shell is
alive, it owns reattachment to its child.

Use `sshore pstree` to see task relationships and `sshore kill ID` to stop a
task. Stopping a terminal can discard unsaved work. `Ctrl+B s` opens the
[command console](docs/approval.md#command-console).

### Set up or check an SSH connection

```sh
sshore copy-id pi       # Install a configured public key for the remote account
sshore ping pi          # Measure SSH latency
sshore sh user@pi       # Connect as a specific user
```

Host aliases come from `ssh_config`.

## Copy files or mount a directory

```sh
sshore cp report.zip pi:/tmp/            # Upload a file
sshore cp pi:/tmp/report.zip ./          # Download a file
sshore cp -r ./project pi:/tmp/          # Upload a directory tree
sshore cp report.zip ::                  # Send a file to the attached client
sshore mount pi:/srv/project : --read-only
sshore mount winhost:E:/project :
```

`:` selects the local machine. In copy commands an empty path selects the local
working directory or the remote home. For mounts, `HOST:` selects the remote
home and `:` allocates a local mountpoint. `::` selects the attached client and
requests its approval. Add `--lf` to pick paths.

Recursive copy includes empty directories, skips overwriting existing files,
and rejects symbolic links. Use `[IPv6]:PATH` for an IPv6 host and `:C:/dir/file`
for an explicit local Windows drive path. Use `-` to stream a file.

```sh
gzip -c report.txt | sshore cp - pi:/tmp/report.txt.gz
```

Mounts use FUSE on Linux, [WinFsp](https://winfsp.dev/) on Windows, or
[macFUSE](https://macfuse.github.io/) on experimental macOS builds. Windows
hosts serve NTFS and ReFS directories. Use `sshore kill ID` to unmount.

## Forward a port

```sh
sshore forward pi:3000 :8080       # Reach the remote service on local port 8080
sshore fwd --udp pi:53 1053         # Forward DNS to local port 1053
sshore fwd :9090 ::9091             # From an attached shell, request a client-side listener
sshore fwd 100 200 3000 ::          # Request matching client ports in one batch
```

Approve requests for `::` on the client.

## Browse files and ports

Run `sshore lf pi` to browse files or `sshore lp pi` to browse ports.
To act on a selection, give the browser two endpoints. The first tells it
where to look. The second tells it where to copy, mount, or listen.

### Mount a remote directory on your computer

From your computer, run `sshore lf pi:/srv/project :`. Highlight a directory
and press `m` to mount it locally.

If you are already inside an attached shell on `pi`, run:

```sh
sshore lf : ::
```

Here `:` browses the current directory on `pi`, and `::` points back to the
client you attached from. Highlight a directory and press `m`, then approve
the request and choose a mountpoint on the client.

### Forward a port to your computer

From your computer, run `sshore lp pi: :`. From an attached shell on `pi`,
run `sshore lp : ::`. Select a listener and press `Enter` to choose the
client-side port. Requests to `::` require approval on the client.

Press `y` to copy the selected path or address and `q` to quit. See the
[browser controls](docs/approval.md#standalone-browsers) for more actions.

## Help and troubleshooting

- Run `sshore --tldr` for examples or `sshore COMMAND --help` for options.
- Each host's account daemon records shell disconnects, retention and other
  background diagnostics in `~/.sshore/daemon/local.log`.

## Project documents

[Architecture](docs/ARCHITECTURE.md) · [Security](docs/SECURITY.md) ·
[Approval and console](docs/approval.md) · [Mount implementation](docs/mount.md) ·
[Glossary](docs/glossary.md) · [Contributor rules](AGENTS.md)

## Acknowledgements

Inspired by [dtach](https://github.com/crigler/dtach),
[sshping](https://github.com/spook/sshping), [trzsz](https://github.com/trzsz/trzsz),
[sshoq](https://github.com/h4sh5/sshoq), [lf](https://github.com/gokcehan/lf),
and [lsoff](https://github.com/yutat23/lsoff).

[MIT license](LICENSE.txt) · [Third-party notices](docs/THIRD_PARTY_LICENSES.txt)
