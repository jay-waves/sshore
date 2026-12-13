# Managed sessions

## Terminal ownership

A managed shell owns one PTY. Starting it with a command also creates a single
`shell` task. Each shell tree admits one foreground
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
example, run `ssho sh pi` inside another attached shell. Exiting or detaching
the shell on `pi` returns to the outer shell.

If the destination falls back to plain SSH and the outer shell supports
nested sessions, ssho forwards `Ctrl+B` to the remote terminal. Type `exit`
to return to the outer shell and use its shortcuts again.

## Command console

In an attached shell, press `Ctrl+B`, then `s` or `:` to open the local `ssho>` prompt.
The client buffers remote output while the console owns the terminal and restores the
application screen and input modes when you leave. Console commands follow the same session
ownership rules. Use `attach ID` to select a session.
Use `ls` to list known destinations or `ps` to list tasks on the console's host.

- `Ctrl+B d` detaches and keeps the task running.
- `Ctrl+B r` asks the attached application to redraw.
- Press `Ctrl+B` twice to send the prefix to the application or a nested client.

## Predictive typing

In an interactive remote shell, ssho can preview ASCII typing and backspace at the end of
a line when key echo takes at least 30 ms. Underlined text is waiting for confirmation.
The remote shell’s echo replaces the preview.

Prediction starts after two successive visible letter or digit echoes at a plain prompt
(type the second after the first echo arrives), or one at a recognized prompt.
Return, Tab, paste and display changes clear the preview. Silent password fields and full-screen
editors use the application’s output. See [terminal compatibility](compatibility.md#terminal-compatibility).

## Find tasks

Use `ssho pslist` for task details and the latest remote observations. Tasks have immutable IDs,
and an ambiguous short ID requires a longer prefix. The daemon checks the full task ID on attach
and verifies the registered task and process identity before stopping it. See
[task IDs](glossary.md#task-id).

For interactive shells, `pslist` samples the foreground program when listing tasks.
Linux reports the terminal process group leader. Windows shows the only other process in
the shell's job when there is exactly one, which can include a background program.
If the foreground process lookup fails, the task ID remains visible. Remote observations show the
last sample, marked `seen`. Sampling reads no command arguments and starts no polling loop.

`ssho pstree` groups shells by host and shows their parent relationships.
On the SSH host, the current remote shell is shown under the client and server hostnames.

## SSH keepalives

Each SSH hop sends a probe after `ServerAliveInterval` seconds without a validated inbound
packet (default 15, zero disables probes). Outgoing traffic alone cannot establish that the
peer is reachable. Once a probe is outstanding, it still requires a reply.

SSH checks the transport. A pinned remote shell also checks that its attachment can respond.
Owner and peer leases expire independently so a stalled owner cannot hold a task indefinitely.
Local shell owners rely on socket closure and survive machine sleep.

## Detach and reconnect

A shell follows its starting client. A same-host child also follows its parent.
For local shells, the daemon watches the owner's connection without a heartbeat timeout.
Sleeping and waking the computer preserves the shell. Closing the client still releases it.
Use `ssho detach --persist` to protect the current shell from disconnects while
remaining attached. If an interactive SSH
connection to a pinned task drops,
the client tries to reattach the original task over the same SSH route. This also applies
after a manual `ssho attach ID`. The delay doubles from one second
to a maximum of 16 seconds. Retries continue through temporary network failures.
Ctrl+C cancels the wait or the current connection attempt.
The client discards keystrokes entered while disconnected and uses existing SSH trust
and credentials without prompting. It stops if SSH rejects the host or credentials,
the protocol versions are incompatible, or the original task is gone. The client and daemon exchange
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

`ssho sh --breakaway -- webpty` asks the local account daemon to launch a command
outside the calling task. It forwards stdout and stderr and returns the program's
exit status. The program receives no stdin or PTY. Ending the calling task does
not stop the program. Use the program's own controls to stop it.
