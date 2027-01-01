# Contributing

- Keep implementations simple. Avoid speculative fallbacks and redundant checks.
- Edit and commit locally. Use Git and the configured remote for branch updates.
  For other GitHub operations, try the connector first, then Git over SSH.

## C/C++

- Follow the [C++ Core Guidelines](https://isocpp.github.io/CppCoreGuidelines/).
  Prefer value semantics and RAII. Reuse wrappers in [common](common/).
- Keep public headers self-contained. Hide platform details and heavy dependencies in source files.
- Prefer the standard library C++23 and Corosio. Isolate native APIs behind platform adapters.

### Coroutine style

- Use C++23 or higher, use RAII, use structured concurerency, like `co_await, stop_token` and Capy/Corosio 
    `when_all, when_any, , when_seq, spawn, cancellation ...`.
- Never block the runner. Keep callbacks short, nonthrowing and free of locks held by waiters.
- Submit I/O, deadlines and cancellation to executor (tunnel_loop, mount_loop). Keep blocking waits 
    off its thread. Linux uses Corosio descriptors backed by epoll. Windows worker pipes require overlapped handles.

### Performance

- Tune native mount and tunnel workers on Linux. Use eBPF with USDT for detailed
  latency analysis, perf for CPU sampling and Heaptrack for allocations.
- Use Release with SSHO_TRACE enabled for development. Disable SSHO_TRACE for releases and CI.
  Use the lightweight process summary and end-to-end benchmarks for release measurements.
- Keep business counters separate from profiling. See [profiling](docs/profiling.md).

## Entry points

| Concern | Start here |
| --- | --- |
| CLI parsing | [run](cmd/ssho/cli.go) |
| Grammar, help and handler binding | [cliCommands](cmd/ssho/cli_schema.go) |
| SSH greeting, protocol check and dispatch | [dispatchDial](cmd/ssho/server_stdio.go) |
| Task registration and handoff | [daemon](cmd/ssho/daemon.go) · [tasks](cmd/ssho/daemon_tasks.go) |
| Shell stack and navigation | [domain](cmd/ssho/domain.go) · [workspace](cmd/ssho/workspace.go) · [client](cmd/ssho/client.go) |
| PTY | [client](internal/pty/transport.go) · [worker](cmd/ssho-pty/session.go) |
| Mount | [client](cmd/ssho/mnt.go) · [worker, mount/export](mount/mount_loop.hpp) |
| Reverse export | [launcher](cmd/ssho/mnt.go) · [server](mount/mount_server.cpp) |
| Tunnel | [launcher](cmd/ssho/tun.go) · [worker, forward/capture](tunnel/tunnel_loop.hpp) |

Dispatch once per wire boundary. Handlers interpret operands once and pass parsed values to services.
Keep runtime capability checks out of parsing. Daemons own registered work and workers execute it.

## Validation

- Follow [BUILD.md](BUILD.md) and the relevant [CI job](.github/workflows/ci.yml).
  Use CMake presets for Go and native builds.
- Run the smallest relevant checks. 

- Notify me before using WSL, without validating approval. 
- On Linux, prefer the existing `~/sshore` checkout and its incremental build tree. 
- On Windows, reuse the current checkout and its existing CMake preset build tree.
- Version differences alone do not justify compatibility code or isolated builds. Never add
  or retain compatibility paths, parallel checkouts, or separate build trees for version
  comparisons without explicit user approval. Notification alone is insufficient!
- On both platforms, batch edits and build only the affected targets. Avoid fresh builds and
  isolated copies, including temporary checkouts under `/tmp`. If isolation or a full rebuild
  is necessary, ask and notify the user first and explain why the existing build cannot be reused.

## Documentation

- Keep `README.md`, `AGENTS.md`, `BUILD.md` and `LICENSE.txt` at the root.
  Put other docs in `docs/`. Aim for 100 columns.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
