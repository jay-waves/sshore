# Contributor constraints

- Keep implementations and workflows simple. Avoid speculative fallbacks and redundant checks.
  The publisher handles release failures.
- Directly launching registered WSL distributions with `wsl.exe` is allowed for development
  and validation. Keep Windows project commands in Niubash.
- Support amd64 Linux and Windows 11 / Server 2025 or newer as core clients and hosts.
- Manage only the authenticated account's daemon and registered tasks. Verify process identity
  before signaling. Never kill by name or adopt unregistered processes. Managed connections
  require matching control protocol versions. Follow the [release](BUILD.md#release) safeguards.
- Keep published tags immutable and verify published assets before pruning old releases.
- Edit and commit locally. Use Git and the configured remote to fetch, sync, and push those
  commits. Never use a connector or API to edit tracked files, create commits, or advance branches.
  For other GitHub operations, try the connector first, then Git over SSH where applicable,
  and report remaining blockers.
- Use the shared PATH toolchain and verify required versions. Get approval before substituting
  private runtimes, lowering requirements, or installing tools.
- Define CLI grammar once. Keep parsing and help free of side effects. Make destructive
  consequences and confirmations explicit.

## C++ implementation

- Write idiomatic C++23 and follow the [C++ Core Guidelines](https://isocpp.github.io/CppCoreGuidelines/).
- Prefer value semantics and RAII. Use existing resource wrappers and encapsulate any
  required custom deleters at the library boundary.
- Prefer the standard library and Corosio. Isolate native socket calls and other OS APIs
  to cases where the libraries lack the required functionality.

## Entry points and dispatch

- Public CLI entry is [run](cmd/sshore/cli.go). Define names, aliases, flags, operand counts,
  help, and the handler in [cliCommands](cmd/sshore/cli_schema.go). Bind each command to its
  handler there. The handler interprets its operands once, selects the workflow, and passes
  parsed values to services. Keep argument syntax separate from runtime destination and
  capability checks. Workers and SSH service entry points are internal protocols.
- The SSH stdio entry in [server_stdio.go](cmd/sshore/server_stdio.go) owns the greeting,
  request decoding, and protocol check. Dispatch once on the service operation and hand the
  stream to that handler. Keep daemon and hosted shell dispatch at their own wire boundaries.
- The client initiates SSH mounts and tunnels, and Windows can start tunnels over WSL stdio.
  The client daemon owns reverse operations (`mount local[:PATH] HOST` and `tunnel local[:IPv4][:PROTOCOL] HOST`).
  The host serves the requested resource.
- Daemons own registered work; workers execute it. 

| Command | Responsibility |
| --- | --- |
| `help`, `--tldr`, `--version` | Display command information or the release. |
| `keygen`, `copy-id`, `ping` | Generate keys, authorize a public key on a host, or check SSH reachability. |
| `shell` | Start a shell or run a command at the selected destination. |
| `attach`, `detach` | Resume an existing shell, or leave the current shell with retention. |
| `list` | List known destinations. |
| `pslist`, `pstree`, `lsof` | Show tasks, shell relationships, or listening sockets. |
| `kill` | Stop selected tasks or shut down an account daemon; confirm destructive modes. |
| `mount` | Mount an SSH directory, resolve a WSL path, or export a local directory to an explicit host. |
| `tunnel` | Start an SSH or WSL stdio tunnel, or expose client services to an explicit host. |
| `daemon` | Run the authenticated account's daemon. |

## Tests and builds

- Rely primarily on `tests/integration`. Name scenarios for observable behavior and show setup,
  action, and outcome. Cover workflows and key boundaries such as ownership, consent, failure,
  and cleanup. Explain non-obvious invariants where exercised.
- Limit package tests to unit tests of pure, side-effect-free functions in core modules.
- After code changes, review and update affected integration scenarios, fixtures, protocol
  definitions, and assertions. Add examples for new lasting contracts. Use disposable checks
  for ordinary changes. Avoid duplicate cases and incidental wording assertions.
- Run Go build, test, and vet through `go run ./scripts go ...` for the pinned SSH and WinFsp
  patches. Run unit tests with `go run ./scripts go test ./...`. See [build and validation](BUILD.md)
  and [CI workflows](.github/workflows/).
- Use `go run ./scripts dev COMMAND` for isolated local runs and `go run ./scripts test`
  with `shell`, `tunnel`, or `mount` for focused scenarios. Keep `testclock` out of releases.
- Bump [ControlProtocolVersion](internal/ssh/control_frame.go) only for incompatible wire changes.
  Release labels and Git revisions identify builds.

## Documentation

- Keep only `README.md` and `AGENTS.md` at the root, with the license at `LICENSE.txt`.
  Put other docs in `docs/`. Limit each to 200 lines except `glossary.md`, aim for 100 columns,
  and preserve third-party license notices verbatim.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
