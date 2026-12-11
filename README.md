# ssho

Open local or remote shells, resume detached sessions, mount remote directories,
and route network traffic through SSH. Install `ssho` on the client and each SSH
host; remote commands use the host's installed binary.

Local ssho data lives under `~/.ssho`: state in `state/`, logs in `logs/`, and
imports in `n/` and `net/`. `SSHO_HOME` overrides this root. `SSHO_ID` identifies
the current managed shell. On Windows the default root is `%USERPROFILE%\.ssho`.

## OS and shell support

| OS | Shell / tmux | SFTP mount | Tunnel |
| --- | --- | --- | --- |
| Linux | Y | Y | Y |
| Win11 | Y | Y | Y |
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

To resume a terminal later, detach before leaving or add `--live-on` at launch
to survive an unexpected disconnect. Reconnect with `ssho attach ID`.

```sh
ssho detach           # From the managed terminal you want to leave
ssho pslist           # Find the task ID
ssho attach 7b3a91    # Resume that task

ssho sh pi --live-on   # Keep the remote shell after disconnect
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
directly; it takes precedence over an SSH alias with the same name.

## Mount a remote directory or open a network tunnel

```sh
ssho mount pi                 # Mirror remote /
ssho mount pi:/srv/app        # Mount only /srv/app
ssho mount pi:~               # Mount only the remote account's home
ssho mnt ::                   # From a remote shell, request client-home export
ssho tunnel pi                # Route TCP traffic to the SSH peer
ssho tunnel pi:udp            # Route UDP traffic to the SSH peer
```

Unix mirrors paths under `~/n/<hostname>`. Windows assigns a free drive letter.
A Windows host's drives appear as `c/`, `d/`, and so on when mounting its root.
On Windows, `ssho mount <WSL-distro>[:/path]` prints the WSL UNC directory
directly instead of starting an SFTP mount. Pass that UNC path to `ssho sh` to
open a WSL shell in the directory.
`mnt ::` asks for approval and exports the client home to `~/n/<client-hostname>`.
`tunnel` supports
Linux and Windows. TCP is the default; `:udp` selects UDP. See [tunnels](docs/network.md).

Use `ssho pslist` to see running tasks.

## List ports

```sh
ssho lsof         # List local TCP listeners
ssho lsof pi:udp  # List UDP listeners on remote pi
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
[SagerNet/sing-tun](https://github.com/SagerNet/sing-tun) for TUN implementation references and
[bnkrr/app-divert](https://github.com/bnkrr/app-divert) for WinDivert packet interception
references. [sshuttle](https://github.com/sshuttle/sshuttle) inspired the transparent SSH
networking design.

[MIT license](LICENSE.txt) · [Third-party notices](docs/THIRD_PARTY_LICENSES.txt)
