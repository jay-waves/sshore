# Managed sessions

## Terminal ownership

A managed shell or program owns one PTY. Each shell tree admits one foreground
attachment. A parent waits while its child has the terminal, and only that
parent can reattach the child while the parent is alive. An idle root can be
entered from outside the tree or adopted by another shell on the same daemon.

For a same-host switch, the daemon registers the child or resolves an existing task and sends its
full ID to the attached client. The client waits for the parent to confirm detach, connects to that
ID, then reports the result to the invoking command. If entry fails, the client restores the parent.

Use the command console to return the terminal to the parent shell. An ambiguous target leaves the
current attachment in place. A failed attachment rolls back its terminal
reservation and any new parent relationship. See the
[command console](#command-console) and [tree admission](../internal/tmux/tree.go).

A separate SSH login starts an independent session on the destination. For
example, run `sshore sh pi` inside another attached shell. Exiting or detaching
the shell on `pi` returns to the outer shell.

## Command console

In an attached shell, press `Ctrl+B`, then `s` or `:` to open the local `sshore>` prompt.
The client buffers remote output while the console owns the terminal and restores the
application screen and input modes when you leave. Console commands follow the same session
ownership rules. Run `sshore lf` from a shell to browse that machine's files. Run `sshore lf HOST`
to start on an SSH host, or `sshore lf ::` inside an attached SSH shell to start on its client.
In those two modes, `Tab` switches machines and each browser keeps its directory and cursor.
Press `q` to return the displayed directory as a path.

- `Ctrl+B d` detaches and keeps the task running.
- `Ctrl+B r` asks the attached application to redraw.
- Press `Ctrl+B` twice to send the prefix to the application or a nested client.

## Predictive typing

In an interactive remote shell, sshore can preview ASCII typing and backspace at the end of
a line when key echo takes at least 30 ms. Underlined text is waiting for confirmation.
The remote shell’s echo replaces the preview.

Prediction starts after two successive visible letter or digit echoes at a plain prompt
(type the second after the first echo arrives), or one at a recognized prompt.
Return, Tab, paste and display changes clear the preview. Silent password fields and full-screen
editors use the application’s output. See [terminal compatibility](compatibility.md#terminal-compatibility).

## Find tasks

Use `sshore pstree` to see session parent relationships and `sshore list` for
task details and the latest remote observations. The tree shows machine hostnames and
adds a qualifier when different hosts share a name. Shells and resources on the same
SSH peer use the same label. An active SSH connection appears beneath its
launching shell, or directly beneath the client host when launched from an ordinary
terminal. Inside the remote shell, the current branch shows the immediate client and
launching shell ID when known. Detached tasks appear under their own host.
Forwarding and mount tasks appear under the peer of the machine viewing the tree.
Managed programs appear as
`run`. Tasks have immutable IDs, and an ambiguous short ID requires a longer
prefix. The daemon checks the full task ID on attach and verifies the registered task
and process identity before stopping it. See [task IDs](glossary.md#task-id).

## Detach and reconnect

A root follows its starting connection. A same-host child follows its parent.
Use `--live-on` at launch to keep a shell or managed program running after a
disconnect or parent exit. If an interactive SSH connection to a pinned task drops,
the client tries to reattach the original task over the same SSH route. This also applies
after a manual `sshore attach ID`. The delay doubles from one second
to a maximum of 16 seconds. Retries continue through temporary network failures.
Ctrl+C cancels the wait or the current connection attempt.
The client discards keystrokes entered while disconnected and uses existing SSH trust
and credentials without prompting. It stops if SSH rejects the host or credentials,
the releases differ, or the original task is gone. The client and daemon exchange
heartbeats so each can detect a lost connection even when its socket stays open.
The daemon releases the old attachment's terminal so the task can accept a new connection.
If a child still belongs to a live parent, open the parent's command console and
enter `attach ID` to resume it.

Explicit detach records retention before releasing the terminal and keeps the parent
relationship. A retained child becomes a root when its parent exits and keeps its
own descendants.

A keyboard or console detach first waits for queued input to reach the PTY. If that wait
expires, the client warns and sends the detach request. It starts a separate timeout for
the daemon's reply. If that expires, it reports the shell state as unknown. The client
switches sessions or opens the local approval prompt only after the daemon confirms detach.

Use `sshore attach ID` to resume a retained session. A bare host selects its
most recently detached eligible session when it matches no known task name.
The client uses the saved SSH route for a remote attachment. Use an ID when a
name is ambiguous.

The terminal and application keep the live interactive state. sshore restores
tracked input and screen modes when you reattach. See
[terminal compatibility](compatibility.md#terminal-compatibility).

## Exit and disconnect

A confirmed remote root exit returns the program or shell's exit status
to its caller. The client drains the last terminal output within a time
budget and reports if the output is incomplete. Loss of the connection
before exit confirmation leaves the remote state unknown.

A nested session returns control to its parent. When the local daemon shuts
down, attached clients return to the invoking terminal. After approving or
canceling a local resource request, the client resumes the requesting shell.

## Logs

Look in `~/.sshore/logs/` on the machine where the command ran. On Windows, use
`$env:USERPROFILE\.sshore\logs\`. The client writes command outcomes and approval
decisions to `client.log`. The local daemon writes to `daemon.log`, and a deployed
daemon writes to `daemon-<client-id>-<version>.log` under the remote account's
logs directory. Each line is a JSON record. The `t` field is UTC in RFC 3339 format,
for example `2026-12-03T08:15:30Z`. Other keys include `l` (level), `m` (event or message),
`cmd` (command) and `op` (operation). Daemon task records include the task `id` and name the task type in `m`.

The client records successful actions such as `files_copied` and `task_created` when
confirmed. Failed commands record `command_failed` with the exit status. A client that
exits before observing an outcome may leave no command record.

Audit entries stay in the file. The terminal shows short diagnostic messages with
time and level, along with prompts and progress. Audit records omit command arguments,
paths, terminal data and credentials.
Logs are private to the account. Lumberjack rotates logs at 1 MiB and keeps one timestamped
backup per log. Reset leaves the account log directory in place.

## Independent local programs

`sshore go --breakaway -- webpty` asks the local account daemon to launch a program
outside the calling task. It forwards stdout and stderr and returns the program's
exit status. The program receives no stdin or PTY. Ending the calling task does
not stop the program. Use the program's own controls to stop it.
