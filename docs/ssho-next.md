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

Shells appear as `shell/xxxxxxxx`. Both this form and the bare eight hexadecimal digits
work with `attach` and `kill`. Internally a task reference pairs the account machine ID with
the random task number. The low four bits of the number identify the task kind.

| Action | Command or keys |
| --- | --- |
| New window | Ctrl+B n or Ctrl+B c |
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

Use `ssho-next ssh HOST [REMOTE_ENDPOINT_PATH] [SSH options]`. Without a path, the remote
account starts its daemon on demand. The remote account needs
`ssho-next` on PATH, a known host key on the client, noninteractive authentication,
and loopback TCP forwarding. The client reads the endpoint through an SSH exec channel
and connects through the same SSH login. On transport loss in a persistent stack, it retries after
1, 2, 4, 8 and then 16 seconds. Ctrl+C cancels. A changed daemon endpoint, missing screen
or authentication rejection ends recovery. Retries never create replacement shells.
After explicit detach, run the command again to resume.

In a persistent SSH shell, Ctrl+B l opens a temporary shell on the client machine.
The SSH connection closes during this visit. Exit or detach the local shell to reconnect
to the original daemon and task. A busy or missing target ends the visit with an error.
When running inside another ssho terminal, double Ctrl+B to pass the prefix through.

For the [Windows terminal suite](../tests/integration/client_windows_test.go), set
`SSHO_TEST_NEXT` and `SSHO_TEST_WINDOWS_CLIENT` to the same absolute ssho-next.exe path.
Run `go test -tags integration -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace)$' ./tests/integration ./cmd/ssho-next`.
The old command console and account heartbeat protocol are outside this prototype.
