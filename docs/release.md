# Release

1. Push to `main` and wait for [CI](../.github/workflows/ci.yml) to pass on the exact
   commit. Its build job creates platform archives, Linux packages and Windows installers;
   its test jobs install those artifacts and validate them.
2. At the intended commit, run `git tag vX.Y.Z` and
   `git push origin vX.Y.Z`. [Publish](../.github/workflows/publish.yml)
   builds all platform archives and native packages, then publishes them with
   `SHA256SUMS` using the pushed tag as the binary version.
3. Verify the published commit/tag, platform archives, Linux packages, Windows MSI,
   setup `.exe` and checksums. Retain published tags and assets unchanged.

Run `go run ./scripts` to build development packages using the nearest full
release tag. A single-binary build reports `dev`.

The `plan9` branch has an independent prerelease channel. Tag a tested commit as
`oX.Y.Z` and push it. Its [publish workflow](../.github/workflows/publish-plan9.yml)
verifies CI on `plan9`, then publishes `o`-prefixed archives. The first channel
release is `o0.13.9`.

## Client and host versions

Install the same `ssho` program on the client and every SSH host. Remote commands
run `ssho service` from the SSH account's `PATH`; ssho does not download, cache,
or replace remote executables. Install or upgrade the remote program separately
with the host's package manager or `ssh`/`scp`.
Old auto-uploaded copies under `~/.ssho/clients` are ignored. Stop any daemon
still running from those copies before removing that directory manually.

The daemon checks full release versions during startup. The `backwardCompatible`
field in `cmd/sshore/main.go` declares whether a release accepts older peers. It
defaults to `"false"`; set it to `"true"` only when the wire protocol remains
compatible with older releases. A newer process that rejects an older peer tells
the user to upgrade the remote `ssho` with `ssh`/`scp`.

Windows MSI and Linux packages own local installation, upgrades and cleanup.
The `ssho install` self-updater and its scripts are removed. macOS currently has
no native installer; place its binary on `PATH` manually.
