# Platform, shell and terminal compatibility

## Platforms

| Platform | Scope |
| --- | --- |
| Linux amd64 | Core client and host |
| Windows 11 24H2 / Server 2025 or newer, amd64 | Core client and host |
| macOS on Apple Silicon | Experimental client and host |

- **Linux.** Managed shells need delegated cgroup v2 with `cgroup.kill` and
  `CLONE_INTO_CGROUP`. Local mounts need FUSE.
- **Windows.** Managed shells use native ConPTY and require build 26100 or newer for
  [ReleasePseudoConsole](https://learn.microsoft.com/en-us/windows/console/releasepseudoconsole).
  The MSI includes signed WinFsp and WinDivert drivers. When the driver for the registered
  WinFsp side-by-side installation is running, the mount worker loads that installation's
  DLL. Otherwise it loads the bundled DLL. Both paths require WinFsp 2.2.
  Remote mounts can use local drives and [shared paths](mount.md#path-selection-and-startup)
  that the Windows SSH session can open.
- **macOS.** Place the Apple Silicon binary on `PATH`. Enable Remote Login for the account
  that will host ssho. Mounting a filesystem **on** a Mac requires the macFUSE
  kernel extension. Serving a directory to another machine uses mount RPC over SSH.

Managed remote shells require SSH TCP forwarding to loopback. Install `ssho`
on each remote host and expose it on the SSH account's `PATH`. See the
[SSH channel map](network.md#shell-channels) and [build and test instructions](../BUILD.md).

Build the experimental macOS client and host binary on Apple Silicon.

```sh
cmake --preset ssho
cmake --build --preset ssho
```

On Linux, the daemon uses a writable delegated subtree or requests a
delegated scope from the systemd user manager. Mount and network
operations can still run when shell delegation is unavailable. See
[platform work in progress](TODO.md#platform-gaps).

## SSH compatibility

The Go client checks host trust and file permissions. Background reconnects need an
already trusted host key on every hop. All peers must support the
[required SSH suite](../README.md#ssh-algorithms).
Use `-v` to inspect key selection and negotiated algorithms.

Run `ssho keygen` to create `~/.ssh/id_mldsa65` and its `.pub` file. Without a
passphrase, the private key is unencrypted PKCS#8 PEM. With a passphrase, ssho wraps PKCS#8
in its own `SSHO ENCRYPTED PRIVATE KEY` PEM format. Version 1 uses Argon2id (64 MiB, 3 passes,
4 lanes) and ChaCha20-Poly1305 with a fresh salt and nonce. It cannot read the previous
age-encrypted files. Keep the old binary until you have migrated any such keys.

Install the new public key on the server and verify its ML-DSA-65 host fingerprint before
switching. Existing Ed25519, RSA and ECDSA keys cannot be used. Password login still requires
the same host key and transport.

The Go SSH client checks whether the server accepts a public key before signing, even
when you specify a single unencrypted identity. For
[encrypted identities](../tests/integration/ssh_trust_policy_test.go),
keep the matching `.pub` file beside the private key so the client waits for acceptance
before prompting for a passphrase.
The [configuration parser](../internal/ssh/config.go) rejects executable hooks, agent
forwarding and explicit agent or PKCS#11 providers. Set `IdentityAgent` and `PKCS11Provider`
to `none` to disable them. See the [trust policy tests](../tests/integration/ssh_trust_policy_test.go).

For `copy-id`, the SSH server banner selects the installer. Windows OpenSSH uses PowerShell
and the account's `.ssh/authorized_keys`. For the shared administrators file under
`%ProgramData%/ssh`, use `--windows-admins`. Custom key locations require manual installation.

## Shells and programs

- **Linux and experimental macOS.** Bash, sh, zsh and fish start as interactive
  login shells. Use `--no-login` for interactive non-login startup or
  `--no-profile` to skip optional startup files.
- **Windows.** Managed shells use PowerShell or cmd. Use `--no-profile` to
  skip PowerShell profiles or disable cmd AutoRun.

See the [POSIX](../cmd/ssho-pty/shell_unix.go) and [Windows](../cmd/ssho-pty/shell_windows.go) shell launchers.

Inside a managed Linux SSH shell with the injected PATH, `sudo ssho lsof` uses the
installed executable to list TCP listeners and their processes. Use `lsof :udp` to
list UDP listeners.
The system `sudo` handles authentication and permissions.

`ssho sh HOST -- COMMAND...` runs the command through the destination's shell,
like SSH. A bare shell defaults to a PTY and a command defaults to streams.
With or without a command, `-t` requests a PTY when stdin is a terminal, `-tt` forces one with
redirected input, and `-T` disables it. A bare shell without a PTY reads commands
from stdin. Use the shell's `exec` when the command
should replace that shell.

```sh
ssho sh pi -- exec make -j4
ssho sh pi -- "bash -c 'diff <(sort before.txt) <(sort after.txt)'"
ssho sh win -- Get-Process '|' Sort-Object CPU
```

## Terminal compatibility

The local terminal renders the attached application's output. Support for
clicking links or writing to the clipboard depends on the terminal and its settings.

- **OSC 52 clipboard writes.** ssho forwards clipboard writes from the attached application.
- **OSC 8 hyperlinks.** ssho passes link sequences through its client output
  path. A terminal that supports OSC 8 can display the link text as clickable.
- **Bracketed paste and xterm mouse and focus reporting.** ssho restores
  application-requested modes on reattach and on return from the command console.
- **xterm `modifyOtherKeys` and Kitty `CSI u`.** ssho recognizes encoded shortcuts
  such as `Ctrl+B` and restores tracked `modifyOtherKeys` modes.
- **Alternate screen.** ssho restores the application's screen mode. Use
  `Ctrl+B r` if a full-screen application needs to redraw.
- **OSC 9;9 on Windows.** The shell host reads working-directory reports,
  including while detached. The command console and new child shells can start
  in the reported directory. The default `pwsh` startup installs a reporting hook.
  In that shell, `ssho mount` and `ssho mnt` enter the imported directory after success.
  An existing `ssho` function takes precedence. Use `ssho.exe` to bypass the wrapper.

Screen contents and scrollback remain with the terminal and application. See
[mode restoration](../internal/term/input.go),
[keyboard decoding](../internal/term/keys.go) and
[Windows shell directory reporting](../cmd/ssho-pty/pwsh_integration.ps1).

### Predictive typing on slow connections

For [predictive typing](sessions.md#predictive-typing), the client recognizes OSC 133 B,
OSC 633 B and Bash Readline’s bracketed-paste enable sequence as prompt markers. Local shells,
explicit programs, redirected streams and `--no-escape` use the application’s output directly.
See the [prediction engine](../internal/term/pred_echo.go) and [line tracking](../internal/term/pred_line.go).

### Check whether OSC 8 links open

Run the same example in your local shell and inside an attached ssho shell.
Try opening the displayed text `example link` with your terminal's link gesture.
Comparing the results helps locate whether the difference is in the local
terminal, the application, or an intermediate terminal layer.

**POSIX shell**

```sh
printf '\033]8;;https://example.com\033\\example link\033]8;;\033\\\n'
```

**PowerShell**

```powershell
$esc = [char]27
[Console]::WriteLine("${esc}]8;;https://example.com${esc}\example link${esc}]8;;${esc}\")
```

The [client output test](../internal/term/input_test.go) verifies that OSC 8
survives the Windows output filter, even when the sequence arrives in chunks.
