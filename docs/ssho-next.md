# ssho-next

Build the optional target with `cmake --build --preset ssho --target ssho-next`.
Run `ssho-next daemon` in one terminal and `ssho-next shell` in another. Each daemon
supports one attached frontend and multiple shells. Use a separate `SSHO_HOME` to isolate
a workspace. The daemon starts shells with its own environment and working directory.

| Action | Command or keys |
| --- | --- |
| New window | Ctrl+B n or Ctrl+B c |
| Previous window | Ctrl+B p or Ctrl+B a |
| Detach | Ctrl+B d |
| Start a shell from the idle screen | Enter |
| Leave the idle screen | Ctrl+C |
| Keep a shell across client exit | `ssho-next screen` |
| List shells and foreground programs | `ssho-next pslist` |
| Resume a shell | `ssho-next attach ID` |
| Stop a shell | `ssho-next kill ID` |
| Shut down the daemon | `ssho-next kill --all` |

A local shell opened by ID or with `shell` ends on frontend loss unless retained.
The daemon also prints a file-based attach command for a persistent workspace.
Keep the endpoint file private. It contains the workspace credential.

For SSH, start the daemon on the target and use
`ssho-next ssh HOST REMOTE_ENDPOINT_PATH [SSH options]`. The remote account needs
`ssho-next` on PATH, a known host key on the client, noninteractive authentication,
and loopback TCP forwarding. The client reads the endpoint through an SSH exec channel
and connects through the same SSH login. Run the command again to resume.

For the [Windows terminal suite](../tests/integration/client_windows_test.go), set
`SSHO_TEST_NEXT` and `SSHO_TEST_WINDOWS_CLIENT` to the same absolute ssho-next.exe path.
Run `go test -tags integration -run '^(TestWindowsConPTY|TestNextIdle|TestWorkspace)$' ./tests/integration ./cmd/ssho-next`.
The old command console and account heartbeat protocol are outside this prototype.
