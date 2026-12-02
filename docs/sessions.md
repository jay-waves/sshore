# Managed sessions

## Terminal ownership

A managed shell or program owns one PTY. Each shell tree admits one foreground
attachment. A parent waits while its child has the terminal, and only that
parent can reattach the child while the parent is alive. An idle root can be
entered from outside the tree or adopted by another shell on the same daemon.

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
ownership rules. Requests for local resources require [local approval](approval.md).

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
task details and the latest remote observations. Managed programs appear as
`run`. Tasks have immutable IDs, and an ambiguous short ID requires a longer
prefix. The daemon checks the full task ID on attach and verifies the registered task
and process identity before stopping it. See [task IDs](glossary.md#task-id).

## Detach and reconnect

A root follows its starting connection. A same-host child follows its parent.
Use `--live-on` at launch to keep a shell or managed program running after a
disconnect or parent exit. Explicit detach records retention before releasing
the terminal and keeps the parent relationship. A retained child becomes a
root when its parent exits and keeps its own descendants.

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
