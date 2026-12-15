# Build and validate

## Experimental Windows DLL

The [native project](../native/CMakeLists.txt) builds the user-mode parts of WinFsp and
WinDivert together. Use an x64 MSVC environment with `/std:c++23` support,
the Windows 11 SDK, Ninja and CMake 3.24 or newer.
The first configure downloads hash-pinned source archives. No vcpkg packages are needed.

```sh
cmake -S native -B dist/native-ninja -G Ninja -DCMAKE_BUILD_TYPE=Release
cmake --build dist/native-ninja
ctest --test-dir dist/native-ninja --output-on-failure
```

The load test checks DLL exports and the WinFsp version without opening either driver.
This target is separate from the Go build and installer. It does not install drivers.

## Go binaries

Use Go and Git from the shared PATH and check the Go version against
[go.mod](../go.mod). From the repository root, run
`go run ./scripts go build -o dist/ssho ./cmd/sshore` on Linux or target
`dist/ssho.exe` on Windows. The script applies the [SSH](../scripts/patches/x-crypto-ssh.patch)
and [WinFsp](../scripts/patches/go-winfsp.patch) patches to temporary copies of the pinned modules
and builds in a temporary Go workspace. Use the same entry point for tests and vet.
Linux embeds `internal/tun/ebpf_linux/bpf/tunless_bpf.o`; no compiler is
needed at runtime. Regenerate it after editing the C source with Clang and
Linux UAPI headers:

```sh
clang -O2 -g -target bpf -fdebug-compilation-dir=. -c internal/tun/ebpf_linux/bpf/tunless.bpf.c \
  -o internal/tun/ebpf_linux/bpf/tunless_bpf.o
```

Windows packages include the official WinDivert 2.2.2-A x64 DLL and signed driver,
plus its license and README. CI downloads the upstream ZIP, verifies its SHA-256,
and extracts those files into `dist/`. To build installers locally, place
`WinDivert.dll`, `WinDivert64.sys`, `WinDivert-LICENSE.txt`,
`WinDivert-README.txt` and `winfsp.msi` there. Use Windows with WiX 5.0.2 and
run `wix extension add WixToolset.BootstrapperApplications.wixext/5.0.2`
from the repository root before running `go run ./scripts`.

Package builds create Debian `.deb`, Fedora-compatible `.rpm`, Windows
`.msi`, and a Burn setup `.exe` with nFPM and WiX. Linux package installation grants
`CAP_BPF` and `CAP_NET_ADMIN` to `/usr/bin/ssho`; removal clears the capability
attribute. The setup `.exe` bundles the ssho MSI and the unmodified WinFsp MSI.
WinFsp's required copyright notice is in the [third-party notices](THIRD_PARTY_LICENSES.txt)
and the Windows installer license screen.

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
WinDivert and WSL stdio. Set `SSHO_TEST_WINDOWS_CLIENT` to the client beside WinDivert and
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
| Help, argument rejection, and recovery leave task state untouched | [CLI](../tests/integration/cli_test.go) |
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
  Test jobs install the setup bundle and run the artifacts from the same workflow.
- The Windows Server 2025 job checks local ConPTY and remote shell creation,
  detach, reattach, exit, and
  kill through Windows OpenSSH under a separate account.
  A native client also checks shell creation, detach, attach and shutdown.
- The Windows job uses bundled WinFsp and exercises automatic drive mounts and
  explicit directory mounts. To repeat this on a
  Windows machine with WinFsp installed, run
  `go run ./scripts go test -tags integration -run '^TestWindowsMount$' ./tests/integration`
  to check native mounts against a local SFTP fixture.

On Linux amd64, run `tests/integration/ssh_docker.sh --ci` to build the client,
run the Go unit tests, and compile and run the Alpine integration suite in one
pass. The [CI workflow](../.github/workflows/ci.yml) runs this independently of
the installer build. Installer checks consume the packaged artifacts.
