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
Cancellation, EOF or lack of an interactive terminal rejects the request. The requesting command
waits. Copy succeeds after transfer, mount and forward after startup. A refusal or failure gives
the remote command a nonzero exit status.

Running `lf` inside an attached SSH shell opens the file browser on the client, showing the
remote host first. The first Tab asks permission to browse local files and return a selected
directory to the remote shell. Enter declines and leaves the remote view open. Consent lasts
for this browser and attachment. Pressing `q` returns one absolute directory path from the
active tab. Local listings and keystrokes stay on the client. The local tab offers the editor,
pager and system opener. Copies and mounts have their own commands and approvals.

Approval fixes the local endpoints and operation. The user selects every endpoint in a copy
batch before execution. A recursive copy grants access to the selected tree for reading
on download or creating directories and new files on upload. Metadata and checksum comparisons
also stay within that tree. See [recursive copy](sftp.md#copy-io).

## How a grant is enforced

Before starting work, the daemon verifies the original detached shell’s identity and exact
release, matches the operation to the stored grant, and consumes it. The requesting process and
the client's terminal reservation keep the review alive. Losing either end withdraws pending
access and closes the listing. Each approved copy, mount or mapping is single-use.
There is no pending queue. Unsolicited transfer offers, forward-add streams and reverse
connection streams are rejected. Private records are within the local account’s trust boundary.
See [grant checks](../cmd/sshore/resource_approval.go) and [approved routes](network.md#approved-resources).

<a id="command-console"></a>
For the local `sshore>` prompt, see the [command console](sessions.md#command-console).
