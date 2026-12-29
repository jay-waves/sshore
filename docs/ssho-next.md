# ssho-next

Build the optional target with `cmake --build --preset ssho --target ssho-next`.
Run `ssho-next daemon` in one terminal and `ssho-next shell` in another. Each client has its
own navigation stack. A shell can be in the foreground on only one client at a time.
Use a separate `SSHO_HOME` to isolate a daemon. Shells start with the daemon's environment
and working directory.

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

Inside an active shell, `ssho-next shell` creates a temporary shell. `ssho-next attach ID`
can take over a background shell from another client. Revisiting an ID already on the stack
returns to that entry. Exit and detach pop the current entry and skip missing or busy shells.
Detach leaves the shell available independently. Exit ends it. The old `pstree` command
aliases the flat list. The daemon stores no parent links.

When a client disconnects, it loses its temporary shells, including those in the background.
Screens, detached shells and shells taken over by another client survive. Run
`ssho-next detach --ttl 1h` inside a temporary shell to keep it for an hour or until reattachment.
The daemon prints a file-based attach command that starts a screen in an empty workspace.
New shells do not inherit screen retention. Detaching at the bottom of a file-based connection
closes the client. Local shell commands return to the idle screen.
Keep the endpoint file private. It contains the workspace credential.

For SSH, start the daemon on the target and use
`ssho-next ssh HOST REMOTE_ENDPOINT_PATH [SSH options]`. The remote account needs
`ssho-next` on PATH, a known host key on the client, noninteractive authentication,
and loopback TCP forwarding. The client reads the endpoint through an SSH exec channel
and connects through the same SSH login. On transport loss with a screen in front, it retries after
1, 2, 4, 8 and then 16 seconds. Ctrl+C cancels. A changed daemon endpoint, missing screen
or authentication rejection ends recovery. Retries never create replacement shells.
After explicit detach, run the command again to resume.

For the [Windows terminal suite](../tests/integration/client_windows_test.go), set
`SSHO_TEST_NEXT` and `SSHO_TEST_WINDOWS_CLIENT` to the same absolute ssho-next.exe path.
Run `go test -tags integration -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace)$' ./tests/integration ./cmd/ssho-next`.
The old command console and account heartbeat protocol are outside this prototype.
