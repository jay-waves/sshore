# Release

1. Push to `main` and wait for [CI](../.github/workflows/ci.yml) to pass on the exact
   commit. Its build job creates Linux and Windows installers; its test jobs install
   those artifacts and validate them.
2. At the intended commit, run `git tag vX.Y.Z` and
   `git push origin vX.Y.Z`. The tag checks the push CI run for the exact commit
   on `main` and waits if it is still running. If the run is missing or did not
   succeed, the tag fails. After a successful run, the tag builds and publishes
   the Debian, RPM, Windows MSI and setup `.exe` files with the release version.
   Tests and installer validation run on the branch.
3. Verify the published commit/tag and installer assets. Retain published tags and
   assets unchanged.

Run `go run ./scripts` to build development packages using the nearest full
release tag. A single-binary build reports `dev`.

The `legacy` branch preserves the previous `sshore` product line. New releases
come from `main`, use immutable `vX.Y.Z` tags, and publish as the GitHub Latest
release. Historical `oX.Y.Z` prerelease tags remain unchanged.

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
