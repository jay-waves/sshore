# Build and validate

## Windows runtime

The [native project](../native/CMakeLists.txt) builds the user-mode parts of WinFsp and
WinDivert together. Use an x64 MSVC environment with `/std:c++23` support,
the Windows 11 SDK, Ninja, CMake 3.24 or newer and 7-Zip on PATH.
The first configure downloads hash-pinned source archives. No vcpkg packages are needed.

```sh
cmake -S native -B dist/native-ninja -G Ninja -DCMAKE_BUILD_TYPE=Release
cmake --build dist/native-ninja
ctest --test-dir dist/native-ninja --output-on-failure
cmake --install dist/native-ninja --prefix dist
```

The load test checks exports, the WinFsp version and side-by-side service identifier.
The [native mount adapter](../native/mount.cpp) owns the WinFsp callback table.
It sends synchronous file requests to [Go](../internal/mnt/winfsp/files_windows.go).
The install step stages files in `dist/`. It verifies both downloads against pinned SHA-256
hashes and extracts the signed drivers without executing the WinFsp MSI. Keep
`ssho-native.dll` and `ssho.sxs` beside the Windows executable. For `go run ./scripts dev`,
stage the runtime with `--prefix dist/dev` as well. Mounts use the running WinFsp driver or start the
MSI-installed `WinFsp+ssho` service. WinDivert loads its adjacent driver on first use.

## Go binaries

Use Go and Git from the shared PATH and check the Go version against
[go.mod](../go.mod). From the repository root, run
`go run ./scripts go build -o dist/ssho ./cmd/sshore` on Linux or target
`dist/ssho.exe` on Windows. The script applies the [SSH patch](../scripts/patches/x-crypto-ssh.patch)
to a temporary copy of the pinned module and builds in a temporary Go workspace.
Use the same entry point for tests and vet.
On Linux amd64, run `go run ./scripts linux-native` with cc and libbpf.so.1 installed.
Keep `dist/ssho-native.so` beside the development binary. The dev and test-build commands
build it automatically. Packages install it in `/usr/lib/ssho`.
Go uses purego with CGO disabled. Build the Linux receive tests beside the matching library.

```sh
go run ./scripts go test -tags integration -c -o dist/udp.test ./internal/tun/ebpf_linux
dist/udp.test
```
The [native adapter](../native/ebpf.c) embeds `native/bpf/tunless_bpf.o`; no compiler is
needed at runtime. Regenerate it after editing the C source with Clang and
Linux UAPI headers:

```sh
clang -O2 -g -target bpf -fdebug-compilation-dir=. -c native/bpf/tunless.bpf.c \
  -o native/bpf/tunless_bpf.o
```

Run `go run ./scripts [version]` on each target platform. Linux builds the native library
and packages Debian and RPM with nFPM. On Windows, stage the runtime first, then the same
command builds the MSI with [msi-builder](../packaging/windows/msi.yaml). The MSI invokes
`ssho-setup.exe install` on install and upgrade, and `remove` only on full uninstall.
Linux installation grants `CAP_BPF` and `CAP_NET_ADMIN` to
`/usr/bin/ssho`. Removal clears the capability attribute. The Windows MSI registers a
demand-start WinFsp driver independently of system WinFsp installations.

To cross-build the macOS arm64 binary from Linux, build the wrapper for Linux
first so it can prepare the workspace on the build machine.

```sh
go build -o dist/ssho-build ./scripts
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 dist/ssho-build go build -o dist/darwin_arm64/ssho ./cmd/sshore
```

## Updating SFTP

The root [Go module](../go.mod) uses the source in [`sftp/`](../sftp/). It is part of every
checkout. Sync only the upstream `dev-v2` branch using Git's subtree command.

```sh
git subtree pull --prefix=sftp https://github.com/pkg/sftp.git dev-v2 --squash
```

Prefer a new file or subpackage for local extensions. Keep changes to upstream files at the
protocol or filesystem hook that needs them. Keep local SFTP changes in separate commits.
Update the SFTP requirement in `go.mod` to record the upstream revision. Run `go -C sftp test ./...`
for the library and use the OpenSSH fixture below to check mounts and negotiated extensions
before pushing the subtree update.

## Local development

`go run ./scripts dev` builds the client in `dist/dev/` with the shared patches.
Pass a command such as `go run ./scripts dev sh` to run it with `SSHO_HOME` set to
`dist/dev/home`. Direct execution uses the caller's environment. Development and release
builds perform the same protocol checks. See [build identity](release.md#client-and-host-versions).

| Local command | Coverage |
| --- | --- |
| `go run ./scripts test shell` | Service handshake, startup expiry and Windows ConPTY |
| `go run ./scripts test tunnel` | Datagram setup and DNS fallback over loopback |
| `go run ./scripts test mount` | SFTP and mount behavior without a filesystem driver |

On Windows, [TestTunnelWSLLoopback](../tests/integration/tunnel_windows_test.go) exercises
WinDivert and WSL stdio. Set `SSHO_TEST_WINDOWS_CLIENT` to the client beside the native DLL and driver and
`SSHO_TEST_WSL_DISTRO` to a registered distribution with compatible `ssho` and `python3`.
Run `go run ./scripts test tunnel` and approve the test worker's UAC prompt.

The Windows fixture runs a Go helper in ConPTY. The sleep regression pairs the normal
frontend with a separate `testclock` daemon. Its one-second heartbeat timeout lets a
silent peer expire before the frontend could send a pulse. Local shell state must survive.
Use `testing/synctest` for in-process timers. Keep real OS and network deadlines independent.

## Validation

The permanent unit suite covers terminal byte handling, SSH option parsing
and filtering of terminal output. Run it with `go run ./scripts go test ./...`.
Go tests that drive a built product live under `tests/integration` and use the
`integration` build tag.

Use an ad hoc check for ordinary feature work. Keep scripts, temporary
regressions and fixture files outside the checkout and discard them after
validation. Read the permanent integration scenarios as examples of the
product's contracts. Name the behavior each scenario demonstrates and keep
the action and observable result together. Explain setup that establishes
an ownership or trust boundary. Exercise those contracts through the CLI or
package in isolation. OS-specific validation uses the affected OS
and its real terminal or mount driver. Keep real account shells out of tests
that simulate upgrade confirmation or reset.

Start with these scenarios when reviewing a design change:

| Contract | Integration examples |
| --- | --- |
| Help and rejected commands leave task state untouched | [CLI](../tests/integration/cli_test.go) |
| Detach preserves shell state, attach resumes it, and shutdown ends it | [ConPTY](../tests/integration/client_windows_test.go) |
| A local command can explicitly break away from its managed task | [Breakaway](../tests/integration/run_lifecycle_windows_test.go) |
| SSH trust, protocol compatibility, consent, and resource lifecycle | [Linux OpenSSH](../tests/integration/openssh_linux_test.go), [Windows OpenSSH](../tests/integration/openssh_windows_test.go) |

- `tests/integration/ssh_docker.sh` runs the Linux client in a disposable
  Alpine container with `/dev/fuse`; the fixture installs the same binary for
  its SSH account. Mount scenarios cover
  open handles across replacement, file I/O, directory operations, remote
  changes, symlink handling, read-only mounts, and unmount.
- CI uses the Docker fixture. Its `DAC_READ_SEARCH` capability lets the
  AppArmor-confined `fusermount3` traverse the SSH account's private home.
  Pass a Go test pattern to select scenarios, e.g. `tests/integration/ssh_docker.sh '^TestOpenSSH$/^mount'`.
- `go run ./scripts test-build DIR` builds the native test payload and writes its test pattern.
  Linux CI adds `--ci` to run unit tests in the same build step.
- CI builds the Windows client and test executables and packages WinDivert and WinFsp.
  The Windows job checks virtual TCP and UDP forwarding and reinjects a UDP loopback
  packet in `tests/integration` without an SSH fixture.
  Windows tests install the MSI, exercise the installed runtime, and verify that
  uninstall removes the client and its machine PATH entry.
- The Windows Server 2025 job checks local ConPTY and remote shell creation,
  detach, reattach, exit, and
  kill through Windows OpenSSH under a separate account.
  A native client also checks shell creation, detach, attach and shutdown.
- The Windows job uses bundled WinFsp and exercises automatic drive mounts and
  explicit directory mounts. With the ssho MSI installed and runtime staged, run
  `go run ./scripts test-build dist/windows-tests` and then
  `dist/windows-tests/integration.test.exe -test.run '^TestWindowsMount$'`.

On Linux amd64, run `tests/integration/ssh_docker.sh --ci` to build the client,
run the Go unit tests, and compile and run the Alpine integration suite in one
pass. The [CI workflow](../.github/workflows/ci.yml) runs Linux and Windows in parallel.
Each job builds and tests locally. Tag pushes publish both sets of installers together.
