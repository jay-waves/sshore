# Build, validation, and release

## Development environment

Use the shared tools on `PATH`. Check their locations and versions before building.
Ask before installing tools, switching to private runtimes or lowering requirements.
Native builds use C++23, CMake 4.3+ and Ninja. See [CI](.github/workflows/ci.yml) for setup.

[CMakePresets.json](CMakePresets.json) defines matching configure, build and CTest presets for
`windows-x64` and `linux-x64`. Each uses `target/<preset>/`. Dependencies go in `deps/`, runtime
files in `bin/` and archives in `lib/`. Installation stages the runtime in `dist/`.

| Preset | Native configuration | Optimization | Worker probes |
| --- | --- | --- | --- |
| `windows-x64`, `linux-x64` | RelWithDebInfo | /O1 or -O1 | ETW or USDT |
| `release` | Release | /O2 or -O2 | Excluded |
| `ci` | Release with sccache | /O2 or -O2 | Excluded |

Run the configure preset again when switching an existing development tree to these defaults.
Linux development requires `sys/sdt.h` (systemtap-sdt-devel on Fedora, systemtap-sdt-dev on Debian).
Use `-DSSHO_TRACE=OFF` to configure without probes. The Go toolchain uses its own build settings.

### Go

Use the Go version in [go.mod](go.mod). On Windows first run `source cmake/msvc.sh`.
The [ssho and ssho-pty targets](CMakeLists.txt) need CMake, Ninja and Go.

```sh
cmake --preset ssho
cmake --build --preset ssho
ctest --preset ssho
go vet ./...
```

### Build targets

Configure once with the platform preset. Select a target in the same build tree to reuse
dependencies, for example `cmake --build --preset windows-x64 --target ssho-pty`.

| Target | Outputs |
| --- | --- |
| [`ssho`](CMakeLists.txt) | Go client and daemon |
| [`ssho-pty`](cmd/ssho-pty/main.go) | Go PTY worker with Yamux over inherited pipes |
| [`ssho-mount`, `ssho-export`](mount/CMakeLists.txt) | Mount and export workers |
| [`ssho-capture`, `ssho-forward`](tunnel/CMakeLists.txt) | Capture and forward workers |

With Ninja, `--target mount/all` or `--target tunnel/all` builds both workers in that directory.
The `ssho` preset configures only Go and skips native compiler and dependency discovery.
Platform presets configure all native dependencies, even for a single build target.

### Linux amd64 and WSL

For optional Linux USDT probes and the shared worker summary, see [profiling](docs/profiling.md).

Use GCC 16 with the FUSE 3 development package, pkg-config and `libbpf.so.1`.
CI selects `CC=gcc-16` and `CXX=g++-16` on Ubuntu 26.04. If your default GCC differs,
export both variables before the first configure. For an existing build, reconfigure with
`cmake --fresh --preset linux-x64` after switching compilers.

`cmake --install target/linux-x64 --component ssho` stages the native runtime beside `ssho`.
Regenerate the embedded BPF object with Clang after editing
[`tunnel/linux/bpf/tunless.bpf.c`](tunnel/linux/bpf/tunless.bpf.c).

```sh
clang -O2 -g -target bpf -fdebug-prefix-map="$PWD"=. -c tunnel/linux/bpf/tunless.bpf.c \
  -o tunnel/linux/bpf/tunless_bpf.o
```

For an experimental musl build, use a separate build tree and a musl sysroot with target
dependencies. Point pkg-config at the target's package metadata.

```sh
cmake --preset release -B target/x64-linux-musl \
  --toolchain cmake/toolchains/x64-linux-musl.cmake -DCMAKE_SYSROOT="$MUSL_SYSROOT"
```

### Windows 11 24H2 and Server 2025 or newer

Install Visual Studio 2026 with the x64 MSVC tools, CMake, Windows SDK 10.0.26100 or newer and 7-Zip.
From the repository root, source [msvc.sh](cmake/msvc.sh) once per Niubash session.
It locates Visual Studio and the SDK and sets `PATH`, `INCLUDE` and `LIB` for the current shell.

```sh
source cmake/msvc.sh
cmake --preset windows-x64
cmake --build --preset windows-x64
ctest --preset windows-x64
cmake --install target/windows-x64 --component ssho
```

The [Windows PTY worker](cmd/ssho-pty/conpty_windows.go) uses the system ConPTY API.
Build the integration target to run the two-session ConPTY probe.
Native mount and tunnel clients use [wolfSSH and wolfCrypt](cmake/WolfSSH.cmake).
The Go launcher resolves trusted host key fingerprints and unlocks identities. It passes
private material only on stdin. Upgrade the launcher and native workers together.
See [mount verification](#mount-verification) for the mount worker and pipeline probe.

Configuration extracts the SDK headers, import library, DLL and signed driver from the pinned
[WinFsp MSI](cmake/WinFsp.cmake). The mount worker links directly to `winfsp-x64.dll`.
Capture uses `WinDivert.dll`.

### Experimental Glaze support

CI caches FetchContent source directories separately from sccache. Exact hits use
disconnected configuration. Keys rotate weekly for floating branches and change
with dependency declarations.

[Glaze.cmake](cmake/Glaze.cmake) is outside the build graph. Normal builds do not fetch Glaze.
For a local experiment, include the module and link only the experimental target to
`glaze::glaze`. It uses the project C++23 standard with reflection and forced inlining disabled.

### macOS arm64

macOS builds the Go CLI, daemon and PTY worker. Mount and tunnel require Windows or Linux x64.
To cross-build the Go binary from Linux, use a dedicated build tree.

```sh
cmake --preset ssho -B target/darwin-arm64
GOOS=darwin GOARCH=arm64 cmake --build target/darwin-arm64 --target ssho ssho-pty
```

## Development and tests

[Mount](tests/mount/) and [tunnel](tests/tunnel/) tests use doctest.
CTest discovers each `TEST_CASE` separately.
Run them without containers, SSH services or a mounted filesystem. On Windows use
`windows-x64` in the same commands.

```sh
cmake --preset linux-x64
cmake --build --preset linux-x64
ctest --preset linux-x64
```

Use `-R mount` or `-R tunnel` with CTest to filter cases. Register new source files in
[mount](tests/mount/CMakeLists.txt) or [tunnel](tests/tunnel/CMakeLists.txt). Keep service setup and
[connected RPC scenarios](#mount-verification) in Go.

The [tunnel deadline tests](tests/tunnel/relay.cpp) use the production 30-second
handshake and 60-second half-close timers. Run them explicitly with
`target/windows-x64/bin/ssho-native-tests.exe --no-skip --test-case='tunnel-deadline*'`
or the corresponding Linux executable.

### Integration tests

The default build compiles the Go integration tests once. The test presets run native, Go unit
and local integration tests together. To build and run only the local integration suites,
use the following commands with the matching platform preset and build directory.

```sh
cmake --build --preset windows-x64 --target integration-local
ctest --test-dir target/windows-x64 -L integration-local --output-on-failure
```

The [loopback SSH server](tests/integration/sshd_test.go) uses temporary keys, a random port and
a private known_hosts file. Tests supply authentication rules and handlers for specific SSH
commands. It covers login, command streams, plain shell fallback and native worker connections.
The mount and tunnel CLI tests reject a temporary key and verify that no task remains.
The filesystem suites also run a successful CLI mount through the daemon and both workers.
System OpenSSH login and account provisioning remain outside this suite. Windows system tests
check shared `copy-id` file permissions in a temporary directory.

The [SSH tunnel suite](tests/integration/tunnel_ssh_test.go) runs both native workers
over loopback for forward TCP. The [C++ handshake tests](tests/tunnel/relay.cpp) connect
both production Yamux endpoints over a socket pair. They cover reverse setup, rejection,
pinned addresses and readiness without installing capture rules. [Linux lease tests](tests/tunnel/pool_linux.cpp)
use a temporary registry and kernel file locks.

On Ubuntu, install `fuse3` and ensure the test user can open `/dev/fuse`. After building
`integration-local` with the Linux preset, run the real mount tests directly from the build tree.
CI creates a private mount namespace and drops privileges before running CTest.

```sh
sudo unshare --mount --propagation private -- \
  setpriv --reuid="$(id -u)" --regid="$(id -g)" --init-groups \
  env HOME="$HOME" PATH="$PATH" ctest --test-dir target/linux-x64 \
  -R '^integration-fuse$' --output-on-failure --no-tests=error
```

For local Linux terminal tests, run `cmake --build --preset linux-x64 --target integration`.
This builds only `ssho` and `ssho-pty` and runs the session and process cleanup tests in a
temporary systemd user service with cgroup v2 delegation. Run as a user with an active systemd
user manager. No sshd, test account or package installation is needed.

For Windows system tests, build the `integration` target. Run `ctest --test-dir target/windows-x64
-L integration-system --output-on-failure` on an elevated runner with WinFsp installed.
Use `-R integration-shell` for the terminal tests alone. See the [CI workflow](.github/workflows/ci.yml).

For Windows worker crash recovery, set `SSHO_TEST_WINDOWS_CLIENT` to the absolute path
of the built `ssho.exe` beside `ssho-pty.exe` and run
`go test -tags integration -run ^TestTerminalWorkerLifecycle$ ./cmd/ssho`.
On macOS arm64, run `go test -run ^TestTerminalReapsChild$ ./cmd/ssho-pty`.

For concurrent exec over TCP, set `SSHO_TEST_EXEC_HOST` to a trusted Linux SSH host.
Set `SSHO_TEST_EXEC_SERVICE` if the current build is outside PATH, for example
`/tmp/check/ssho dial --stdio`. Run
`go test -tags integration -run ^TestTCPConcurrentExec$ ./tests/integration`.

To exercise the Linux eBPF backend in the SSH tunnel suite, set
`SSHO_TEST_EBPF_CAPTURE` to a capture worker with the [package capabilities](packaging/linux/postinstall.sh).
Set `SSHO_FORWARD` to the native forwarder and run
`go test -tags integration -run '^TestTunnelSSH$/^ebpf$' ./tests/integration` from any cgroup.
Optionally set `SSHO_TEST_EBPF_OTHER_CLIENT` to a probe that connects to its single
`host:port` argument as another UID. The test verifies that it reaches a local listener.

### Mount verification

After a full platform build, run the [probe](tests/mount/probe.cpp) and RPC tests with
`ctest --preset windows-x64 -R '^(mount-|integration-mount$)' --output-on-failure`.
Use `linux-x64` on Linux and [integration-fuse](#integration-tests) for real mounts.

For [real Windows mounts](tests/integration/mount_windows_test.go), build `ssho-mount`
and use a running WinFsp driver.

```sh
bin="$PWD/target/windows-x64/bin"
SSHO_TEST_WINDOWS_CLIENT="$bin/ssho.exe" SSHO_TEST_MOUNT="$bin/ssho-mount.exe" \
SSHO_MOUNT_PROBE="$bin/ssho-mount-probe.exe" SSHO_FS_SERVER="$bin/ssho-export.exe" go test -tags integration -count=1 \
  -run '^Test(WindowsMount.*|MountWorkerShutdown|ReverseMountDisconnect)$' ./tests/integration
```

To measure application I/O through WinFsp and the local SSH test server, run the
[Windows workload](tests/benchmarks/mounted.cpp) separately from other tests.

```sh
cmake --build --preset windows-x64 --target ssho-mounted-bench ssho-mount ssho-export
bin="$PWD/target/windows-x64/bin"
SSHO_TEST_WINDOWS_CLIENT="$bin/ssho.exe" SSHO_FS_SERVER="$bin/ssho-export.exe" \
SSHO_MOUNTED_BENCH="$bin/ssho-mounted-bench.exe" go test -v -count=3 -tags integration \
  -run '^TestWindowsMountBenchmark$' ./tests/integration
```

Set `SSHO_TEST_UNC_ROOT` for `mount-stream-boundaries` to repeat the Windows export checks on a
share, including a WSL share. The test creates and removes its own subdirectory.

### Benchmarks and profiling

Use the release preset for rate comparisons. Run one benchmark target at a time.

```sh
cmake --preset release
cmake --build --preset release --target benchmark-tunnel
cmake --build --preset release --target benchmark-mount
cmake --build --preset release --target benchmark-loopback
go test ./tests/benchmarks -run '^$' -bench '^BenchmarkSSH' -benchmem
```

Use the development presets for [worker probes](docs/profiling.md). For breakpoints and
assertions, configure a separate Debug tree using the platform preset and
`-B target/debug -DCMAKE_BUILD_TYPE=Debug`. Build it with `cmake --build target/debug`.

### WSL integration

Set `SSHO_TEST_WSL_DISTRO` to the distribution name and `SSHO_TEST_WSL_BIN` to the
absolute Linux directory containing `ssho`. The [account channel test](tests/integration/vsock_windows_test.go)
needs `wslinfo` and access to the Windows temporary directory.

```sh
go test -tags integration -run '^TestWSLVSock$/^AccountChannels$' ./tests/integration
```

For the full `TestWSLVSock` suite, also set `SSHO_TEST_WINDOWS_CLIENT` to the Windows
executable. Provide the native workers alongside each platform's binary. The virtual IP
tunnel test requires permission to load WinDivert.

With a matching guest installation on PATH, run
`go test -tags integration -run ^TestWSLLoginResume$ ./tests/integration` to check detach,
inventory, resume and stop from separate Windows clients.

## Release

Keep `testclock` out of release builds.
Push the intended commit to `main` and wait for [CI](.github/workflows/ci.yml) to pass.
Create and push an immutable `vX.Y.Z` tag at that commit. The tag workflow verifies the commit,
runs platform validation, and publishes Debian, RPM, and Windows MSI assets. Verify the
published tag, commit, and assets; never replace published tags or assets.

Build the [installers](packaging/CMakeLists.txt) from the Release tree.

```sh
cmake --preset release
cmake --build --preset release --target installers
```

This stages the runtime in `dist/` and writes
installers to `packages/`. Set `PACKAGE_VERSION` or use the nearest full release tag.
Single binary builds report `dev`. The legacy branch preserves the former product line; new releases come from
`main` with `vX.Y.Z` tags.

Install matching packages on clients and SSH hosts. The SSH account's `PATH` must expose
`ssho` for `ssho dial --stdio`. Clients never upload binaries.
Clients, daemons, and SSH services require matching nonzero control protocol versions.
Increment [ControlProtocolVersion](internal/ssh/control_frame.go) only for incompatible wire
changes. `ssho --version` shows the release label; `go version -m PATH_TO_SSHO` reports the
source revision and dirty state.
