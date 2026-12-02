# Platform, shell and terminal compatibility

## Platforms

| Platform | Scope |
| --- | --- |
| Linux amd64 | Core client and host |
| Windows 11 / Server 2025 or newer, amd64 | Core client and host |
| macOS on Apple Silicon | Experimental client for Linux hosts, with local managed shells |

- **Linux.** Managed shells need delegated cgroup v2 with `cgroup.kill` and
  `CLONE_INTO_CGROUP`. Local mounts need FUSE.
- **Windows.** Managed shells use ConPTY. Local mounts need WinFsp. Remote mounts
  can use local drives and [shared paths](mount.md#path-selection-and-startup)
  that the Windows SSH session can open.
- **macOS.** Use `install.sh` on Apple Silicon. Local mounts use go-fuse with the
  macFUSE kernel extension. Install macFUSE and enable the extension before mounting.

Managed remote shells require SSH TCP forwarding to loopback. The client deploys
the matching release when it needs a remote service. See the
[SSH channel map](network.md#ssh-commands) and [platform test coverage](build.md).

Build the experimental macOS client on Apple Silicon.

```sh
CGO_ENABLED=0 go run ./scripts go build -o sshore ./cmd/sshore
```

On Linux, the daemon uses a writable delegated subtree or requests a
delegated scope from the systemd user manager. File, mount and forward
operations can still run when shell delegation is unavailable. See
[platform work in progress](TODO.md#platform-gaps).

## Shells and programs

- **Linux and experimental macOS.** Bash, sh, zsh and fish start as interactive
  login shells. Use `--no-login` for interactive non-login startup or
  `--no-profile` to skip optional startup files.
- **Windows.** Managed shells use PowerShell or cmd. Use `--no-profile` to
  skip PowerShell profiles or disable cmd AutoRun.

See the [shell startup rules](../internal/shell/startup.go) for the arguments
used for each executable.

`sshore go HOST -- PROGRAM ARG...` passes arguments directly to the program.
For shell syntax such as pipes, redirection or expansion, pass a shell
explicitly. Use `go -t` when an interactive program needs a PTY.

```sh
sshore go pi -- sh -c 'make && make test'
sshore go pi -- bash -c 'diff <(sort before.txt) <(sort after.txt)'
sshore go win -- pwsh -NoProfile -Command 'Get-Process | Sort-Object CPU'
```

## Terminal compatibility

The local terminal renders the attached application's output. Support for
clicking links or writing to the clipboard depends on the terminal and its settings.

- **OSC 52 clipboard writes.** sshore forwards clipboard writes. Use `y` in `lf` to copy the
  current directory path, or `y` in `lp` to copy the selected address.
- **OSC 8 hyperlinks.** sshore passes link sequences through its client output
  path. A terminal that supports OSC 8 can display the link text as clickable.
- **Bracketed paste and xterm mouse and focus reporting.** sshore restores
  application-requested modes on reattach and on return from the command console.
- **xterm `modifyOtherKeys` and Kitty `CSI u`.** sshore recognizes encoded shortcuts
  such as `Ctrl+B` and restores tracked `modifyOtherKeys` modes.
- **Alternate screen.** sshore restores the application's screen mode. Use
  `Ctrl+B r` if a full-screen application needs to redraw.
- **OSC 9;9 on Windows.** The shell host reads working-directory reports,
  including while detached. The command console and new child shells can start
  in the reported directory. The default `pwsh` startup installs a reporting hook.

Screen contents and scrollback remain with the terminal and application. See
[mode restoration](../internal/term/input.go),
[keyboard decoding](../internal/term/keys.go) and
[Windows shell directory reporting](../internal/shell/pwsh_directory.ps1).

### Predictive typing on slow connections

In an interactive remote shell, sshore previews ASCII typing and backspace at the end of
a line when key echo takes 30 ms or more. An underline marks text awaiting confirmation.
Remote output replaces the preview, including when the shell formats a key differently.

At a plain prompt, two letters or digits must visibly echo in succession. The second must
be typed after the first echo arrives. One match suffices at a prompt marked with OSC 133 B,
OSC 633 B, or Bash Readline's bracketed-paste enable sequence. Return, Tab, bracketed paste
and display changes discard the prediction. Silent password fields and full-screen editors
use the application's output. The same applies to local shells, explicit programs, redirected
streams and `--no-escape`. See the [prediction engine](../internal/term/pred_echo.go) and
[line tracking](../internal/term/pred_line.go).

### Check whether OSC 8 links open

Run the same example in your local shell and inside an attached sshore shell.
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
