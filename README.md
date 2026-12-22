# ssho

Inspired by Plan 9, ssho brings your local and remote work into one connected
workspace. Move between machines, keep a shell around for later, mount remote
files, and route traffic over SSH without losing the flow of what you were
doing. The aim is for working across hosts to feel as direct as working locally.

## OS and shell support

| OS | Shell / tmux | SFTP mount | Tunnel |
| --- | --- | --- | --- |
| Linux | Y | Y | Y |
| Win11 | Y | Y | Y |
| WSL for Win11 | Y | Y | Y |
| macOS (exp) | Y | Y | |
| FreeBSD (exp) | Y | | |

Support shell: sh, bash, zsh, fish, Powhershell, cmd and niubash. See [platform compatibility](docs/compatibility.md#platforms).

## Open a shell or run a shell command

| To… | Run | PTY |
| --- | --- | --- |
| Open a shell | `ssho sh pi` | Yes |
| Run a shell command | `ssho sh pi -- make -j4` | No |
| Use shell syntax | `ssho sh pi -- "printf '%s\\n' one \| sort"` | No |
| Run an interactive program | `ssho sh -t pi -- exec vim notes.txt` | Yes |
| Run a local command outside the current task | `ssho sh --breakaway -- webpty` | No |

`-t` requests a PTY when stdin is a terminal, `-tt` forces one even with
redirected input, and `-T` disables it. Commands run through the destination's
shell as with SSH. Use the shell's `exec` when the command should replace that
shell. See the [SSH channel map](docs/network.md#ssh-commands).

Omit `pi` to open a local shell.

```sh
ssho sh            # Open a local shell
ssho sh pi -J jump # Open a remote shell through a jump host
ssho go pi -- exec make -j4 # Use go as an alias for shell
```

### Detach and reconnect

To resume a terminal later, detach before leaving. Reconnect with `ssho attach ID`.

```sh
ssho detach           # From the managed terminal you want to leave
ssho pslist           # Find the task ID
ssho attach 7b3a91    # Resume by unique ID prefix
ssho attach pi        # Resume the latest detached root on pi

ssho detach --persist  # Protect the current shell while staying attached
```

`Ctrl+B d` also detaches and keeps the task running. While a parent shell is
alive, it owns reattachment to its child.

Use `ssho pslist` to see tasks and `ssho kill ID` to stop one. Stopping a
terminal can discard unsaved work. `Ctrl+B s` opens the
[command console](docs/sessions.md#command-console).

### Set up or check an SSH connection

```sh
ssho copy-id pi       # Install a configured public key for the remote account
ssho ping pi          # Measure SSH latency
ssho sh user@pi       # Connect as a specific user
```

Host aliases come from `ssh_config` (`~/.ssh/config` by default)
On Windows, a registered WSL distribution name opens that local distribution
directly and takes precedence over an SSH alias with the same name.
Managed WSL shells require [WSL 2 VSOCK](docs/wsl-transport.md), `wslinfo --vm-id`
and the Linux package in the distribution.

## Plan 9

### Mount a remote directory

```sh
ssho mount pi                 # Mirror remote /
ssho mount pi:/srv/app        # Mount only /srv/app
ssho mount pi:~               # Mount only the remote account's home
ssho mount local pi           # Export the client home to pi
ssho mount local:/srv/app pi  # Export only the local /srv/app directory
```

Unix mirrors paths under `~/n/<hostname>`. Windows assigns a free drive letter.
A Windows host's drives appear as `c/`, `d/`, and so on when mounting its root.
On Windows, `ssho mount <WSL-distro>[:/path]` prints the WSL UNC directory
directly instead of starting an SFTP mount.

Use `ssho pslist` to see running tasks.

### Open a network tunnel (Network Mirror)

```sh
ssho tunnel pi                # Import TCP services on pi's 127.0.0.1
ssho tunnel pi:192.168.1.10   # Import a different IPv4 address via pi
ssho tunnel pi:192.168.1.10:udp  # Add UDP on the same virtual IP
ssho tunnel pi:192.168.1.53:dns  # TCP and UDP on all ports
ssho tunnel pi:192.168.1.20:quic # Low-latency UDP on all ports
ssho tunnel local pi          # Access client TCP services from pi
ssho tunnel local:192.168.1.10:udp pi  # Access UDP on the client's LAN from pi
```

On Windows, run WSL imports from an elevated terminal with the Linux package installed
in the distribution. The tunnel prints its virtual IP and stays in the foreground until Ctrl+C.
For example, `ssho tunnel Fedora7104:127.0.0.2:udp` reaches UDP services inside Fedora7104.
WSL tunnels require [WSL 2 VSOCK](docs/wsl-transport.md) and `wslinfo --vm-id`.

On Linux and Windows, connect to the printed virtual IP using the original service port.
For a reverse tunnel, use that IP on the Linux SSH host. 

Virtual IP is automatically assigned within the 127.9.0.0 subnet.


### List ports

```sh
ssho lsof         # List local TCP listeners
ssho lsof pi:udp  # List UDP listeners on remote pi
```

## Help and troubleshooting

- Run `ssho --tldr` for examples or `ssho COMMAND --help` for options.
- Each host's account daemon records shell disconnects, retention and other
  background diagnostics in `~/.ssho/logs/daemon.log`.

## Architecture

```text
  ssho (Go SSH client)
    |
    +-- TCP -------> sshd ------> ssho dial --stdio --+
    |                                                 |
    +-- WSL -------> VSOCK -----> ssho dial --vsock --+--> first request
    |                 SSH exec and direct-tcpip       |    shell  exec   mount
    |                 share one connection            |    ports  resolve  reset
    |                                                 |
    +-- local -----------------------------------+    | managed tasks
                                                v    v
                                         account daemon (Go)
                                                |
                                      SSH over inherited pipes
                                                |
                                         ssho-pty (C++)
                                          |          |
                                       channel    channel
                                          |          |
                                         PTY A      PTY B
```

The client owns SSH configuration, trust, authentication, ping and copy-id. On Windows,
a native relay launches the guest and carries SSH bytes over VSOCK. The guest accepts
the same fixed exec command as sshd and restricts forwarding to IPv4 loopback.

[Dial](cmd/sshore/server_stdio.go) checks the protocol and dispatches one request per
exec channel. The account daemon owns retained tasks across disconnects. Local sessions
with the same worker, keys and environment share one [PTY worker](internal/pty/managed.go).
Resize, signals and EOF apply to one channel. The last session releases the worker.
Mount and tunnel workers keep their own data paths. See [network topology](docs/network.md).

## Project documents

[Compatibility](docs/compatibility.md) · [Sessions](docs/sessions.md) ·
[Mount implementation](docs/mount.md) ·
[Glossary](docs/glossary.md) · [Contributor rules](AGENTS.md)

## Acknowledgements

Inspired by [dtach](https://github.com/crigler/dtach), [mosh](https://github.com/mobile-shell/mosh),
[sshping](https://github.com/spook/sshping), [trzsz](https://github.com/trzsz/trzsz),
[sshoq](https://github.com/h4sh5/sshoq), [lf](https://github.com/gokcehan/lf),
and [lsoff](https://github.com/yutat23/lsoff). Thanks to
[SagerNet/sing-tun](https://github.com/SagerNet/sing-tun) for TUN implementation references and
[bnkrr/app-divert](https://github.com/bnkrr/app-divert) for WinDivert packet interception
references. [sshuttle](https://github.com/sshuttle/sshuttle) inspired the transparent SSH
networking design.

[GNU GPL v3.0 only](LICENSE.txt) · [Third-party notices](docs/THIRD_PARTY_LICENSES.txt)
