# Contributing

- Keep implementations simple. Avoid speculative fallbacks and redundant checks.
- Edit and commit locally. Use Git and the configured remote for branch updates.
  For other GitHub operations, try the connector first, then Git over SSH.
- Define CLI grammar once. Keep parsing and help free of side effects.
  Make destructive actions and confirmations explicit.

## Native event loops

- Start mount changes in [mount_loop](mount/mount_loop.hpp) and tunnel changes in
  [run_tunnel_loop](tunnel/tunnel_loop.hpp). Keep one Corosio runner per session.
- Submit I/O, deadlines and cancellation to that executor. Keep blocking waits off its thread.
  Linux uses Corosio descriptors backed by epoll. Windows worker pipes require overlapped handles.
- Preserve shutdown during handshake, idle waits and backpressure. Exercise
  [mount tests](tests/mount/) and [tunnel tests](tests/tunnel/) when changing the loops.

## C/C++

- Follow the [C++ Core Guidelines](https://isocpp.github.io/CppCoreGuidelines/).
  Prefer value semantics and RAII. Reuse wrappers in [common](common/).
- Keep public headers self-contained. Hide platform details and heavy dependencies in source files.
- Prefer the standard library and Corosio. Isolate native APIs behind platform adapters.

### Coroutine style

- Use `co_await` for sequential work. Return the underlying task or awaitable directly when
  forwarding. Keep a coroutine frame when it owns buffers, locks or state across suspension.
- Check errors and short transfers at the owning layer. Return the original error promptly.
  Convert exceptions at task boundaries. Use RAII for admission, registration and cleanup.
- Use `when_all` for a fixed group that must finish together. Capy `when_any` races successful
  completions. Ensure a failed branch can still stop its siblings and preserve its error.
- Propagate cancellation through the owning operation. Bound the whole exchange with one
  deadline and drain canceled I/O before releasing borrowed buffers or handles.
- Launch independent tasks at ownership boundaries. Keep completion callbacks short, nonthrowing
  and independent of locks held by waiting callers. Never block the runner on admission.

## Performance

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
| Mount | [client](cmd/ssho/mnt.go) · [worker](mount/mount_main.cpp) |
| Reverse export | [launcher](cmd/ssho/mnt.go) · [server](mount/mount_server.cpp) |
| Tunnel | [launcher](cmd/ssho/tun.go) · [capture](tunnel/windows/capture_main.cpp) · [forward](tunnel/forward_main.cpp) |

Dispatch once per wire boundary. Handlers interpret operands once and pass parsed values to services.
Keep runtime capability checks out of parsing. Daemons own registered work and workers execute it.

## Validation

- WSL is authorized for validation in this repository. Notify the user before starting WSL
  from Niubash. No separate approval is required for validation.
- On Linux, prefer the existing `~/sshore` checkout and its incremental build tree. Check the
  revision and local changes before syncing. Preserve unrelated work.
- On Windows, reuse the current checkout and its existing CMake preset build tree.
- Version differences alone do not justify compatibility code or isolated builds. Never add
  or retain compatibility paths, parallel checkouts, or separate build trees for version
  comparisons without explicit user approval. Notification alone is insufficient.
- On both platforms, batch edits and build only the affected targets. Avoid fresh builds and
  isolated copies, including temporary checkouts under `/tmp`. If isolation or a full rebuild
  is necessary, notify the user first and explain why the existing build cannot be reused.
- Follow [BUILD.md](BUILD.md) and the relevant [CI job](.github/workflows/ci.yml).
  Use CMake presets for Go and native builds.
- Run the smallest relevant checks. Cover observable workflows in
  [integration scenarios](tests/integration/) and pure functions in package tests.
  Update fixtures and assertions together.

## Documentation

- Keep `README.md`, `AGENTS.md`, `BUILD.md` and `LICENSE.txt` at the root.
  Put other docs in `docs/`. Aim for 100 columns.
  Preserve third-party license notices verbatim.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
