# ssho-next

Build the optional target with `cmake --build --preset ssho --target ssho-next`.
Run `ssho-next` to attach or start a screen in an empty workspace. Use `ssho-next shell`
for a temporary shell. Both start the daemon on demand. The daemon owns
the session stacks. Each stack has at most one foreground client.
Use a separate `SSHO_HOME` to isolate a daemon. Local shell commands pass their own working
directory and environment. Keyboard-created windows use the frontend launch context.

Use `ssho-next --help` or `ssho-next help COMMAND` for syntax and aliases.
`shell HOST` and `screen HOST` start new remote shells. `ssh HOST` attaches to a workspace.
Remote terminal output uses Snappy automatically. SSH transport compression and command-line
algorithm overrides are disabled. Use matching client and daemon builds.

For a one-shot command, put the program and its arguments after `--`. For example,
`ssho-next sh work:/srv/project -- git status` runs in the remote directory.
`ssho-next sh :./project -- git status` runs locally. Arguments after the program
are quoted by the target shell adapter. A single argument can contain shell syntax.
Use matching builds on both ends for the `ssho-next exec` service.

A command normally runs without a PTY and keeps stdin, stdout, stderr and exit status
separate. `-T` disables the PTY, `-t` requests one for terminal input, and `-tt`
forces one even with redirected streams. A PTY combines output streams. Input EOF
does not close a PTY. `screen` always requires a PTY. Use `--no-escape` to send
the prefix through literally. A local `shell --breakaway -- PROGRAM` runs the
program directly outside the calling task and keeps it running if the caller exits.

Shells appear as `shell/xxxxxxxx`. Both this form and the bare eight hexadecimal digits
work with `attach` and `kill`. Internally a task reference pairs the account machine ID with
the random task number. The low four bits of the number identify the task kind.

| Action | Command or keys |
| --- | --- |
| New window | Ctrl+B n or Ctrl+B c |
| Visit another host or registered WSL distribution | Ctrl+B s |
| Open a local shell from a remote shell | Ctrl+B l |
| Go back, or select the latest available shell at the bottom of the stack | Ctrl+B p or Ctrl+B a |
| Detach | Ctrl+B d |
| Start a shell from the idle screen | Enter |
| Leave the idle screen | Ctrl+C |
| Keep a shell across client exit | `ssho-next screen` |
| List shells, foreground programs and total count | `ssho-next pslist` |
| Resume a shell | `ssho-next attach ID` |
| Stop a shell | `ssho-next kill ID` |
| Shut down the daemon | `ssho-next kill --all` |

Inside a shell, `ssho-next shell` pushes a temporary shell onto the same stack.
`ssho-next screen` starts a persistent stack with a return link to the exact caller.
Ending an entry ends everything above it in the same stack. A missing or busy return target
leaves the frontend idle. The daemon never searches past a broken link.

For example, A → screen B → C → screen D creates [A], [B, C] and [D].
Killing B ends C too. D keeps running, and exiting D does not jump back to A.
Disconnecting instead leaves [B, C] and [D] available while the daemon runs.

`ssho-next attach ID` takes the top of an available stack. Going back within the current
stack suspends the entries above the selected shell separately. Detach splits off the
foreground shell for independent reattachment. A detached ordinary shell loses the
protection of its previous screen. The old `pstree` command aliases the flat list.
Run
`ssho-next detach --ttl 1h` inside a temporary shell to keep it for an hour or until reattachment.
The daemon prints a file-based attach command that starts a screen in an empty workspace.
Detaching at the bottom of a file-based connection
closes the client. Local shell commands return to the idle screen.
Keep the endpoint file private. It contains the workspace credential.

Use `ssho-next ssh HOST [shell/ID|ENDPOINT] [SSH options]`. With no endpoint path the
remote account starts its daemon on demand. Managed SSH needs `ssho-next` and `ssho-pty`
installed together, the former on PATH, and loopback TCP forwarding. A normal `shell HOST`
can fall back to a plain SSH PTY if the endpoint command exits 127 without output.
A plain PTY has no managed navigation or retention.

The client handles host trust, encrypted keys, passwords and keyboard-interactive prompts.
Batch mode disables prompting. Registered WSL names use the existing private VSOCK bootstrap
and one-time SSH keys instead of TCP and user keys. Install matching Linux binaries there.
Local PTYs still run over the existing inherited pipes and Yamux.

From local A, run `ssho-next screen HOST` for B, then Ctrl+B l for a temporary local C.
Exit or detach C to return to B. Exit B to return to A. Ctrl+B s selects another host.
The frontend keeps the calling connection alive and checks its machine and task IDs on return.
A missing caller stops at idle. Guest-initiated visits require confirmation on the client
and cannot supply local SSH options or endpoint paths.

After transport loss in a persistent stack the client retries after 1, 2, 4, 8 and then
16 seconds. Ctrl+C cancels. A changed daemon, missing screen, different owner or rejected
authentication ends recovery. Recovery never creates a replacement shell.

For the [Windows terminal suite](../tests/integration/client_windows_test.go), set
`SSHO_TEST_NEXT` and `SSHO_TEST_WINDOWS_CLIENT` to the same absolute ssho-next.exe path.
Run `go test -tags integration -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace)$' ./tests/integration ./cmd/ssho-next`.
The old command console and account heartbeat protocol are outside this prototype.
