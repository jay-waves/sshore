# Local approval

## Who can request access

A program in an attached shell can use `::` to request a mount or port forward on the
origin account. The request carries bounded operation metadata and optional endpoint suggestions.
Any process sharing the remote account can submit a request. Remote output can imitate a
local prompt. Never enter a local password, private key passphrase or security key PIN in
the remote terminal. If a prompt looks suspicious, stop and check from a separate local
terminal.

## What the local user approves

When the client accepts a request for review, it locks remote keyboard input, discards
queued input, and leaves the remote attachment to present the request locally.
Submitting the mountpoint approves a mount. An empty mountpoint requests automatic assignment.
For a single forward, submitting
the local port approves the mapping. A batch requires confirmation of the listed mappings.
Cancellation, EOF or lack of an interactive terminal rejects the request. The requesting command
waits. Mount and forward succeed after startup. A refusal or failure gives
the remote command a nonzero exit status.

Approval fixes the local endpoints and operation. A mount grants access only to its selected
directory and requested mode.

## How a grant is enforced

Before starting work, the daemon verifies the original detached shell’s identity and exact
release, matches the operation to the stored grant, and consumes it. The requesting process and
the client's terminal reservation keep the review alive. Losing either end withdraws pending
access. Each approved mount or mapping is single-use. There is no pending queue. Forward-add
streams and reverse connection streams are rejected. Private records are within the local
account’s trust boundary.
See [grant checks](../cmd/sshore/resource_approval.go) and [approved routes](network.md#approved-resources).

<a id="command-console"></a>
For the local `ssho>` prompt, see the [command console](sessions.md#command-console).
