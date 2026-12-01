# Managed sessions

## Terminal ownership

A managed shell or program owns one PTY. Each shell tree admits one foreground
attachment. A parent waits while its child has the terminal, and only that
parent can reattach the child while the parent is alive. An idle root can be
entered from outside the tree or adopted by another shell on the same daemon.

Inside an attached shell, use the command console to return to its parent.
The parent regains its reserved terminal. An ambiguous target leaves the
current attachment in place. A failed attachment rolls back its terminal
reservation and any new parent relationship. See the
[command console](approval.md#command-console) and [tree admission](../internal/tmux/tree.go).

A separate SSH login starts an independent session on the destination. For
example, run `sshore sh pi` inside another attached shell. Exiting or detaching
the shell on `pi` returns to the outer shell. Press `Ctrl+B` twice to pass the
prefix through to the inner client.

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
name is ambiguous. Stop operations require a registered task and verified process identity.

The terminal and application keep the live interactive state. sshore restores
tracked input and screen modes when you reattach. Use `Ctrl+B r` if a
full-screen application needs to redraw. See
[terminal compatibility](compatibility.md#terminal-compatibility).

Remote attachments compress repetitive output already available from the PTY.
Prompts are sent immediately. Input and control messages travel independently.
Use `--no-compress` for verbatim remote output. See the [transport report](transport-results.md).

## Exit and disconnect

A confirmed remote root exit returns the program or shell's exit status
to its caller. The client drains the last terminal output within a time
budget and reports if the output is incomplete. Loss of the connection
before exit confirmation leaves the remote state unknown.

A nested session returns control to its parent. When the local daemon shuts
down, attached clients return to the invoking terminal. After approving or
canceling a local resource request, the client resumes the requesting shell.

## Find tasks

Use `sshore pstree` to see session parent relationships and `sshore list` for
task details and the latest remote observations. Managed programs appear as
`run`. Tasks have immutable IDs, and an ambiguous short ID requires a longer
prefix. The selected daemon checks the full task ID when attaching or stopping
a task. See [task IDs](glossary.md#task-id).
