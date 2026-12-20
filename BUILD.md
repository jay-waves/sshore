# Build, validation, and release

## Development environment

Use the shared tools on `PATH`. Check their locations and versions before building.
Ask before installing tools, switching to private runtimes or lowering requirements.
Native builds use C++23, CMake 4.3+ and Ninja. See [CI](.github/workflows/ci.yml) for setup.

[CMakePresets.json](CMakePresets.json) defines matching configure, build and CTest presets for
`windows-x64` and `linux-x64`. Each uses `target/<preset>/`. Dependencies go in `deps/`, runtime
files in `bin/` and archives in `lib/`. Installation stages the runtime in `dist/`.

### Go

Use the Go version in [go.mod](go.mod). Run Go build, test and vet through the
[repository wrapper](scripts/build.go) for the [pinned SSH patch](scripts/patch.go).
Go interoperability tests use the unmodified SFTP module. The native workers use patched libssh.

```sh
go run ./scripts go build -o dist/ssho ./cmd/sshore
go run ./scripts go test ./...
```

### Linux amd64 and WSL

Use GCC 16 with the OpenSSL and FUSE 3 development packages, pkg-config and `libbpf.so.1`.
CI selects `CC=gcc-16` and `CXX=g++-16` on Ubuntu 26.04. If your default GCC differs,
export both variables before the first configure. For an existing build, reconfigure with
`cmake --fresh --preset linux-x64` after switching compilers.

`go run ./scripts linux-native` stages the native runtime beside `ssho`.
Regenerate the embedded BPF object with Clang after editing
[`tunnel/bpf/tunless.bpf.c`](tunnel/bpf/tunless.bpf.c).

### Windows 11 and Server 2025 or newer

Use Niubash with the x64 MSVC environment from Visual Studio 2026, Windows SDK and 7-Zip.
For Linux builds and tests, launch a registered WSL distribution with `wsl.exe -d <name>`
and follow the Linux instructions inside it. Run Windows commands from the repository root:

```sh
source cmake/msvc.sh
cmake --preset windows-x64
cmake --build --preset windows-x64
ctest --preset windows-x64
cmake --install target/windows-x64 --component ssho
```

The workers use [libssh](cmake/Libssh.cmake) with Mbed TLS on Windows.
See [native mount](docs/native-mount.md) for the mount worker and pipeline probe.

The configure step fetches hash-pinned WinFsp and WinDivert sources. Install extracts their
signed drivers without running the WinFsp installer. Stage the DLL and `ssho.sxs` beside
the Windows executable. The MSI is built by `go run ./scripts` after staging runtime files.

### Experimental Glaze support

[Glaze.cmake](cmake/Glaze.cmake) is outside the build graph. Normal builds do not fetch Glaze.
For a local experiment, include the module and link only the experimental target to
`glaze::glaze`. The module disables forced inlining and enables C++26 reflection on GCC 16+
with `-freflection`. MSVC uses Glaze's C++23 support.

### macOS arm64

To cross-build macOS arm64 from Linux, build the wrapper on Linux first:

```sh
go build -o dist/ssho-build ./scripts
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 dist/ssho-build go build -o dist/darwin_arm64/ssho ./cmd/sshore
```

## Development and tests

[Native tests](tests/native/) use doctest. CTest discovers each `TEST_CASE` separately.
Run them without containers, SSH services or a mounted filesystem. On Windows use
`windows-x64` in the same commands.

```sh
cmake --preset linux-x64
cmake --build --preset linux-x64 --target ssho-native-tests
ctest --preset linux-x64
```

Use `-R mount` or `-R tunnel` with CTest to filter cases. Register new source files in
[tests/native/CMakeLists.txt](tests/native/CMakeLists.txt). Keep service setup and
[connected SFTP scenarios](docs/native-mount.md#test-without-mounting) in Go.

`go run ./scripts dev` builds and runs from `dist/dev/`. Focused scenarios are available
through `go run ./scripts test shell|tunnel|mount`. Unit tests use `go run ./scripts go test ./...`.
Run [integration scenarios](tests/integration/) in the Fedora OpenSSH/FUSE fixture with
`tests/integration/ssh_docker.sh --ci`.
Windows fixture setup and focused test commands are
documented in the integration tests and CI workflow.

## Release

Keep `testclock` out of release builds.
Push the intended commit to `main` and wait for [CI](.github/workflows/ci.yml) to pass.
Create and push an immutable `vX.Y.Z` tag at that commit. The tag workflow verifies the commit,
runs platform validation, and publishes Debian, RPM, and Windows MSI assets. Verify the
published tag, commit, and assets; never replace published tags or assets.

`go run ./scripts` builds packages using the nearest full release tag; single binary builds
report `dev`. The legacy branch preserves the former product line; new releases come from
`main` with `vX.Y.Z` tags.

Install protocol-compatible `ssho` binaries on clients and SSH hosts. Remote commands run
`ssho service` from the SSH account's `PATH`; clients do not upload or replace host binaries.
Clients, daemons, and SSH services require matching nonzero control protocol versions.
Increment [ControlProtocolVersion](internal/ssh/control_frame.go) only for incompatible wire
changes. `ssho --version` shows the release label; `go version -m PATH_TO_SSHO` reports the
source revision and dirty state.
