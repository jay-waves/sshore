# Local approval

## Who can request access

A program in an attached shell can use `::` to request a copy, mount or port forward on the
origin account. The request carries bounded operation metadata and optional endpoint suggestions.
Any process sharing the remote account can submit a request, and remote output can imitate a
local prompt. Verify the context before entering credentials or granting access.

## What the local user approves

The client leaves the remote attachment and presents the request locally. Copy and mount
require confirmation and local endpoint selection. For a single forward, submitting the
local port approves the mapping. A batch requires confirmation of the listed mappings.
Cancellation, EOF or lack of an interactive terminal rejects the request.

Approval fixes the local endpoints and operation. The user selects every endpoint in a copy
batch before execution. A recursive copy grants access to the selected tree for reading
on download or creating directories and new files on upload. Browser actions that request
local resources through `::` require the same approval.

## How a grant is enforced

Before starting work, the daemon verifies the original detached shell’s identity and exact
release, matches the operation to the stored grant, and consumes it. Grants are single-use.
There is no pending queue. Unsolicited transfer offers, forward-add streams and reverse
connection streams are rejected. Private records are within the local account’s trust boundary.
See [route authorization](../cmd/sshore/resource_route_host.go) and [approved routes](network.md#approved-resources).

<a id="command-console"></a>
For the local `sshore>` prompt, see the [command console](sessions.md#command-console).
