# ssho

Inspired by Plan 9, ssho brings your local and remote work into one connected
workspace. Move between machines, keep a shell around for later, mount remote
files, and route traffic over SSH without losing the flow of what you were
doing. The aim is for working across hosts to feel as direct as working locally.

## OS and shell support

| OS | Shell / Tmux | SSH Mount | Tunnel |
| --- | --- | --- | --- |
| Linux | Y | Y | Y |
| Win11 | Y | Y | Y |
| WSL for Win11 | Y | Y | Y |

Limited support: macOS, Unix (FreeBSD, OpenBSD)

Support shell: sh, bash, zsh, fish, Powhershell, cmd and niubash. See [platform compatibility](docs/compatibility.md#platforms).

## Open a shell or run a shell command

Omit `pi` (remote ssh_alias) to open a local shell.

```sh
ssho sh            # Open a local shell
ssho sh pi -J jump # Open a remote shell through a jump host
```

| To… | Run | PTY |
| --- | --- | --- |
| Open a shell | `ssho sh pi` | Yes |
| Run a shell command | `ssho sh pi -- make -j4` | No |
| Use shell syntax | `ssho sh pi -- "printf '%s\\n' one \| sort"` | No |
| Run an interactive program | `ssho sh -t pi -- exec vim notes.txt` | Yes |

`-t` requests a PTY when stdin is a terminal, `-tt` forces one even with
redirected input, and `-T` disables it. Use the shell's `exec` when the command 
should replace that shell. 

### Independent background processes

Ordinary descendants stop with the shell task. Programs that need to outlive it can
request an independent lifetime when starting a child.

- **Windows** SSHore sets `JOB_OBJECT_LIMIT_BREAKAWAY_OK`. Pass `CREATE_BREAKAWAY_FROM_JOB`
  to `CreateProcess` and give the child independent streams and console handling.
  An outer job can still restrict the child.
- **Linux** Ask the systemd user manager to start a transient service, for example
  `systemd-run --user --collect /absolute/path/to/worker`. Calling `setsid()` alone
  leaves the child in the task cgroup.

### Detach and reconnect

To resume a terminal later, detach before leaving. Reconnect with `ssho attach ID`.

```sh
ssho detach           # From the managed terminal you want to leave
ssho pslist           # Find the task ID
ssho attach 7b3a91    # Resume by unique ID prefix
ssho attach pi        # Resume the latest detached root on pi

ssho screen pi        # Start a shell that survives unexpected disconnects
```

`Ctrl+B d` also detaches. A normal shell stays protected until the next successful attach.
Use Ctrl+B p to return to the previous shell. Ctrl+B s selects a host.

Use `ssho pslist` to see tasks grouped by stack. A filled circle (`●`) marks the current shell.
Use `ssho kill ID` to stop a task. Ending a shell also ends the shells above it
in the same stack. See [managed sessions](docs/sessions.md).

### Set up or check an SSH connection

```sh
ssho keygen           # Create ~/.ssh/id_mldsa65 and its public key
ssho copy-id pi       # Install a configured public key for the remote account
ssho ping pi          # Measure SSH latency
ssho sh user@pi       # Connect as a specific user
```

Host aliases come from `ssh_config` (`~/.ssh/config` by default)
On Windows, a registered WSL distribution name opens that local distro directly.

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
directly instead of starting an SSH mount.

Compatible imports share one volume and SSH connection. Each command grants its own
directory. The virtual root lists only paths leading to active grants. Specifying no path
grants the entire remote root. Use `ssho pslist` to find the task ID and `ssho kill ID` to
revoke one grant. The last grant releases the volume.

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

On Linux and Windows, connect to the printed virtual IP using the original service port.
For a reverse tunnel, use that IP on the Linux SSH host. 

Virtual IP is automatically assigned within the 127.9.0.0 subnet.


### List ports

```sh
ssho lsof         # List local TCP listeners
ssho lsof pi:udp  # List UDP listeners on remote pi
```

## Help and troubleshooting

- Run `ssho COMMAND --help` for options and examples.
- Diagnostics and logs in `~/.ssho/logs/daemon.log`.

## Architecture

For managed shells, the Go client handles SSH configuration, host trust, authentication and dialing.
A **task** is a shell, mount or tunnel registered with an account's background service,
the **daemon**. A **worker** is a separate process that executes the task.

```text
Go client                         Managed shell on the selected host
  │
  ├─ Local ──────────────────────────────┐
  ├─ TCP ── sshd ── ssho dial --stdio ───┤
  └─ VSOCK ──────── ssho dial --vsock ───┤
                                         ▼
                               Account daemon (Go)
                                         │ Yamux over pipes
                                         ▼
                                  ssho-pty (Go)
                                   ├── PTY A
                                   └── PTY B
```

A **session** pairs a running shell or program with a pseudoterminal (PTY).
The daemon can keep a session alive after the client detaches. Compatible sessions
share a worker. Each session has separate Yamux streams for data and control.
Mount and tunnel workers carry their own file and network traffic.

## SSH algorithms

| Purpose | SSH algorithm |
| --- | --- |
| Host and user public-key signatures | `ssh-mldsa-65` |
| Key exchange | `mlkem768x25519-sha256` |
| Authenticated encryption | `chacha20-poly1305@openssh.com` |
| Password derivation | `argon2id` | 

## Project documents

- [Sessions](docs/sessions.md) covers terminal controls, task IDs and reconnects.
- [Network architecture](docs/network.md) maps each operation to its connections and owners.
- [Mounts](docs/mount.md) explains filesystem behavior and reverse exports.
- [Compatibility](docs/compatibility.md) lists platform and SSH requirements.
- [Benchmarks](docs/benchmark.md) · [Profiling](docs/profiling.md)
- [Building and testing](BUILD.md) · [Contributor rules](AGENTS.md)

## Acknowledgements

Inspired by 
* [dtach](https://github.com/crigler/dtach), 
* [mosh](https://github.com/mobile-shell/mosh),
* [sshping](https://github.com/spook/sshping), 
* [trzsz](https://github.com/trzsz/trzsz),
* [sshoq](https://github.com/h4sh5/sshoq), 
* [bnkrr/app-divert](https://github.com/bnkrr/app-divert),
* [sshuttle](https://github.com/sshuttle/sshuttle),
* [lsoff](https://github.com/yutat23/lsoff),
* and sshfs & winfsp.

[MIT License](LICENSE.txt) · [Third-party notices](packaging/THIRD_PARTY_LICENSES.txt)
