# Contributing

- Keep implementations simple. Avoid speculative fallbacks and redundant checks.
- Edit and commit locally. Use Git and the configured remote for branch updates.
  For other GitHub operations, try the connector first, then Git over SSH.
- Define CLI grammar once. Keep parsing and help free of side effects.
  Make destructive actions and confirmations explicit.

## C/C++

- Follow the [C++ Core Guidelines](https://isocpp.github.io/CppCoreGuidelines/).
  Prefer value semantics and RAII. Reuse wrappers in [common](common/).
- Keep public headers self-contained. Hide platform details and heavy dependencies in source files.
- Prefer the standard library and Corosio. Isolate native APIs behind platform adapters.

## Entry points

| Concern | Start here |
| --- | --- |
| CLI parsing | [run](cmd/sshore/cli.go) |
| Grammar, help and handler binding | [cliCommands](cmd/sshore/cli_schema.go) |
| SSH greeting, protocol check and dispatch | [runRemoteService](cmd/sshore/server_stdio.go) |
| Task registration and handoff | [daemon](cmd/sshore/daemon.go) · [resources](cmd/sshore/daemon_resource.go) |
| Mount | [client](cmd/sshore/mnt.go) · [worker](mount/mount_main.cpp) |
| Reverse export | [launcher](cmd/sshore/mnt.go) · [server](mount/mount_server.cpp) |
| Tunnel | [launcher](cmd/sshore/tun_native.go) · [capture](tunnel/capture_main.cpp) · [forward](tunnel/forward_main.cpp) |

Dispatch once per wire boundary. Handlers interpret operands once and pass parsed values to services.
Keep runtime capability checks out of parsing. Daemons own registered work and workers execute it.

## Validation

- Follow [BUILD.md](BUILD.md) and the relevant [CI job](.github/workflows/ci.yml).
  Use CMake presets for Go and native builds. For direct Go commands, set GOWORK to the
  generated target/<preset>/go.work after building the ssho target.
- Run the smallest relevant checks. Cover observable workflows in
  [integration scenarios](tests/integration/) and pure functions in package tests.
  Update fixtures and assertions together.

## Documentation

- Keep `README.md`, `AGENTS.md`, `BUILD.md` and `LICENSE.txt` at the root.
  Put other docs in `docs/`. Limit each to 200 lines except `glossary.md`, aim for 100 columns,
  and preserve third-party license notices verbatim.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
