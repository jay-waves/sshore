# Terms and relationships

## Tasks

- **Task** A daemon-owned item: a terminal shell, mount or tunnel. One in-memory account table owns
  its identity and lifecycle; each kind retains its execution mechanism. Programs running inside a
  shell are its processes, not another ssho task type.
- **Shell / session** A daemon-owned shell or program with one terminal. See
  [platform compatibility](compatibility.md#platforms).
- **Pin** Retention on a shell. `sh --live-on` retains it until exit. `detach [DURATION]` retains the
  running shell as it releases its terminal.
- **Mount** A remote directory exposed to local applications through SFTP and FUSE/WinFsp.
- **Mount agent** The SSH-side SFTP service that supplies files to a direct mount.
- **Mount export** A local directory served over SSH so it can be mounted on the remote host.
- **Tunnel** A managed forwarding task that exposes a remote host's loopback services through SSH.
- **Tunnel agent** The short-lived SSH-side service that opens remote loopback connections and relays TCP streams or UDP datagrams. It runs on the tunnel peer.
- **Tunnel worker** The local, privileged process shared by tunnel tasks. It captures selected packets with WinDivert on Windows or eBPF on Linux and sends flows through their SSH carriers. The worker owns platform capture resources; the account daemon owns its lifecycle.
- **Source naming** User-facing text spells Mount and Tunnel. Feature files and internal worker/agent names use `mnt` and `tun`; `agent` means the SSH-side service, and `worker` means the shared local process.
- **Resource** A collective name for mounts and tunnels, which have lifetimes independent of shell
  attachments. It does not introduce another task type.

## Connections and ownership

- **Local / remote** Relative to the operation: local is the computer running the client or managing
  the resource; remote is its SSH destination. The remote account is the authenticated Unix account,
  excluding other users.
- **Client** The ssho process interacting with the user. Each SSH login has its own client.
- **Origin** The client side of a connection. In an attached shell, `::`
  addresses the attached client. For an approved mount, the origin account owns the task.
  On the SSH host, `list` groups these read-only records under `origin`.
  Each record refers to its own connection, so several clients can appear in this group.
- **Daemon** The background process for an OS account, reached through one authenticated
  loopback TCP endpoint. It owns the terminals, activity leases and mount workers. On startup it
  replaces the live task list in bbolt and keeps the account's connection history.
- **Activity lease** A daemon-owned registration retained by a live authenticated connection or an
  in-process owner. The shared daemon heartbeat detects lost clients. Releasing a lease ends that
  participation; persistent shell lifetime remains independent.
- **Attachment** A client's live interactive connection to a shell. Each shell tree grants its
  keyboard to one foreground shell. Its suspended parents are shown as `waiting`. Explicit detach
  retains the shell before releasing the attachment. Loss of the terminal connection follows the
  current shell scope. Mux means this detach/reattach capability.
- **Transport** The connection carrying operations, usually SSH; local attachments use local control
  connections. The authenticated starting lease is separate from the foreground attachment.
- **Owner** The starting client lease or parent shell that supplies a temporary shell's lifetime.
  Entering an idle root from a shell on the same daemon makes that shell its parent. The account
  daemon applies pins and cleans up ended tasks.
- **Attachment source** The managed shell from which the current attachment was opened. It may
  change on reattachment and does not control the target shell's lifetime.
- **Peer record** The read-only description of an origin-owned mount on its SSH host.

Same-host switches share the current client. An SSH login started in a shell uses that host's
SSH configuration and signing credentials. See
[terminal ownership](sessions.md#terminal-ownership).

## Requests and approval

- **Request** An immutable proposed mount presented to the local user. Receiving a
  request grants no permission.
- **Approval** The user's explicit acceptance of a request and local endpoints, after source
  validation. Consent means the same thing; SSH authentication alone is insufficient. Approval is
  single-use.

An approved mount becomes an independent task with its own UID and name.
Ending a source shell does not stop its independent resources.

`:` identifies the machine running the command. A remote request's path is an
editable default in local approval.

## Identity and state

- **ID / NAME** A task has one immutable UID drawn from 32 random bits and shown as eight lowercase
  hexadecimal characters. The daemon checks the ID against its live tasks at registration.
  A stopped task’s ID can be issued again. An optional NAME is a readable label set at creation; it identifies the
  same task. References are scoped to the managing account. An ID selector accepts 2–8 hexadecimal
  characters and must identify one task; collisions require a longer prefix, the full UID or an
  explicit scope.
- **Account identity** A private identifier used to group account display records. It is not SSH
  authentication; copying its state can duplicate it. `kill --all --reset` replaces it.

### Task ID

The displayed ID is the complete UID. A shorter prefix can select a task when unique.
Shells, mounts and tunnels share the managing computer's name namespace.
The daemon claims the name when it registers the task. It rejects a requested name
already in use. An unnamed task uses its full eight-character ID as its name.

The selected host resolves task IDs in its live registry. Saved connections
supply SSH settings and routes for reconnecting. Missing observations leave task state unknown.
See [task inventory](sessions.md#find-tasks).
