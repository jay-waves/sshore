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

## C/C++ implementation

- Write idiomatic C++23 and follow the [C++ Core Guidelines](https://isocpp.github.io/CppCoreGuidelines/).
  Prefer value semantics and RAII. Reuse resource wrappers and keep deleters at library boundaries.
- Check [common](common/) before adding helpers. Reuse [types](common/types.hpp) for aliases,
  [coroutines](common/coroutines.hpp) for Capy tasks, results and Corosio execution,
  [byte order](common/byte_order.hpp) for conversions and [stdio](common/stdio_stream.hpp) for streams.
- Keep public headers self-contained and small. Use forward declarations such as
  [ssh_fwd.hpp](common/ssh_fwd.hpp) and Pimpl to hide heavy dependencies and platform state.
  Keep implementation-only includes and platform branches in source files to limit rebuilds.
- Prefer the standard library and Corosio. Isolate native APIs behind platform adapters when
  the libraries lack required functionality.

## Entry points

| Concern | Start here |
| --- | --- |
| CLI parsing | [run](cmd/sshore/cli.go) |
| Grammar, help and handler binding | [cliCommands](cmd/sshore/cli_schema.go) |
| SSH greeting, protocol check and dispatch | [runRemoteService](cmd/sshore/server_stdio.go) |
| Task registration and handoff | [daemon](cmd/sshore/daemon.go) · [resources](cmd/sshore/daemon_resource.go) |
| Mount | [client](cmd/sshore/mnt.go) · [worker](mount/mount_main.cpp) |
| Reverse export | [launcher](cmd/sshore/mnt_export.go) · [server](mount/mount_server.cpp) |
| Tunnel | [launcher](cmd/sshore/tun_native.go) · [capture](tunnel/capture_main.cpp) · [forward](tunnel/forward_main.cpp) |

Dispatch once per wire boundary. Handlers interpret operands once and pass parsed values to services.
Keep runtime capability checks out of parsing. Daemons own registered work and workers execute it.

## Builds and tests

- Read [BUILD.md](BUILD.md) and the relevant [CI job](.github/workflows/ci.yml) before building
  or testing. Follow the existing workflows and keep commands and tool versions in those sources.
- For Go build, test and vet, use the [repository wrapper](scripts/build.go) for pinned patches.
  See [development and tests](BUILD.md#development-and-tests) for isolated runs and fixtures.
- For C/C++, read [CMakePresets.json](CMakePresets.json) and [CMakeLists.txt](CMakeLists.txt).
  Use the matching Windows or Linux configure, build and CTest presets. See
  [native mount probes](docs/native-mount.md#test-without-mounting) for SFTP validation.
- Prefer [integration scenarios](tests/integration/) for observable workflows, ownership, consent,
  failure and cleanup. Limit package tests to pure core functions. Update affected fixtures and
  assertions together. Add lasting examples for new contracts and use disposable checks otherwise.
- Keep testclock out of releases. Bump [ControlProtocolVersion](internal/ssh/control_frame.go)
  only for incompatible wire changes.

## Documentation

- Keep `README.md`, `AGENTS.md`, `BUILD.md` and `LICENSE.txt` at the root.
  Put other docs in `docs/`. Limit each to 200 lines except `glossary.md`, aim for 100 columns,
  and preserve third-party license notices verbatim.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
