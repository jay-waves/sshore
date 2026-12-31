# Managed sessions

## Terminal ownership

An **attachment** connects your terminal to a running [session](../README.md#architecture).
Each stack has one foreground shell. A normal shell joins its caller’s stack.
A screen starts an independent stack with a return link to its caller. Ending a shell
ends the frames above it in the same stack. A missing return target ends navigation.

For a same-host switch, the daemon sends a ready frame on the current connection.
After the write succeeds it links the stacks and transfers foreground ownership.

Exit or detach to return. A failed attachment leaves both stacks intact.

A cross-host visit parks the current connection and keeps its heartbeat running.
Exit or detach to return to the exact caller. The client checks both the machine
and the task ID before resuming.

If the destination falls back to plain SSH and the outer shell supports
nested sessions, ssho forwards `Ctrl+B` to the remote terminal. Type `exit`
to return to the outer shell and use its shortcuts again.

## Shortcuts

Press Ctrl+B followed by n to start a shell, p or a to return to the previous shell,
d to detach, s to select a host, l to visit the local machine from SSH, or r to redraw. Press Ctrl+B twice to send a literal Ctrl+B.

## Idle screen

After the last interactive shell exits, Enter opens another shell and Ctrl+C quits.
A program started after `--` returns its exit status directly.

## Predictive typing

Interactive SSH shells can display predicted input after the remote terminal confirms
normal echo. Paste, window changes and foreground switches reset the prediction.

## Find tasks

The account daemon keeps connection history in memory. It loads `state/history.gob` at
startup and atomically saves changes on normal shutdown, including idle shutdown. A crash
can lose changes since startup. With no daemon running, read-only commands use the last
saved file. The limits are 32 recent destinations, 128 remote shells and 256 identity routes.
The previous `connections/participation.db` file is ignored. Reconnect to rebuild history.

Run `ssho pslist` to see live local tasks and the last observations from remote hosts.
Listing uses saved observations without opening SSH connections. A remote task marked
`seen` may have stopped since the last update.

A task ID is eight hexadecimal characters and stays fixed for the task's lifetime.
Use a unique prefix or specify the host to resolve ambiguity. The managing account's
daemon checks the full ID on attach and verifies process identity before stopping a task.
An ID can be reused after a task ends.

For interactive shells, `pslist` samples the foreground program when listing tasks.
Linux reports the terminal process group leader. Windows shows the only other process in
the shell's job when there is exactly one, which can include a background program.
If the foreground process lookup fails, the task ID remains visible. Remote observations show the
last sample, marked `seen`. Sampling reads no command arguments and starts no polling loop.

Within each host, pslist groups shell stacks from bottom to top.
Connected circles mark shells in the same stack. A filled circle (`●`) marks the current shell.
A screen begins a new group.

## Detach and reconnect

A temporary shell follows its starting client and, for a same-host child, its parent.
The daemon tracks a local owner through its open connection, so sleep alone preserves
the shell. Start with `ssho screen` instead of `ssho shell` to keep a shell alive across
disconnects, including after a manual attach. Exit the shell or use `ssho kill ID` to end it.
`screen` allocates a PTY even when given a command. Use `shell` for non-PTY commands.

If the interactive SSH connection to a screen session drops, the client tries to reattach
the original task over the same SSH route. The delay doubles from one second
to a maximum of 16 seconds. Retries continue through temporary network failures.
Ctrl+C cancels the wait or the current connection attempt.
The client discards keystrokes entered while disconnected and uses existing SSH trust
and credentials without prompting. It stops if SSH rejects the host or credentials,
the protocol versions are incompatible, or the original task is gone. The client and daemon exchange
heartbeats so each can detect a lost connection even when its socket stays open.
The daemon releases the old attachment's terminal so the task can accept a new connection.
Only the top of an idle stack can be attached from another terminal.

For a normal shell, `ssho detach` or Ctrl+B d protects the session until the next successful
attach. A failed attach leaves protection intact. `ssho detach --ttl 2h` limits that wait to
two hours. A detach deadline never shortens a screen session's lifetime.
Detaching splits off the current shell for independent reattachment.

A keyboard detach first waits for queued input to reach the PTY. If that wait
expires, the client warns and sends the detach request. It starts a separate timeout for
the daemon's reply. If that expires, it reports the shell state as unknown. The client
switches sessions only after the daemon confirms detach.

Use `ssho attach ID` to resume a retained session. `ssho attach HOST` resumes the most recently
detached eligible root on that host. With no argument, `ssho attach` selects locally.
A 2–8 digit hexadecimal operand always selects an ID. For a host with such a name,
use an SSH alias outside that range. Remote IDs use the saved SSH route.

The terminal and application keep the live interactive state. ssho restores
tracked input and screen modes when you reattach. See
[terminal compatibility](compatibility.md#terminal-compatibility).

## Exit and disconnect

A confirmed remote root exit returns the program or shell's exit status
to its caller. The client drains the last terminal output within a time
budget and reports if the output is incomplete. Loss of the connection
before exit confirmation leaves the remote state unknown.

A nested session returns control to its parent. When the local daemon shuts
down, attached clients return to the invoking terminal.

## Logs

Look in `$SSHO_HOME/logs/` on the machine where the command ran. In PowerShell,
use `$env:SSHO_HOME\logs\`. The client writes command outcomes to `client.log`.
Each account daemon writes to `daemon.log` under that
account's logs directory. Each line is a JSON record. The `t` field is UTC in RFC 3339 format,
for example `2026-12-03T08:15:30Z`. Other keys include `l` (level), `m` (event or message),
`cmd` (command) and `op` (operation). Daemon task records include the task `id` and name the task type in `m`.

The client records successful actions such as `files_copied` and `task_created` when
confirmed. Failed commands record `command_failed` with the exit status. A client that
exits before observing an outcome may leave no command record.

Audit entries stay in the file. The terminal shows short diagnostic messages with
time and level, along with prompts and progress. Audit records omit command arguments,
paths, terminal data and credentials.
Each log is private to the account and appends to a single file without a size limit.
Reset leaves the account log directory in place.

## Independent local programs

On Windows, a shell job owns ordinary descendants until the task ends. Programs can
request independence for a child with `CREATE_BREAKAWAY_FROM_JOB`. The child must
also manage its own console and streams. A stricter outer job can still own it.

On Linux, descendants inherit the task cgroup even if they call `setsid`. Stopping the
task kills the entire cgroup subtree. To start a program outside that subtree, use
the account daemon.

`ssho sh --breakaway -- webpty` asks the local account daemon to launch a command
outside the calling task. It forwards stdout and stderr and returns the program's
exit status. The program receives no stdin or PTY. Ending the calling task does
not stop the program. Use the program's own controls to stop it.
