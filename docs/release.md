# Release

1. Push to `main` and wait for [CI](../.github/workflows/ci.yml) to pass on the exact
   commit.
2. At the intended commit, run `git tag vX.Y.Z` and
   `git push origin vX.Y.Z`. The tag workflow verifies that the commit is on
   `main`, runs unit and platform integration tests, then publishes the Debian,
   RPM, Windows MSI and setup `.exe` files as the GitHub Latest release.
3. Verify the published commit/tag and installer assets. Retain published tags and
   assets unchanged.

Run `go run ./scripts` to build development packages using the nearest full
release tag. A single-binary build reports `dev`.

The `legacy` branch preserves the previous `sshore` product line. New releases
come from `main`, use immutable `vX.Y.Z` tags, and publish as the GitHub Latest
release. Historical `oX.Y.Z` prerelease tags remain unchanged.

## Client and host versions

Install protocol-compatible builds of `ssho` on the client and SSH hosts. Remote commands
run `ssho service` from the SSH account's `PATH`; ssho does not download, cache,
or replace remote executables. Install or upgrade the remote program separately
with the host's package manager or `ssh`/`scp`.
Old auto-uploaded copies under `~/.ssho/clients` are ignored. Stop any daemon
still running from those copies before removing that directory manually.

Clients, daemons and SSH services require identical nonzero
[control protocol versions](../internal/ssh/control_frame.go). Increment the number only
for incompatible wire changes. Missing versions are rejected. Before moving from a
release-only handshake, stop old daemons using the old binary and upgrade both endpoints.

`ssho --version` displays the release label or `dev`. To trace a build from a Git checkout,
run `go version -m PATH_TO_SSHO` and read `vcs.revision` and `vcs.modified`.
Release tags and package versions still follow the publishing rules above.

Windows MSI and Linux packages own local installation, upgrades and cleanup.
The `ssho install` self-updater and its scripts are removed. macOS currently has
no native installer; place its binary on `PATH` manually.
