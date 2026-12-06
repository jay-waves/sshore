# ssho

[![CI](https://github.com/jay-waves/sshore/actions/workflows/ci.yml/badge.svg)](https://github.com/jay-waves/sshore/actions/workflows/ci.yml)
[![Linux amd64 and Windows amd64](.github/badges/platforms.svg)](#os-and-shell-support)

Experimental `plan9` branch of sshore. This build is named `ssho` and keeps
its local and remote state separate so it can run beside `sshore`.

## Build

```sh
go run ./scripts go build -o dist/ssho ./cmd/sshore
```

On Windows, use `-o dist/ssho.exe`. The client deploys its matching server under
`~/.ssho/clients` on SSH hosts. Local state defaults to the `ssho` user config
directory; `SSHO_STATE_DIR` overrides it.

## OS and shell support

| OS | Shell / tmux | SCP | SFTP mount | TCP / UDP forward |
| --- | --- | --- | --- | --- |
| Linux | Y | Y | Y | Y |
| Win11 | Y | Y | Y | Y |
| MacOS (exp) | Y | Y | Y | Y |
| FreeBSD (exp) | Y | | | |

Support shell: sh, bash, zsh, fish, Powhershell, cmd and niubash. See [platform compatibility](docs/compatibility.md#platforms).

## Open a shell or run a shell command

| To… | Run | PTY |
| --- | --- | --- |
| Open a shell | `ssho sh pi` | Yes |
| Run a shell command | `ssho sh pi -- make -j4` | No |
| Use shell syntax | `ssho sh pi -- "printf '%s\\n' one | sort"` | No |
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
ssho sh pi -- exec make -j4
```

### Detach and reconnect

To resume a terminal later, detach before leaving or add `--live-on` at launch
to survive an unexpected disconnect. Reconnect with `ssho attach ID`.

```sh
ssho detach           # From the managed terminal you want to leave
ssho list             # Find the task ID
ssho attach 7b3a91    # Resume that task

ssho sh pi --live-on   # Keep the remote shell after disconnect
```

`Ctrl+B d` also detaches and keeps the task running. While a parent shell is
alive, it owns reattachment to its child.

Use `ssho list` to see tasks and `ssho kill ID` to stop one. Stopping a
terminal can discard unsaved work. `Ctrl+B s` opens the
[command console](docs/sessions.md#command-console).

### Set up or check an SSH connection

```sh
ssho copy-id pi       # Install a configured public key for the remote account
ssho ping pi          # Measure SSH latency
ssho sh user@pi       # Connect as a specific user
```

Host aliases come from `ssh_config` (`~/.ssh/config` by default)

## Import a remote home or network

```sh
ssho import pi                  # Import the remote home
ssho import pi://               # Assign an address; later shells get PI_IP
```

The home is available at `~/.ssho/n/pi/home`. Network imports support Linux
and Windows and share a TUN adapter on `172.30.0.0/24` by default. The daemon needs
network administration permission to set up the adapter. Use `ssho kill ID` to stop
an import. See [network imports](docs/network.md) for subnet configuration.
From an attached remote shell, `ssho import ::` requests approval to import
that shell's current directory to the client.

## List ports

```sh
ssho lp           # List local TCP port listeners
ssho lp --udp pi  # List UDP listeners on remote pi
```

## Help and troubleshooting

- Run `ssho --tldr` for examples or `ssho COMMAND --help` for options.
- Each host's account daemon records shell disconnects, retention and other
  background diagnostics in `~/.ssho/logs/daemon.log`.

## Project documents

[Compatibility](docs/compatibility.md) · [Sessions](docs/sessions.md) ·
[Local approval](docs/approval.md) · [Mount implementation](docs/mount.md) ·
[Glossary](docs/glossary.md) · [Contributor rules](AGENTS.md)

## Acknowledgements

Inspired by [dtach](https://github.com/crigler/dtach), [mosh](https://github.com/mobile-shell/mosh),
[sshping](https://github.com/spook/sshping), [trzsz](https://github.com/trzsz/trzsz),
[sshoq](https://github.com/h4sh5/sshoq), [lf](https://github.com/gokcehan/lf),
and [lsoff](https://github.com/yutat23/lsoff). Thanks to
[SagerNet/sing-tun](https://github.com/SagerNet/sing-tun) and
[wzshiming/wintun](https://github.com/wzshiming/wintun) for TUN device and Wintun packet-ring
implementation references.

[MIT license](LICENSE.txt) · [Third-party notices](docs/THIRD_PARTY_LICENSES.txt)
